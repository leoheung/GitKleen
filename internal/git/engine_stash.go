package git

// The engine's stash, in git's own shape: refs/stash is the newest entry,
// .git/logs/refs/stash the stack under it, so a repository stashed here
// reads the same in a terminal's git, and one stashed there reads here.
//
// An entry is a commit with two (or three) parents: HEAD as it was, a
// commit of the index, and — with untracked files included — a commit of
// those files alone. Apply merges the entry against the working tree the
// way cherry-pick does, without moving HEAD; --index puts the staged part
// back into the index.

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	gitlib "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/index"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// stashRef is the reference the newest stash entry lives at.
const stashRef = plumbing.ReferenceName("refs/stash")

// stashEntry is one line of .git/logs/refs/stash: the commit after it,
// who made it and when, and the message git wrote.
type stashEntry struct {
	hash    plumbing.Hash
	when    time.Time
	subject string
}

// stashLogPath is the reflog file of the stash under a working tree.
func stashLogPath(root string) string {
	return filepath.Join(root, ".git", "logs", "refs", "stash")
}

// readStashLog reads the stash's reflog, oldest first. A repository with
// refs/stash but no reflog (a shallow copy) answers one entry for the ref.
func readStashLog(r *gitlib.Repository, root string) []stashEntry {
	var out []stashEntry
	data, err := os.ReadFile(stashLogPath(root))
	if err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			// <old> <new> <name> <mail> <unix> <tz>\t<message>
			head, msg, _ := strings.Cut(line, "\t")
			f := strings.Fields(head)
			if len(f) < 5 {
				continue
			}
			sec, _ := strconv.ParseInt(f[len(f)-2], 10, 64)
			out = append(out, stashEntry{
				hash:    plumbing.NewHash(f[1]),
				when:    time.Unix(sec, 0),
				subject: strings.TrimSpace(msg),
			})
		}
	}
	if len(out) == 0 {
		if ref, err := r.Storer.Reference(stashRef); err == nil {
			when := time.Now()
			subject := "stash"
			if c, err := object.GetCommit(r.Storer, ref.Hash()); err == nil {
				when = c.Committer.When
				subject = firstLine(c.Message)
			}
			out = append(out, stashEntry{hash: ref.Hash(), when: when, subject: subject})
		}
	}
	return out
}

// appendStashLog adds the entry git would write for a new stash.
func appendStashLog(r *gitlib.Repository, root string, old, new plumbing.Hash, subject string) error {
	name, email := identity(r)
	now := time.Now()
	_, off := now.Zone()
	sign := "+"
	if off < 0 {
		sign, off = "-", -off
	}
	line := fmt.Sprintf("%s %s %s <%s> %d %s%02d%02d\t%s\n",
		old.String(), new.String(), name, email, now.Unix(), sign, off/3600, (off%3600)/60, subject)
	p := stashLogPath(root)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(line)
	return err
}

// writeStashLog rewrites the reflog after a drop, newest last as git
// keeps it; with nothing left the ref and the log go.
func writeStashLog(r *gitlib.Repository, root string, entries []stashEntry) error {
	if len(entries) == 0 {
		_ = r.Storer.RemoveReference(stashRef)
		return os.Remove(stashLogPath(root))
	}
	name, email := identity(r)
	var b strings.Builder
	prev := plumbing.ZeroHash
	for _, e := range entries {
		_, off := e.when.Zone()
		sign := "+"
		if off < 0 {
			sign, off = "-", -off
		}
		fmt.Fprintf(&b, "%s %s %s <%s> %d %s%02d%02d\t%s\n",
			prev.String(), e.hash.String(), name, email, e.when.Unix(), sign, off/3600, (off%3600)/60, e.subject)
		prev = e.hash
	}
	if err := os.WriteFile(stashLogPath(root), []byte(b.String()), 0o644); err != nil {
		return err
	}
	return r.Storer.SetReference(plumbing.NewHashReference(stashRef, entries[len(entries)-1].hash))
}

