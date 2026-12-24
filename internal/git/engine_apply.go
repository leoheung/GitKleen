package git

// engineApply is git apply for the patches the app cuts itself: the
// line-level stage, unstage and discard of internal/patch, which are
// plain unified diffs of one file changed in place. --cached applies to
// the index's blob, else to the working tree's file; --reverse swaps the
// sides, as unstaging and discarding do. Hunks find their place by the
// context, near the line the header names first, as git apply does.

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	gitlib "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/filemode"
)

// applyHunk is one @@ block: its lines keep their ' ', '+' and '-'
// prefix, and a "\ No newline" line follows the line it belongs to.
type applyHunk struct {
	oldStart, newStart int
	lines              []string
}

// applyFile is one file's part of a patch.
type applyFile struct {
	path  string
	hunks []applyHunk
}

func engineApply(r *gitlib.Repository, root string, stdin io.Reader, args []string, stderr io.Writer) error {
	cached, reverse := false, false
	for _, a := range args {
		switch {
		case a == "--cached", a == "--index":
			cached = true
		case a == "--reverse", a == "-R":
			reverse = true
		case a == "-" || a == "--whitespace=nowarn" || a == "--unidiff-zero":
			// stdin, and the flags the app always passes
		default:
			return fail(stderr, "apply %s is not supported by the built-in git engine yet", a)
		}
	}
	if stdin == nil {
		return fail(stderr, "apply needs a patch on stdin")
	}
	data, err := io.ReadAll(stdin)
	if err != nil {
		return fail(stderr, "%s", err)
	}
	files, err := parsePatch(string(data))
	if err != nil {
		return fail(stderr, "%s", err)
	}
	if len(files) == 0 {
		return nil
	}

	idx, err := r.Storer.Index()
	if err != nil {
		return fail(stderr, "%s", err)
	}
	// Every file is checked before any is written, as git apply does.
	type result struct {
		path string
		data []byte
		mode filemode.FileMode
	}
	results := make([]result, 0, len(files))
	for _, f := range files {
		var src []byte
		mode := filemode.Regular
		if cached {
			found := false
			for _, e := range idx.Entries {
				if e.Name == f.path && e.Stage == 0 {
					if src, err = readBlob(r, e.Hash); err != nil {
						return fail(stderr, "%s", err)
					}
					mode, found = e.Mode, true
					break
				}
			}
			if !found {
				return fail(stderr, "error: %s: does not exist in index", f.path)
			}
		} else {
			full := filepath.Join(root, f.path)
			if src, err = os.ReadFile(full); err != nil {
				return fail(stderr, "error: %s: No such file or directory", f.path)
			}
			if _, m, _, err := fileHash(full); err == nil {
				mode = m
			}
		}
		out, err := applyHunks(f, src, reverse)
		if err != nil {
			return fail(stderr, "error: %s: %s\nerror: %s: patch does not apply", f.path, err, f.path)
		}
		results = append(results, result{path: f.path, data: out, mode: mode})
	}
	for _, res := range results {
		if cached {
			h, err := storeBlob(r, res.data)
			if err != nil {
				return fail(stderr, "%s", err)
			}
			setIndexEntry(idx, res.path, treeFile{hash: h, mode: res.mode})
		} else {
			perm := os.FileMode(0o644)
			if res.mode == filemode.Executable {
				perm = 0o755
			}
			if err := os.WriteFile(filepath.Join(root, res.path), res.data, perm); err != nil {
				return fail(stderr, "%s", err)
			}
		}
	}
	if cached {
		return r.Storer.SetIndex(idx)
	}
	return nil
}

// parsePatch splits a unified diff into its files and hunks. Only the
// shapes internal/patch writes are needed: "diff --git" headers, ---/+++
// of the same path, and @@ hunks; renames, creations and binary parts
// are refused, as the app never cuts those.
func parsePatch(text string) ([]applyFile, error) {
	var files []applyFile
	var cur *applyFile
	var hunk *applyHunk
	flushHunk := func() {
		if cur != nil && hunk != nil {
			cur.hunks = append(cur.hunks, *hunk)
			hunk = nil
		}
	}
	flushFile := func() {
		flushHunk()
		if cur != nil {
			files = append(files, *cur)
			cur = nil
		}
	}
	for _, line := range strings.Split(text, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			flushFile()
			cur = &applyFile{}
		case strings.HasPrefix(line, "--- "):
			if cur == nil {
				cur = &applyFile{}
			}
			if p := patchPath(line[4:]); p != "" && p != "/dev/null" {
				cur.path = p
			}
		case strings.HasPrefix(line, "+++ "):
			if cur == nil {
				cur = &applyFile{}
			}
			if p := patchPath(line[4:]); p != "" && p != "/dev/null" {
				cur.path = p
			}
		case strings.HasPrefix(line, "@@"):
			flushHunk()
			if cur == nil {
				return nil, fmt.Errorf("unrecognized input")
			}
			h, err := parseHunkHeader(line)
			if err != nil {
				return nil, err
			}
			hunk = &h
		case strings.HasPrefix(line, "index "), strings.HasPrefix(line, "new file"),
			strings.HasPrefix(line, "deleted file"), strings.HasPrefix(line, "similarity "),
			strings.HasPrefix(line, "rename "), strings.HasPrefix(line, "Binary files"):
			if strings.HasPrefix(line, "new file") || strings.HasPrefix(line, "deleted file") ||
				strings.HasPrefix(line, "rename ") || strings.HasPrefix(line, "Binary files") {
				return nil, fmt.Errorf("patch of a new, deleted, renamed or binary file is not supported by the built-in git engine yet")
			}
		default:
			if hunk != nil && line != "" && (line[0] == ' ' || line[0] == '+' || line[0] == '-' || line[0] == '\\') {
				hunk.lines = append(hunk.lines, line)
			}
		}
	}
	flushFile()
	for _, f := range files {
		if f.path == "" || len(f.hunks) == 0 {
			return nil, fmt.Errorf("unrecognized input")
		}
	}
	return files, nil
}