// stashAt resolves stash@{n} (and a bare "stash") to its entry; n counts
// from the newest, as git's does.
func stashAt(r *gitlib.Repository, root, rev string) (stashEntry, error) {
	entries := readStashLog(r, root)
	n := 0
	switch {
	case rev == "stash" || rev == "refs/stash":
	case strings.HasPrefix(rev, "stash@{") && strings.HasSuffix(rev, "}"):
		num := rev[len("stash@{") : len(rev)-1]
		v, err := strconv.Atoi(num)
		if err != nil {
			return stashEntry{}, fmt.Errorf("log for 'stash' only has %d entries", len(entries))
		}
		n = v
	default:
		return stashEntry{}, fmt.Errorf("not a stash reference: %s", rev)
	}
	if n < 0 || n >= len(entries) {
		return stashEntry{}, fmt.Errorf("log for 'stash' only has %d entries", len(entries))
	}
	return entries[len(entries)-1-n], nil
}

// engineStash answers the stash commands the app runs: list, push, apply,
// pop, drop, branch and show.
func engineStash(r *gitlib.Repository, root string, ig *ignorer, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return engineStashPush(r, root, ig, nil, stdout, stderr)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		return engineStashList(r, root, rest, stdout, stderr)
	case "push", "save":
		return engineStashPush(r, root, ig, rest, stdout, stderr)
	case "apply", "pop":
		return engineStashApply(r, root, sub == "pop", rest, stdout, stderr)
	case "drop":
		return engineStashDrop(r, root, rest, stdout, stderr)
	case "branch":
		return engineStashBranch(r, root, rest, stdout, stderr)
	case "show":
		return engineStashShow(r, root, rest, stdout, stderr)
	}
	return fail(stderr, "stash %s is not supported by the built-in git engine yet", sub)
}

// engineStashList prints the entries newest first, in the format asked.
func engineStashList(r *gitlib.Repository, root string, args []string, stdout, stderr io.Writer) error {
	format, sep := "%gd: %gs", "\n"
	for _, a := range args {
		switch {
		case strings.HasPrefix(a, "--format="):
			format = strings.TrimPrefix(a, "--format=")
		case a == "-z":
			sep = "\x00"
		}
	}
	entries := readStashLog(r, root)
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		n := len(entries) - 1 - i
		line := format
		line = strings.ReplaceAll(line, "%gd", fmt.Sprintf("stash@{%d}", n))
		line = strings.ReplaceAll(line, "%H", e.hash.String())
		line = strings.ReplaceAll(line, "%at", strconv.FormatInt(e.when.Unix(), 10))
		line = strings.ReplaceAll(line, "%gs", e.subject)
		fmt.Fprint(stdout, line+sep)
	}
	return nil
}

// engineStashPush saves the working tree's and the index's changes as a
// stash entry, then puts both back to HEAD, as git's stash push does.
func engineStashPush(r *gitlib.Repository, root string, ig *ignorer, args []string, stdout, stderr io.Writer) error {
	message, untracked := "", false
	var paths []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-m", "--message":
			if i+1 < len(args) {
				i++
				message = args[i]
			}
		case "-u", "--include-untracked":
			untracked = true
		case "--":
			paths = append(paths, args[i+1:]...)
			i = len(args)
		default:
			if !strings.HasPrefix(args[i], "-") {
				paths = append(paths, args[i])
			}
		}
	}

	head, ok := headHash(r)
	if !ok {
		return fail(stderr, "You do not have the initial commit yet")
	}
	headTree, err := treeOf(r, head)
	if err != nil {
		return fail(stderr, "%s", err)
	}
	hf := treeFiles(headTree)
	idx, err := r.Storer.Index()
	if err != nil {
		return fail(stderr, "%s", err)
	}
	for _, e := range idx.Entries {
		if e.Stage != 0 {
			return fail(stderr, "cannot stash in the middle of a merge")
		}
	}
	inIndex := indexNodes(idx)

	// What the working tree holds now, of the tracked files and — when
	// asked — the untracked ones, limited to the paths named.
	selected := func(name string) bool { return len(paths) == 0 || matchPathspec(name, paths) }
	wt := map[string]treeFile{}
	for name := range inIndex {
		if !selected(name) {
			continue
		}
		if h, mode, _, err := storeFileBlob(r, filepath.Join(root, name)); err == nil {
			wt[name] = treeFile{hash: h, mode: mode}
		}
	}
	ut := map[string]treeFile{}
	if untracked {
		filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			rel, rerr := filepath.Rel(root, path)
			if rerr != nil || rel == "." {
				return nil
			}
			rel = filepath.ToSlash(rel)
			if rel == ".git" {
				return filepath.SkipDir
			}
			if d.IsDir() {
				if ig.ignored(rel, true) && !hasTrackedUnder(idx, rel) {
					return filepath.SkipDir
				}
				return nil
			}
			if _, tracked := inIndex[rel]; tracked || ig.ignored(rel, false) || !selected(rel) {
				return nil
			}
			if h, mode, _, err := storeFileBlob(r, path); err == nil {
				ut[rel] = treeFile{hash: h, mode: mode}
			}
			return nil
		})
	}

	// Nothing changed: git says so and leaves everything be.
	dirty := false
	for name, f := range wt {
		if h, ok := hf[name]; !ok || h != f {
			dirty = true
		}
	}
	for name := range hf {
		if _, ok := wt[name]; !ok && selected(name) {
			dirty = true
		}
	}
	if len(ut) > 0 {
		dirty = true
	}
	if !dirty {
		fmt.Fprintln(stdout, "No local changes to save")
		return nil
	}

	name, email := identity(r)
	sig := object.Signature{Name: name, Email: email, When: time.Now()}
	branch := headBranch(r)
	if branch == "" {
		branch = "(no branch)"
	}
	subject := "WIP on " + branch + ": " + hash8(head) + " " + firstLine(commitMessage(r, head))
	if message != "" {
		subject = "On " + branch + ": " + message
	}

	commit := func(msg string, files map[string]treeFile, parents []plumbing.Hash) (plumbing.Hash, error) {
		t, err := buildTree(r, files)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		tobj := r.Storer.NewEncodedObject()
		if err := t.Encode(tobj); err != nil {
			return plumbing.ZeroHash, err
		}
		th, err := r.Storer.SetEncodedObject(tobj)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		c := &object.Commit{Author: sig, Committer: sig, Message: msg + "\n", TreeHash: th, ParentHashes: parents}
		obj := r.Storer.NewEncodedObject()
		if err := c.Encode(obj); err != nil {
			return plumbing.ZeroHash, err
		}
		return r.Storer.SetEncodedObject(obj)
	}

	// The index commit: the staged state whole, HEAD's parent.
	ih, err := commit("index on "+branch+": "+hash8(head)+" "+firstLine(commitMessage(r, head)), inIndex, []plumbing.Hash{head})
	if err != nil {
		return fail(stderr, "%s", err)
	}
	parents := []plumbing.Hash{head, ih}
	if untracked && len(ut) > 0 {
		uh, err := commit("untracked files on "+branch+": "+hash8(head)+" "+firstLine(commitMessage(r, head)), ut, nil)
		if err != nil {
			return fail(stderr, "%s", err)
		}
		parents = append(parents, uh)
	}
	// The stash commit itself holds the working tree (tracked only).
	sh, err := commit(subject, wt, parents)
	if err != nil {
		return fail(stderr, "%s", err)
	}

	old := plumbing.ZeroHash
	if ref, err := r.Storer.Reference(stashRef); err == nil {
		old = ref.Hash()
	}
	if err := r.Storer.SetReference(plumbing.NewHashReference(stashRef, sh)); err != nil {
		return fail(stderr, "%s", err)
	}
	if err := appendStashLog(r, root, old, sh, subject); err != nil {
		return fail(stderr, "%s", err)
	}

	// The working tree and the index go back to HEAD, of the paths taken.
	for name := range wt {
		full := filepath.Join(root, name)
		if f, ok := hf[name]; ok {
			if err := writeBlobTo(r, f.hash, full); err != nil {
				return fail(stderr, "%s", err)
			}
		} else {
			_ = os.Remove(full) // a staged addition: gone with the stash
		}
	}
	for name := range hf {
		if _, ok := wt[name]; ok || !selected(name) {
			continue
		}
		// A tracked file deleted in the working tree comes back.
		if err := writeBlobTo(r, hf[name].hash, filepath.Join(root, name)); err != nil {
			return fail(stderr, "%s", err)
		}
	}
	for name := range ut {
		_ = os.Remove(filepath.Join(root, name))
	}
	kept := idx.Entries[:0]
	for _, e := range idx.Entries {
		if !selected(e.Name) {
			kept = append(kept, e)
			continue
		}
		if f, ok := hf[e.Name]; ok {
			e.Hash, e.Mode = f.hash, f.mode
			kept = append(kept, e)
		}
	}
	idx.Entries = kept
	if err := r.Storer.SetIndex(idx); err != nil {
		return fail(stderr, "%s", err)
	}
	fmt.Fprintf(stdout, "Saved working directory and index state %s\n", subject)
	return nil
}