// patchPath strips a/ or b/ and any trailing tab-timestamp of a ---/+++
// path.
func patchPath(s string) string {
	if i := strings.IndexByte(s, '\t'); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "a/") || strings.HasPrefix(s, "b/") {
		s = s[2:]
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		if u, err := strconv.Unquote(s); err == nil {
			s = u
		}
	}
	return s
}

// parseHunkHeader reads "@@ -a,b +c,d @@"; a missing count means 1.
func parseHunkHeader(line string) (applyHunk, error) {
	var h applyHunk
	rest, ok := strings.CutPrefix(line, "@@ ")
	if !ok {
		return h, fmt.Errorf("unrecognized input")
	}
	end := strings.Index(rest, " @@")
	if end < 0 {
		return h, fmt.Errorf("unrecognized input")
	}
	fields := strings.Fields(rest[:end])
	if len(fields) != 2 {
		return h, fmt.Errorf("unrecognized input")
	}
	read := func(f string) (int, error) {
		f = strings.TrimPrefix(f, "-")
		f = strings.TrimPrefix(f, "+")
		at, _, _ := strings.Cut(f, ",")
		return strconv.Atoi(at)
	}
	var err error
	if h.oldStart, err = read(fields[0]); err != nil {
		return h, fmt.Errorf("unrecognized input")
	}
	if h.newStart, err = read(fields[1]); err != nil {
		return h, fmt.Errorf("unrecognized input")
	}
	return h, nil
}

// splitLines cuts a file into lines without their newlines, and tells
// whether it ends with one.
func splitLines(data []byte) ([]string, bool) {
	s := string(data)
	if s == "" {
		return nil, true
	}
	endsNL := strings.HasSuffix(s, "\n")
	s = strings.TrimSuffix(s, "\n")
	return strings.Split(s, "\n"), endsNL
}

// applyHunks puts one file's hunks onto src. Reverse swaps '+' and '-',
// so the new side is the source and the old side the result.
func applyHunks(f applyFile, src []byte, reverse bool) ([]byte, error) {
	lines, endsNL := splitLines(src)
	out := make([]string, 0, len(lines))
	at := 0    // how far of src is already in out
	shift := 0 // how the hunks before moved the lines
	for _, h := range f.hunks {
		var oldSide, newSide []string
		newNL := true // whether the result's last line ends with a newline
		for i, l := range h.lines {
			if l == "" {
				continue
			}
			kind, text := l[0], l[1:]
			noNL := i+1 < len(h.lines) && strings.HasPrefix(h.lines[i+1], "\\")
			switch kind {
			case ' ':
				oldSide = append(oldSide, text)
				newSide = append(newSide, text)
				newNL = !noNL
			case '-':
				if reverse {
					newSide = append(newSide, text)
					newNL = !noNL
				} else {
					oldSide = append(oldSide, text)
				}
			case '+':
				if reverse {
					oldSide = append(oldSide, text)
				} else {
					newSide = append(newSide, text)
					newNL = !noNL
				}
			}
		}
		want := h.oldStart - 1 + shift
		if reverse {
			want = h.newStart - 1 + shift
		}
		if want < 0 {
			want = 0
		}
		pos := findHunk(lines, oldSide, want)
		if pos < 0 {
			return nil, fmt.Errorf("patch failed at line %d", want+1)
		}
		if pos < at {
			return nil, fmt.Errorf("patch failed at line %d", pos+1)
		}
		out = append(out, lines[at:pos]...)
		out = append(out, newSide...)
		at = pos + len(oldSide)
		shift += pos - want + len(newSide) - len(oldSide)
		if at == len(lines) {
			// The hunk reached the end: its new side says whether the
			// result ends with a newline.
			endsNL = newNL
		}
	}
	out = append(out, lines[at:]...)
	text := strings.Join(out, "\n")
	if endsNL && len(out) > 0 {
		text += "\n"
	}
	return []byte(text), nil
}

// findHunk finds where oldSide matches lines: at want first, then the
// nearest places around it, as git apply searches by the context.
func findHunk(lines, oldSide []string, want int) int {
	match := func(pos int) bool {
		if pos < 0 || pos+len(oldSide) > len(lines) {
			return false
		}
		for i, l := range oldSide {
			if lines[pos+i] != l {
				return false
			}
		}
		return true
	}
	if match(want) {
		return want
	}
	for d := 1; d <= len(lines); d++ {
		if match(want - d) {
			return want - d
		}
		if match(want + d) {
			return want + d
		}
	}
	return -1
}