// commitMessage is a commit's whole message, "" when it cannot be read.
func commitMessage(r *gitlib.Repository, h plumbing.Hash) string {
	if c, err := object.GetCommit(r.Storer, h); err == nil {
		return c.Message
	}
	return ""
}

// engineStashApply puts a stash's changes onto the working tree without
// moving HEAD; pop drops the entry once it lands clean.
func engineStashApply(r *gitlib.Repository, root string, pop bool, args []string, stdout, stderr io.Writer) error {
	withIndex, rev := false, "stash@{0}"
	for _, a := range args {
		switch a {
		case "--index":
			withIndex = true
		case "--quiet", "-q":
		default:
			if !strings.HasPrefix(a, "-") {
				rev = a
			}
		}
	}
	entry, err := stashAt(r, root, rev)
	if err != nil {
		return fail(stderr, "%s", err)
	}
	c, err := object.GetCommit(r.Storer, entry.hash)
	if err != nil {
		return fail(stderr, "%s", err)
	}
	if len(c.ParentHashes) < 2 {
		return fail(stderr, "%s is not a stash entry", rev)
	}
	base := c.ParentHashes[0]
	bt, err := treeOf(r, base)
	if err != nil {
		return fail(stderr, "%s", err)
	}
	st, err := treeOf(r, entry.hash)
	if err != nil {
		return fail(stderr, "%s", err)
	}
	bf, sf := treeFiles(bt), treeFiles(st)
	idx, err := r.Storer.Index()
	if err != nil {
		return fail(stderr, "%s", err)
	}

	// What the working tree holds of every file the stash touches; a
	// change of the working tree the stash would overwrite refuses it,
	// as git's does.
	type fileState struct {
		f  treeFile
		ok bool
	}
	disk := func(name string) fileState {
		if h, mode, _, err := fileHash(filepath.Join(root, name)); err == nil {
			return fileState{treeFile{hash: h, mode: mode}, true}
		}
		return fileState{}
	}
	names := map[string]bool{}
	for n := range bf {
		names[n] = true
	}
	for n := range sf {
		names[n] = true
	}
	var untrackedFiles map[string]treeFile
	if len(c.ParentHashes) >= 3 {
		if ut, err := treeOf(r, c.ParentHashes[2]); err == nil {
			untrackedFiles = treeFiles(ut)
			for n := range untrackedFiles {
				names[n] = true
			}
		}
	}
	for name := range names {
		b, bok := bf[name]
		s, sok := sf[name]
		if bok && sok && b == s {
			continue
		}
		if !bok && !sok {
			continue
		}
		d := disk(name)
		e := findEntry(idx, name)
		if d.ok {
			if e == nil {
				if _, isU := untrackedFiles[name]; !isU {
					return fail(stderr, "error: could not restore untracked files from stash\n\t%s already exists", name)
				}
			} else if d.f.hash != e.Hash {
				return fail(stderr, "error: Your local changes to the following files would be overwritten by merge:\n\t%s\nPlease commit your changes or stash them before you merge.", name)
			}
		}
	}

	// The merge: base is the stash's parent, ours the working tree,
	// theirs the stash. Clean lines join; overlaps are conflicts.
	var conflicts []string
	newIdx := map[string]treeFile{}
	for _, e := range idx.Entries {
		if e.Stage == 0 {
			newIdx[e.Name] = treeFile{hash: e.Hash, mode: e.Mode}
		}
	}
	var conflictEntries []*index.Entry
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	for _, name := range sorted {
		b, bok := bf[name]
		s, sok := sf[name]
		d := disk(name)
		if u, isU := untrackedFiles[name]; isU && !bok && !sok {
			// An untracked file the stash carried: it comes back whole.
			if err := writeBlobTo(r, u.hash, filepath.Join(root, name)); err != nil {
				return fail(stderr, "%s", err)
			}
			continue
		}
		switch {
		case bok && sok && b == s:
			continue // the stash didn't change it
		case !sok:
			// The stash deleted it.
			if !d.ok || (bok && d.f == b) {
				_ = os.Remove(filepath.Join(root, name))
				delete(newIdx, name)
			} else if bok {
				merged, ok := mergeFileLines(r, b, true, d.f, true, treeFile{}, false)
				if !ok {
					conflicts = append(conflicts, name)
					writeConflictFile(r, root, name, d.f, true, treeFile{}, false)
					conflictEntries = append(conflictEntries,
						&index.Entry{Name: name, Hash: b.hash, Mode: b.mode, Stage: 1},
						&index.Entry{Name: name, Hash: d.f.hash, Mode: d.f.mode, Stage: 2})
					continue
				}
				h, err := storeBlob(r, merged)
				if err != nil {
					return fail(stderr, "%s", err)
				}
				if err := os.WriteFile(filepath.Join(root, name), merged, 0o644); err != nil {
					return fail(stderr, "%s", err)
				}
				newIdx[name] = treeFile{hash: h, mode: d.f.mode}
			}
		case !bok || (d.ok && d.f == b) || !d.ok:
			// Ours untouched since the stash's base: theirs comes whole.
			if err := writeBlobTo(r, s.hash, filepath.Join(root, name)); err != nil {
				return fail(stderr, "%s", err)
			}
			newIdx[name] = s
		default:
			if d.f == s {
				continue // already there
			}
			merged, ok := mergeFileLines(r, b, bok, d.f, true, s, true)
			if !ok {
				conflicts = append(conflicts, name)
				writeConflictFile(r, root, name, d.f, true, s, true)
				if bok {
					conflictEntries = append(conflictEntries, &index.Entry{Name: name, Hash: b.hash, Mode: b.mode, Stage: 1})
				}
				conflictEntries = append(conflictEntries,
					&index.Entry{Name: name, Hash: d.f.hash, Mode: d.f.mode, Stage: 2},
					&index.Entry{Name: name, Hash: s.hash, Mode: s.mode, Stage: 3})
				delete(newIdx, name)
				continue
			}
			h, err := storeBlob(r, merged)
			if err != nil {
				return fail(stderr, "%s", err)
			}
			if err := os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o755); err != nil {
				return fail(stderr, "%s", err)
			}
			if err := os.WriteFile(filepath.Join(root, name), merged, 0o644); err != nil {
				return fail(stderr, "%s", err)
			}
			newIdx[name] = treeFile{hash: h, mode: s.mode}
		}
	}

	entries := make([]*index.Entry, 0, len(newIdx)+len(conflictEntries))
	for n, f := range newIdx {
		entries = append(entries, &index.Entry{Name: n, Hash: f.hash, Mode: f.mode, Stage: 0})
	}
	entries = append(entries, conflictEntries...)
	idx.Entries = entries

	if len(conflicts) > 0 {
		if err := r.Storer.SetIndex(idx); err != nil {
			return fail(stderr, "%s", err)
		}
		for _, name := range conflicts {
			fmt.Fprintf(stdout, "CONFLICT (content): Merge conflict in %s\n", name)
		}
		return fail(stderr, "Automatic merge failed; fix conflicts and then commit the result.")
	}

	// --index: the staged part of the entry goes back into the index.
	if withIndex {
		if it, err := treeOf(r, c.ParentHashes[1]); err == nil {
			itf := treeFiles(it)
			for name, f := range itf {
				if b, ok := bf[name]; ok && b == f {
					continue // was not staged
				}
				if s, ok := sf[name]; ok && s == f {
					setIndexEntry(idx, name, f)
				}
			}
			for name := range bf {
				if _, ok := itf[name]; !ok {
					removeIndex(idx, name, false) // a staged deletion
				}
			}
		}
	}
	if err := r.Storer.SetIndex(idx); err != nil {
		return fail(stderr, "%s", err)
	}
	if pop {
		if err := dropStash(r, root, rev); err != nil {
			return fail(stderr, "%s", err)
		}
		fmt.Fprintf(stdout, "Dropped %s (%s)\n", rev, entry.hash.String())
	}
	return nil
}

// engineStashDrop forgets an entry, the ones above it sliding down.
func engineStashDrop(r *gitlib.Repository, root string, args []string, stdout, stderr io.Writer) error {
	rev := "stash@{0}"
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			rev = a
		}
	}
	entry, err := stashAt(r, root, rev)
	if err != nil {
		return fail(stderr, "%s", err)
	}
	if err := dropStash(r, root, rev); err != nil {
		return fail(stderr, "%s", err)
	}
	fmt.Fprintf(stdout, "Dropped %s (%s)\n", rev, entry.hash.String())
	return nil
}

// dropStash takes the entry rev names out of the reflog and the ref.
func dropStash(r *gitlib.Repository, root, rev string) error {
	entries := readStashLog(r, root)
	n := 0
	if strings.HasPrefix(rev, "stash@{") && strings.HasSuffix(rev, "}") {
		n, _ = strconv.Atoi(rev[len("stash@{") : len(rev)-1])
	}
	if n < 0 || n >= len(entries) {
		return fmt.Errorf("log for 'stash' only has %d entries", len(entries))
	}
	at := len(entries) - 1 - n
	entries = append(entries[:at], entries[at+1:]...)
	return writeStashLog(r, root, entries)
}

// engineStashBranch makes a branch where the stash was taken, checks it
// out and applies the stash there, dropping it once it lands clean.
func engineStashBranch(r *gitlib.Repository, root string, args []string, stdout, stderr io.Writer) error {
	if len(args) < 1 {
		return fail(stderr, "stash branch needs a name")
	}
	name := args[0]
	rev := "stash@{0}"
	if len(args) > 1 && !strings.HasPrefix(args[1], "-") {
		rev = args[1]
	}
	entry, err := stashAt(r, root, rev)
	if err != nil {
		return fail(stderr, "%s", err)
	}
	c, err := object.GetCommit(r.Storer, entry.hash)
	if err != nil || len(c.ParentHashes) == 0 {
		return fail(stderr, "%s is not a stash entry", rev)
	}
	base := c.ParentHashes[0]
	if _, err := r.Storer.Reference(plumbing.NewBranchReferenceName(name)); err == nil {
		return fail(stderr, "a branch named '%s' already exists", name)
	}
	if err := r.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(name), base)); err != nil {
		return fail(stderr, "%s", err)
	}
	if err := engineSwitch(r, root, "switch", []string{name}, stderr); err != nil {
		return err
	}
	return engineStashApply(r, root, true, []string{rev}, stdout, stderr)
}

// engineStashShow prints the patch a stash holds: its tracked changes
// against its base, and the untracked files it carried as additions.
func engineStashShow(r *gitlib.Repository, root string, args []string, stdout, stderr io.Writer) error {
	rev, context := "stash@{0}", 3
	for _, a := range args {
		switch {
		case strings.HasPrefix(a, "-U"):
			context, _ = strconv.Atoi(a[2:])
		case a == "--patch", a == "-p", a == "-M", a == "--include-untracked", a == "-u":
		default:
			if !strings.HasPrefix(a, "-") {
				rev = a
			}
		}
	}
	entry, err := stashAt(r, root, rev)
	if err != nil {
		return fail(stderr, "%s", err)
	}
	c, err := object.GetCommit(r.Storer, entry.hash)
	if err != nil || len(c.ParentHashes) == 0 {
		return fail(stderr, "%s is not a stash entry", rev)
	}
	bt, err := treeOf(r, c.ParentHashes[0])
	if err != nil {
		return fail(stderr, "%s", err)
	}
	st, err := treeOf(r, entry.hash)
	if err != nil {
		return fail(stderr, "%s", err)
	}
	if err := writePatch(bt, st, nil, context, stdout); err != nil {
		return fail(stderr, "%s", err)
	}
	if len(c.ParentHashes) >= 3 {
		if ut, err := treeOf(r, c.ParentHashes[2]); err == nil {
			if err := writePatch(emptyTree(r), ut, nil, context, stdout); err != nil {
				return fail(stderr, "%s", err)
			}
		}
	}
	return nil
}

// stashDecorations names the stash entries a hash holds, for %D.
func stashDecorations(r *gitlib.Repository, root string) map[string]string {
	out := map[string]string{}
	entries := readStashLog(r, root)
	for i := len(entries) - 1; i >= 0; i-- {
		n := len(entries) - 1 - i
		name := "refs/stash"
		if n > 0 {
			name = fmt.Sprintf("stash@{%d}", n)
		}
		h := entries[i].hash.String()
		out[h] = joinDeco(out[h], name)
	}
	return out
}

// stashResolved lets the log and rev-parse read stash@{n}: go-git's
// resolver has no case for the reflog syntax, so it is answered here.
func stashResolved(r *gitlib.Repository, root, rev string) (plumbing.Hash, bool) {
	if rev != "stash" && rev != "refs/stash" && !strings.HasPrefix(rev, "stash@{") {
		return plumbing.ZeroHash, false
	}
	e, err := stashAt(r, root, rev)
	if err != nil {
		return plumbing.ZeroHash, false
	}
	return e.hash, true
}
