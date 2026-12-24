package git

// The engine: go-git in the place of the git binary, for computers where
// the sandbox cannot run one. HarmonyOS's app sandbox forbids executing
// a file of the user's folders, so the gits of brew and the system stay
// out of reach there. The engine reads the same commands and prints what
// git prints, so the parsing of the app stays as it is.
//
// The network ones (fetch, push, pull, ls-remote) run through go-git's
// transports in engine_net.go, with merge and rebase beside them; clone,
// revert still says so in git's fatal words' place.

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	gitlib "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	fdiff "github.com/go-git/go-git/v5/plumbing/format/diff"
	"github.com/go-git/go-git/v5/plumbing/format/gitignore"
	"github.com/go-git/go-git/v5/plumbing/format/index"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
)

// runEngine runs a git command with the engine, printing what git would
// print on stdout and its fatal messages on stderr.
func runEngine(ctx context.Context, dir string, stdin io.Reader, stdout, stderr io.Writer, args []string) error {
	// The flags every call shares, which the engine answers by itself.
	i := 0
	for i < len(args) {
		if args[i] == "-c" && i+1 < len(args) {
			i += 2
			continue
		}
		if args[i] == "--no-optional-locks" || args[i] == "--no-pager" {
			i++
			continue
		}
		break
	}
	args = args[i:]
	if len(args) == 0 {
		return nil
	}
	cmd, rest := args[0], args[1:]

	if cmd == "init" {
		return engineInit(dir, rest, stderr)
	}

	root, repo, err := openAt(dir)
	if err != nil {
		fmt.Fprint(stderr, "fatal: not a git repository (or any of the parent directories): .git\n")
		return fmt.Errorf("not a git repository: %s", dir)
	}

	if cmd == "config" {
		return engineConfig(repo, rest, stdout, stderr)
	}
	ig := newIgnorer(root)

	switch cmd {
	case "rev-parse":
		return engineRevParse(repo, root, rest, stdout, stderr)
	case "status":
		return engineStatus(repo, root, ig, stdout, stderr)
	case "log":
		return engineLog(repo, root, rest, stdout, stderr)
	case "diff":
		return engineDiff(repo, root, rest, stdout, stderr)
	case "show":
		return engineShow(repo, rest, stdout, stderr)
	case "for-each-ref":
		return engineForEachRef(repo, rest, stdout, stderr)
	case "show-ref":
		return engineShowRef(repo, stdout, stderr)
	case "cat-file":
		return engineCatFile(repo, rest, stdout, stderr)
	case "ls-files":
		return engineLsFiles(repo, root, ig, stdout, stderr)
	case "check-attr":
		return nil // the app reads its answer as "no files marked generated"
	case "merge-base":
		return engineMergeBase(repo, rest, stdout, stderr)
	case "check-ref-format":
		return engineCheckRefFormat(rest, stdout, stderr)
	case "remote":
		return engineRemote(repo, rest, stdout, stderr)
	case "add":
		return engineAdd(repo, root, ig, rest, stderr)
	case "rm":
		return engineRm(repo, root, rest, stderr)
	case "commit":
		return engineCommit(repo, rest, stderr)
	case "restore":
		return engineRestore(repo, root, rest, stderr)
	case "reset":
		return engineReset(repo, root, rest, stderr)
	case "switch", "checkout":
		return engineSwitch(repo, root, cmd, rest, stderr)
	case "branch":
		return engineBranch(repo, rest, stderr)
	case "tag":
		return engineTag(repo, rest, stderr)
	case "fetch":
		return engineFetch(ctx, repo, root, rest, stdout, stderr)
	case "push":
		return enginePush(ctx, repo, root, rest, stdout, stderr)
	case "pull":
		return enginePull(ctx, repo, root, rest, stdout, stderr)
	case "ls-remote":
		return engineLsRemote(ctx, repo, root, rest, stdout, stderr)
	case "merge":
		return engineMerge(ctx, repo, root, rest, stdout, stderr)
	case "rebase":
		return engineRebase(ctx, repo, root, rest, stdout, stderr)
	case "stash":
		log.Printf("gitkleen: engine: stash %s", strings.Join(rest, " "))
		return engineStash(repo, root, ig, rest, stdout, stderr)
	case "apply":
		log.Printf("gitkleen: engine: apply %s", strings.Join(rest, " "))
		return engineApply(repo, root, stdin, rest, stderr)
	}

	fmt.Fprintf(stderr, "fatal: %s is not supported by the built-in git engine yet; run GitKleen where a git binary works for it\n", cmd)
	return fmt.Errorf("unsupported: %s", cmd)
}

// engineRunner is a Runner whose git the engine answers. The files of
// the computer it reads as the local Runner does.
type engineRunner struct{ local *local }

func (e *engineRunner) Exec(ctx context.Context, dir string, env []string, stdin io.Reader, stdout, stderr io.Writer, args ...string) error {
	return runEngine(ctx, dir, stdin, stdout, stderr, args)
}

func (e *engineRunner) ReadFile(_ context.Context, path string) ([]byte, error) {
	return os.ReadFile(path)
}

func (e *engineRunner) WriteFile(_ context.Context, path string, data []byte) error {
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode()
	} else if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, mode)
}

func (e *engineRunner) RemoveAll(_ context.Context, path string) error { return os.RemoveAll(path) }
func (e *engineRunner) Exists(_ context.Context, path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
func (e *engineRunner) Join(dir, rel string) string { return filepath.Join(dir, rel) }
func (e *engineRunner) Host() string                { return "" }

// fail writes git's fatal line and returns the error of the call.
func fail(stderr io.Writer, format string, a ...any) error {
	fmt.Fprintf(stderr, "fatal: "+format+"\n", a...)
	return fmt.Errorf(format, a...)
}

// ---- repository helpers ----

// openAt opens the repository dir is in, walking up for the .git folder
// as rev-parse --show-toplevel finds it.
func openAt(dir string) (string, *gitlib.Repository, error) {
	d := dir
	for {
		if fi, err := os.Stat(filepath.Join(d, ".git")); err == nil && fi.IsDir() {
			break
		}
		parent := filepath.Dir(d)
		if parent == d {
			return "", nil, os.ErrNotExist
		}
		d = parent
	}
	repo, err := gitlib.PlainOpenWithOptions(d, &gitlib.PlainOpenOptions{DetectDotGit: false})
	if err != nil {
		return "", nil, err
	}
	return d, repo, nil
}

// engineInit makes an empty repository, with its first branch named.
func engineInit(dir string, args []string, stderr io.Writer) error {
	branch := ""
	for i := 0; i < len(args); i++ {
		if args[i] == "-b" && i+1 < len(args) {
			branch = args[i+1]
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fail(stderr, "%s", err)
	}
	repo, err := gitlib.PlainInit(dir, false)
	if err != nil {
		return fail(stderr, "%s", err)
	}
	if branch != "" {
		if err := repo.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, plumbing.NewBranchReferenceName(branch))); err != nil {
			return fail(stderr, "%s", err)
		}
	}
	return nil
}

// headBranch is the branch HEAD names, "" when HEAD is detached.
func headBranch(r *gitlib.Repository) string {
	ref, err := r.Storer.Reference(plumbing.HEAD)
	if err != nil || ref.Type() != plumbing.SymbolicReference {
		return ""
	}
	return strings.TrimPrefix(ref.Target().String(), "refs/heads/")
}

// headHash is the commit HEAD names, false when HEAD is unborn.
func headHash(r *gitlib.Repository) (plumbing.Hash, bool) {
	res, err := storer.ResolveReference(r.Storer, plumbing.HEAD)
	if err != nil || res.Hash() == plumbing.ZeroHash {
		return plumbing.ZeroHash, false
	}
	if _, err := object.GetCommit(r.Storer, res.Hash()); err != nil {
		return plumbing.ZeroHash, false
	}
	return res.Hash(), true
}

// upstreamOf is a branch's upstream, as branch.<name>.remote and .merge
// name it, "" for none.
func upstreamOf(r *gitlib.Repository, branch string) string {
	if branch == "" {
		return ""
	}
	cfg, err := r.Config()
	if err != nil {
		return ""
	}
	b := cfg.Branches[branch]
	if b == nil || b.Remote == "" || b.Merge == "" {
		return ""
	}
	short := strings.TrimPrefix(string(b.Merge), "refs/heads/")
	if b.Remote == "." {
		return short
	}
	return b.Remote + "/" + short
}

// resolveRev resolves a revision, as rev-parse reads one. @{upstream}
// and @{u} are answered here: go-git's parser reads them but its
// resolver has no case for them, so every push dialog (Outgoing asks
// @{upstream}..HEAD) failed with bad revision.
func resolveRev(r *gitlib.Repository, rev string) (plumbing.Hash, error) {
	if rest, ok := cutUpstream(rev); ok {
		branch := rest
		if branch == "" {
			branch = headBranch(r)
		}
		up := upstreamOf(r, branch)
		if up == "" {
			return plumbing.ZeroHash, fmt.Errorf("no upstream configured for branch '%s'", branch)
		}
		return resolveRev(r, up)
	}
	h, err := r.ResolveRevision(plumbing.Revision(rev))
	if err != nil {
		return plumbing.ZeroHash, err
	}
	return *h, nil
}

// cutUpstream splits <branch>@{upstream} or @{u} into the branch ("" for
// the current one), true when rev is one of those.
func cutUpstream(rev string) (string, bool) {
	for _, suffix := range []string{"@{upstream}", "@{u}"} {
		if strings.HasSuffix(rev, suffix) {
			return strings.TrimSuffix(rev, suffix), true
		}
	}
	return "", false
}

// peelCommit follows a tag object to the commit it names, false when the
// object is not a commit.
func peelCommit(r *gitlib.Repository, h plumbing.Hash) (plumbing.Hash, bool) {
	obj, err := r.Storer.EncodedObject(plumbing.AnyObject, h)
	if err != nil {
		return h, false
	}
	switch obj.Type() {
	case plumbing.CommitObject:
		return h, true
	case plumbing.TagObject:
		t, err := object.GetTag(r.Storer, h)
		if err != nil {
			return h, false
		}
		return peelCommit(r, t.Target)
	}
	return h, false
}

func treeOf(r *gitlib.Repository, h plumbing.Hash) (*object.Tree, error) {
	c, err := object.GetCommit(r.Storer, h)
	if err != nil {
		return nil, err
	}
	return c.Tree()
}

// emptyTree is the tree of nothing, as a root commit's parent.
func emptyTree(r *gitlib.Repository) *object.Tree { return &object.Tree{} }

// blobAt reads a file of a tree, false for one absent.
func blobAt(t *object.Tree, path string) ([]byte, bool) {
	f, err := t.File(path)
	if err != nil {
		return nil, false
	}
	rd, err := f.Blob.Reader()
	if err != nil {
		return nil, false
	}
	defer rd.Close()
	data, err := io.ReadAll(rd)
	return data, err == nil
}

// fileHash is the blob hash of a file on the disk.
func fileHash(path string) (plumbing.Hash, filemode.FileMode, int64, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return plumbing.ZeroHash, filemode.Empty, 0, err
	}
	mode := filemode.Regular
	if fi.Mode()&0o111 != 0 {
		mode = filemode.Executable
	}
	f, err := os.Open(path)
	if err != nil {
		return plumbing.ZeroHash, mode, 0, err
	}
	defer f.Close()
	h := plumbing.NewHasher(plumbing.BlobObject, fi.Size())
	if _, err := io.Copy(h, f); err != nil {
		return plumbing.ZeroHash, mode, 0, err
	}
	return h.Sum(), mode, fi.Size(), nil
}

// storeFileBlob hashes a file of the disk into the object store, as add
// does, and answers its hash, mode and size.
func storeFileBlob(r *gitlib.Repository, path string) (plumbing.Hash, filemode.FileMode, int64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return plumbing.ZeroHash, filemode.Empty, 0, err
	}
	mode := filemode.Regular
	if len(data) > 0 && data[0] != 0 {
		if fi, err := os.Stat(path); err == nil && fi.Mode()&0o111 != 0 {
			mode = filemode.Executable
		}
	}
	h, err := storeBlob(r, data)
	if err != nil {
		return plumbing.ZeroHash, mode, 0, err
	}
	return h, mode, int64(len(data)), nil
}

// storeBlob writes a blob into the object store.
func storeBlob(r *gitlib.Repository, data []byte) (plumbing.Hash, error) {
	obj := r.Storer.NewEncodedObject()
	obj.SetType(plumbing.BlobObject)
	obj.SetSize(int64(len(data)))
	w, err := obj.Writer()
	if err != nil {
		return plumbing.ZeroHash, err
	}
	if _, err := w.Write(data); err != nil {
		w.Close()
		return plumbing.ZeroHash, err
	}
	if err := w.Close(); err != nil {
		return plumbing.ZeroHash, err
	}
	return r.Storer.SetEncodedObject(obj)
}

type treeFile struct {
	hash plumbing.Hash
	mode filemode.FileMode
}

// treeFiles is a tree's files, by their whole path with slashes.
func treeFiles(t *object.Tree) map[string]treeFile {
	files := map[string]treeFile{}
	walker := object.NewTreeWalker(t, true, nil)
	defer walker.Close()
	for {
		name, entry, err := walker.Next()
		if err != nil {
			break
		}
		if entry.Mode == filemode.Dir {
			continue
		}
		files[name] = treeFile{hash: entry.Hash, mode: entry.Mode}
	}
	return files
}

func indexNodes(idx *index.Index) map[string]treeFile {
	nodes := map[string]treeFile{}
	for _, e := range idx.Entries {
		if e.Stage == 0 {
			nodes[e.Name] = treeFile{hash: e.Hash, mode: e.Mode}
		}
	}
	return nodes
}

// indexTree writes the index's stage-0 tree into the object store, as
// write-tree does, for the diffs read it.
func indexTree(r *gitlib.Repository, idx *index.Index) (*object.Tree, error) {
	return buildTree(r, indexNodes(idx))
}

// diskTree writes a tree of the files named as the disk holds them, the
// absent ones apart, for the diffs read it.
func diskTree(r *gitlib.Repository, root string, nodes map[string]treeFile) (*object.Tree, error) {
	disk := map[string]treeFile{}
	for name := range nodes {
		h, mode, _, err := storeFileBlob(r, filepath.Join(root, name))
		if err != nil {
			continue // deleted from the worktree
		}
		disk[name] = treeFile{hash: h, mode: mode}
	}
	return buildTree(r, disk)
}

func buildTree(r *gitlib.Repository, files map[string]treeFile) (*object.Tree, error) {
	type node struct {
		dirs  map[string]*node
		files map[string]treeFile
	}
	top := &node{dirs: map[string]*node{}, files: map[string]treeFile{}}
	for name, f := range files {
		parts := strings.Split(name, "/")
		n := top
		for _, p := range parts[:len(parts)-1] {
			if n.dirs[p] == nil {
				n.dirs[p] = &node{dirs: map[string]*node{}, files: map[string]treeFile{}}
			}
			n = n.dirs[p]
		}
		n.files[parts[len(parts)-1]] = f
	}
	var build func(n *node) (plumbing.Hash, error)
	build = func(n *node) (plumbing.Hash, error) {
		names := make([]string, 0, len(n.dirs)+len(n.files))
		for name := range n.dirs {
			names = append(names, name+"/")
		}
		for name := range n.files {
			names = append(names, name)
		}
		sort.Strings(names)
		var entries []object.TreeEntry
		for _, name := range names {
			if strings.HasSuffix(name, "/") {
				h, err := build(n.dirs[strings.TrimSuffix(name, "/")])
				if err != nil {
					return plumbing.ZeroHash, err
				}
				entries = append(entries, object.TreeEntry{Name: strings.TrimSuffix(name, "/"), Mode: filemode.Dir, Hash: h})
				continue
			}
			f := n.files[name]
			entries = append(entries, object.TreeEntry{Name: name, Mode: f.mode, Hash: f.hash})
		}
		t := &object.Tree{Entries: entries}
		obj := r.Storer.NewEncodedObject()
		obj.SetType(plumbing.TreeObject)
		if err := t.Encode(obj); err != nil {
			return plumbing.ZeroHash, err
		}
		h, err := r.Storer.SetEncodedObject(obj)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		return h, nil
	}
	h, err := build(top)
	if err != nil {
		return nil, err
	}
	return object.GetTree(r.Storer, h)
}

// writePatch prints the unified patch of two trees, its paths filtered.
func writePatch(from, to *object.Tree, paths []string, context int, stdout io.Writer) error {
	changes, err := object.DiffTree(from, to)
	if err != nil {
		return err
	}
	if len(paths) > 0 {
		var kept object.Changes
		for _, c := range changes {
			name := c.To.Name
			if name == "" {
				name = c.From.Name
			}
			if matchPathspec(name, paths) {
				kept = append(kept, c)
			}
		}
		changes = kept
	}
	patch, err := changes.Patch()
	if err != nil {
		return err
	}
	return fdiff.NewUnifiedEncoder(stdout, context).Encode(patch)
}

func matchPathspec(name string, paths []string) bool {
	for _, q := range paths {
		q = strings.TrimPrefix(q, "./")
		if q == "." || q == "" {
			return true
		}
		if name == q || strings.HasPrefix(name, q+"/") || strings.HasPrefix(q, name+"/") {
			return true
		}
	}
	return false
}

// ---- the ignorer: the .gitignore of the root, and info/exclude ----

type ignorer struct {
	m gitignore.Matcher
}

func newIgnorer(root string) *ignorer {
	var ps []gitignore.Pattern
	for _, rel := range []string{".gitignore", filepath.Join(".git", "info", "exclude")} {
		data, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			ps = append(ps, gitignore.ParsePattern(line, nil))
		}
	}
	return &ignorer{m: gitignore.NewMatcher(ps)}
}

// ignored tells whether a path of the worktree, named with slashes, is
// excluded. Patterns of folders beside the root are not read yet.
func (ig *ignorer) ignored(name string, isDir bool) bool {
	if ig.m == nil {
		return false
	}
	return ig.m.Match(strings.Split(name, "/"), isDir)
}

// ---- rev-parse ----

func engineRevParse(r *gitlib.Repository, root string, args []string, stdout, stderr io.Writer) error {
	quiet := false
	revs := []string{}
	for _, a := range args {
		switch a {
		case "--verify", "--is-inside-work-tree":
		case "-q":
			quiet = true
		case "--show-toplevel":
			fmt.Fprintln(stdout, filepath.ToSlash(root))
		case "--absolute-git-dir":
			fmt.Fprintln(stdout, filepath.ToSlash(filepath.Join(root, ".git")))
		default:
			revs = append(revs, a)
		}
	}
	for _, rev := range revs {
		h, err := resolveRev(r, rev)
		if err != nil {
			if sh, ok := stashResolved(r, root, rev); ok {
				fmt.Fprintln(stdout, sh.String())
				continue
			}
			if !quiet {
				fmt.Fprintf(stderr, "fatal: bad revision '%s'\n", rev)
			}
			return fmt.Errorf("bad revision '%s'", rev)
		}
		fmt.Fprintln(stdout, h.String())
	}
	return nil
}

// ---- status --porcelain=v2 --branch -z --untracked-files=all ----

func engineStatus(r *gitlib.Repository, root string, ig *ignorer, stdout, stderr io.Writer) error {
	idx, err := r.Storer.Index()
	if err != nil {
		return fail(stderr, "%s", err)
	}
	idxFiles, unmerged := statusIndex(idx)
	branch := headBranch(r)

	head := map[string]treeFile{}
	if h, ok := headHash(r); ok {
		if t, err := treeOf(r, h); err == nil {
			head = treeFiles(t)
		}
	}

	fmt.Fprintf(stdout, "# branch.head %s\x00", cmpOrDetached(branch))
	if up := upstreamOf(r, branch); up != "" {
		fmt.Fprintf(stdout, "# branch.upstream %s\x00", up)
		if h, ok := headHash(r); ok {
			if uh, err := resolveRev(r, up); err == nil {
				ahead, behind := aheadBehind(r, h, uh)
				fmt.Fprintf(stdout, "# branch.ab +%d -%d\x00", ahead, behind)
			}
		}
	}

	// The union of the two maps, each path once: a path with both a staged
	// and an unmerged entry would otherwise be listed twice.
	paths := make([]string, 0, len(idxFiles)+len(unmerged))
	for p := range idxFiles {
		paths = append(paths, p)
	}
	for p := range unmerged {
		if _, both := idxFiles[p]; !both {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)

	for _, p := range paths {
		if unmerged[p] {
			fmt.Fprintf(stdout, "u UU N... 0 0 0 0 000000 000000 000000 %s\x00", p)
			continue
		}
		// comma-ok, not a bare lookup: the two answer differently, and the
		// difference is the whole diagnosis. A path of idxFiles' own keys
		// cannot be absent, so "missing" means the map itself changed under
		// us; "present but nil" means an entry was stored nil. Either way
		// reading e.Mode would dereference NULL and kill the process on a
		// background goroutine, where no recover runs -- so say it and skip.
		e, ok := idxFiles[p]
		if !ok || e == nil {
			log.Printf("gitkleen: status: index entry lost for %q (present=%t, files=%d, unmerged=%d, entries=%d, version=%d)",
				p, ok, len(idxFiles), len(unmerged), len(idx.Entries), idx.Version)
			continue
		}
		hf, inHead := head[p]

		var x, y byte = '.', '.'
		if inHead {
			if e.Hash != hf.hash || e.Mode != hf.mode {
				x = 'M'
			}
		} else {
			x = 'A'
		}
		dh, dmode, _, derr := fileHash(filepath.Join(root, p))
		switch {
		case derr != nil:
			y = 'D'
		case dh != e.Hash || dmode != e.Mode:
			y = 'M'
		}
		if x == '.' && y == '.' {
			continue
		}
		fmt.Fprintf(stdout, "1 %c%c N... %s %s %s %s %s %s\x00",
			x, y,
			modeOrZero(hf, inHead), e.Mode.String(), modeOr(dmode, derr),
			hashOrZero(hf, inHead), hash8(e.Hash), p)
	}

	// The untracked ones, every file of them, the ignored ones apart.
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
		if _, ok := idxFiles[rel]; ok || unmerged[rel] || ig.ignored(rel, false) {
			return nil
		}
		fmt.Fprintf(stdout, "? %s\x00", rel)
		return nil
	})
	return nil
}

func cmpOrDetached(branch string) string {
	if branch == "" {
		return "(detached)"
	}
	return branch
}

func statusIndex(idx *index.Index) (map[string]*index.Entry, map[string]bool) {
	files := map[string]*index.Entry{}
	unmerged := map[string]bool{}
	for _, e := range idx.Entries {
		if e.Stage > 0 {
			unmerged[e.Name] = true
			continue
		}
		files[e.Name] = e
	}
	return files, unmerged
}

func modeOrZero(f treeFile, ok bool) string {
	if !ok {
		return "000000"
	}
	return f.mode.String()
}

func modeOr(m filemode.FileMode, err error) string {
	if err != nil {
		return "000000"
	}
	return m.String()
}

func hashOrZero(f treeFile, ok bool) string {
	if !ok {
		return "00000000"
	}
	return hash8(f.hash)
}

func hash8(h plumbing.Hash) string {
	s := h.String()
	return s[:min(8, len(s))]
}

func hasTrackedUnder(idx *index.Index, dir string) bool {
	for _, e := range idx.Entries {
		if e.Stage == 0 && strings.HasPrefix(e.Name, dir+"/") {
			return true
		}
	}
	return false
}

func aheadBehind(r *gitlib.Repository, head, up plumbing.Hash) (int, int) {
	onHead := map[plumbing.Hash]bool{}
	walkParents(r, head, func(h plumbing.Hash) bool {
		onHead[h] = true
		return true
	})
	onUp := map[plumbing.Hash]bool{}
	walkParents(r, up, func(h plumbing.Hash) bool {
		onUp[h] = true
		return true
	})
	ahead, behind := 0, 0
	for h := range onHead {
		if !onUp[h] {
			ahead++
		}
	}
	for h := range onUp {
		if !onHead[h] {
			behind++
		}
	}
	return ahead, behind
}

// walkParents visits a commit and every ancestor, once each. When fn
// returns false, that line's walk stops at it.
func walkParents(r *gitlib.Repository, tip plumbing.Hash, fn func(plumbing.Hash) bool) {
	seen := map[plumbing.Hash]bool{}
	stack := []plumbing.Hash{tip}
	for len(stack) > 0 {
		h := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[h] {
			continue
		}
		seen[h] = true
		if !fn(h) {
			continue
		}
		if c, err := object.GetCommit(r.Storer, h); err == nil {
			stack = append(stack, c.ParentHashes...)
		}
	}
}

// ---- log ----

func engineLog(r *gitlib.Repository, root string, args []string, stdout, stderr io.Writer) error {
	var format string
	limit := 0
	reverse := false
	var pathFilter []string
	var items []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case strings.HasPrefix(a, "--format="):
			format = strings.TrimPrefix(a, "--format=")
		case a == "-1":
			limit = 1
		case a == "-n":
			if i+1 < len(args) {
				i++
				if n, err := strconv.Atoi(args[i]); err == nil {
					limit = n
				}
			}
		case a == "--reverse":
			reverse = true
		case a == "-z" || a == "--date-order" || a == "--parents" || a == "--no-color" || strings.HasPrefix(a, "--encoding="):
		case a == "--":
			pathFilter = args[i+1:]
			i = len(args)
		default:
			items = append(items, a)
		}
	}

	var pos, neg []plumbing.Hash
	flip := false
	add := func(h plumbing.Hash, excluded bool) {
		if excluded {
			neg = append(neg, h)
		} else {
			pos = append(pos, h)
		}
	}
	refSets := func(prefix string) {
		refs, _ := r.Storer.IterReferences()
		refs.ForEach(func(ref *plumbing.Reference) error {
			if ref.Type() == plumbing.HashReference && strings.HasPrefix(string(ref.Name()), prefix) {
				if h, ok := peelCommit(r, ref.Hash()); ok {
					add(h, flip)
				}
			}
			return nil
		})
	}
	unborn := false
	for _, it := range items {
		switch it {
		case "--branches":
			refSets("refs/heads/")
		case "--tags":
			refSets("refs/tags/")
		case "--remotes":
			refSets("refs/remotes/")
		case "--not":
			flip = true
		default:
			if strings.Contains(it, "..") && !strings.HasPrefix(it, "@{") {
				from, to, _ := strings.Cut(it, "..")
				if from == "" {
					from = "HEAD"
				}
				fh, err := resolveRev(r, from)
				if err != nil {
					return fail(stderr, "bad revision '%s'", from)
				}
				th, err := resolveRev(r, to)
				if err != nil {
					return fail(stderr, "bad revision '%s'", to)
				}
				add(th, false)
				add(fh, true)
				continue
			}
			h, err := resolveRev(r, it)
			if err != nil {
				if sh, ok := stashResolved(r, root, it); ok {
					add(sh, flip)
					continue
				}
				// An empty repository has no HEAD to list; the app reads
				// these words as "no commits yet".
				fmt.Fprintf(stderr, "fatal: bad revision 'HEAD'\n")
				return fmt.Errorf("bad revision")
			}
			if ch, ok := peelCommit(r, h); ok {
				add(ch, flip)
			} else {
				unborn = true
			}
		}
	}
	if unborn && len(pos) == 0 {
		fmt.Fprintf(stderr, "fatal: bad revision 'HEAD'\n")
		return fmt.Errorf("bad revision")
	}

	reach := map[string]*object.Commit{}
	var walk func(h plumbing.Hash)
	walk = func(h plumbing.Hash) {
		if reach[h.String()] != nil {
			return
		}
		c, err := object.GetCommit(r.Storer, h)
		if err != nil {
			return
		}
		reach[h.String()] = c
		for _, p := range c.ParentHashes {
			walk(p)
		}
	}
	for _, h := range pos {
		walk(h)
	}
	if len(neg) > 0 {
		excluded := map[string]bool{}
		var cut func(h plumbing.Hash)
		cut = func(h plumbing.Hash) {
			if excluded[h.String()] {
				return
			}
			excluded[h.String()] = true
			if c, err := object.GetCommit(r.Storer, h); err == nil {
				for _, p := range c.ParentHashes {
					cut(p)
				}
			}
		}
		for _, h := range neg {
			cut(h)
		}
		for k := range excluded {
			delete(reach, k)
		}
	}

	list := make([]*object.Commit, 0, len(reach))
	for _, c := range reach {
		list = append(list, c)
	}
	sort.SliceStable(list, func(i, j int) bool {
		return list[i].Committer.When.After(list[j].Committer.When)
	})
	if reverse {
		for i, j := 0, len(list)-1; i < j; i, j = i+1, j-1 {
			list[i], list[j] = list[j], list[i]
		}
	}
	if limit > 0 && len(list) > limit {
		list = list[:limit]
	}

	var decors map[string]string
	if strings.Contains(format, "%D") {
		decors = decorations(r)
		for h, name := range stashDecorations(r, root) {
			decors[h] = joinDeco(decors[h], name)
		}
	}

	for _, c := range list {
		if len(pathFilter) > 0 && !touches(r, c, pathFilter) {
			continue
		}
		fmt.Fprint(stdout, logLine(c, format, decors))
		fmt.Fprint(stdout, "\x00")
	}
	return nil
}

// touches tells whether a commit changed any of the paths.
func touches(r *gitlib.Repository, c *object.Commit, paths []string) bool {
	t, err := c.Tree()
	if err != nil {
		return false
	}
	var parent *object.Tree
	if len(c.ParentHashes) > 0 {
		if p, err := treeOf(r, c.ParentHashes[0]); err == nil {
			parent = p
		}
	}
	if parent == nil {
		parent = emptyTree(r)
	}
	cur := treeFiles(t)
	before := treeFiles(parent)
	for name := range cur {
		if !matchPathspec(name, paths) {
			continue
		}
		if old, ok := before[name]; ok {
			if nw := cur[name]; nw.hash == old.hash && nw.mode == old.mode {
				continue
			}
		}
		return true
	}
	for name := range before {
		if _, ok := cur[name]; !ok && matchPathspec(name, paths) {
			return true
		}
	}
	return false
}

// logLine writes what git prints for one commit in the format asked.
func logLine(c *object.Commit, format string, decors map[string]string) string {
	subject := firstLine(c.Message)
	switch format {
	case logFormat:
		deco := ""
		if decors != nil {
			deco = decors[c.Hash.String()]
		}
		return strings.Join([]string{
			c.Hash.String(),
			strings.Join(hashStrings(c.ParentHashes), " "),
			c.Author.Name,
			strconv.FormatInt(c.Author.When.Unix(), 10),
			subject,
			deco,
		}, "\x1f")
	case "%B":
		return c.Message
	case "%H\x1f%P\x1f%s":
		return strings.Join([]string{
			c.Hash.String(),
			strings.Join(hashStrings(c.ParentHashes), " "),
			subject,
		}, "\x1f")
	}
	return ""
}

func hashStrings(hs []plumbing.Hash) []string {
	out := make([]string, len(hs))
	for i, h := range hs {
		out[i] = h.String()
	}
	return out
}

// decorations names the refs that point at each commit, as %D reads.
func decorations(r *gitlib.Repository) map[string]string {
	branch := headBranch(r)
	out := map[string]string{}
	add := func(h plumbing.Hash, name string) {
		out[h.String()] = joinDeco(out[h.String()], name)
	}
	refs, _ := r.Storer.IterReferences()
	refs.ForEach(func(ref *plumbing.Reference) error {
		name := string(ref.Name())
		switch {
		case name == string(plumbing.HEAD):
			return nil
		case strings.HasPrefix(name, "refs/heads/"):
			short := strings.TrimPrefix(name, "refs/heads/")
			if short == branch {
				add(ref.Hash(), "HEAD -> "+short)
			} else {
				add(ref.Hash(), short)
			}
		case strings.HasPrefix(name, "refs/tags/"):
			add(ref.Hash(), "tag: "+strings.TrimPrefix(name, "refs/tags/"))
		case strings.HasPrefix(name, "refs/remotes/"):
			add(ref.Hash(), strings.TrimPrefix(name, "refs/remotes/"))
		}
		return nil
	})
	return out
}

func joinDeco(a, b string) string {
	if a == "" {
		return b
	}
	return a + ", " + b
}

// ---- show / diff ----

func engineShow(r *gitlib.Repository, args []string, stdout, stderr io.Writer) error {
	// show :path and show :N:path read the index and its stages.
	if len(args) > 0 && strings.HasPrefix(args[0], ":") {
		spec := args[0]
		stage := 0
		name := spec[1:]
		if i := strings.IndexByte(name, ':'); i >= 0 {
			if n, err := strconv.Atoi(name[:i]); err == nil {
				stage = n
				name = name[i+1:]
			}
		}
		idx, err := r.Storer.Index()
		if err != nil {
			return fail(stderr, "%s", err)
		}
		for _, e := range idx.Entries {
			if e.Name == name && int(e.Stage) == stage {
				return writeBlob(r, e.Hash, stdout)
			}
		}
		return fail(stderr, "path '%s' does not exist (stage %d)", name, stage)
	}

	// show <hash> prints the patch against the first parent.
	context, hash := 3, ""
	for _, a := range args {
		switch {
		case strings.HasPrefix(a, "-U"):
			context, _ = strconv.Atoi(a[2:])
		case a == "--format=" || a == "--patch" || a == "-M" || strings.HasPrefix(a, "--diff-merges="):
		default:
			hash = a
		}
	}
	h, err := resolveRev(r, hash)
	if err != nil {
		return fail(stderr, "bad revision '%s'", hash)
	}
	t, err := treeOf(r, h)
	if err != nil {
		return fail(stderr, "%s", err)
	}
	c, err := object.GetCommit(r.Storer, h)
	if err != nil {
		return fail(stderr, "%s", err)
	}
	if len(c.ParentHashes) == 0 {
		return writePatch(emptyTree(r), t, nil, context, stdout)
	}
	pt, err := treeOf(r, c.ParentHashes[0])
	if err != nil {
		return fail(stderr, "%s", err)
	}
	return writePatch(pt, t, nil, context, stdout)
}

func engineDiff(r *gitlib.Repository, root string, args []string, stdout, stderr io.Writer) error {
	context, staged := 3, false
	var revs, paths []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case strings.HasPrefix(a, "-U"):
			context, _ = strconv.Atoi(a[2:])
		case a == "--cached":
			staged = true
		case a == "-M" || a == "--no-ext-diff":
		case a == "--":
			paths = args[i+1:]
			i = len(args)
		default:
			revs = append(revs, a)
		}
	}

	idx, err := r.Storer.Index()
	if err != nil {
		return fail(stderr, "%s", err)
	}
	itree, err := indexTree(r, idx)
	if err != nil {
		return fail(stderr, "%s", err)
	}

	switch {
	case staged: // the index against HEAD
		from := emptyTree(r)
		if h, ok := headHash(r); ok {
			if from, err = treeOf(r, h); err != nil {
				return fail(stderr, "%s", err)
			}
		}
		return writePatch(from, itree, paths, context, stdout)
	case len(revs) == 2:
		fh, err := resolveRev(r, revs[0])
		if err != nil {
			return fail(stderr, "bad revision '%s'", revs[0])
		}
		th, err := resolveRev(r, revs[1])
		if err != nil {
			return fail(stderr, "bad revision '%s'", revs[1])
		}
		ft, err := treeOf(r, fh)
		if err != nil {
			return fail(stderr, "%s", err)
		}
		tt, err := treeOf(r, th)
		if err != nil {
			return fail(stderr, "%s", err)
		}
		return writePatch(ft, tt, paths, context, stdout)
	case len(revs) == 1: // from a commit to the worktree
		fh, err := resolveRev(r, revs[0])
		if err != nil {
			return fail(stderr, "bad revision '%s'", revs[0])
		}
		ft, err := treeOf(r, fh)
		if err != nil {
			return fail(stderr, "%s", err)
		}
		wtree, err := diskTree(r, root, indexNodes(idx))
		if err != nil {
			return fail(stderr, "%s", err)
		}
		return writePatch(ft, wtree, paths, context, stdout)
	default: // the worktree against the index
		wtree, err := diskTree(r, root, indexNodes(idx))
		if err != nil {
			return fail(stderr, "%s", err)
		}
		return writePatch(itree, wtree, paths, context, stdout)
	}
}

func writeBlob(r *gitlib.Repository, h plumbing.Hash, stdout io.Writer) error {
	data, err := readBlob(r, h)
	if err != nil {
		return err
	}
	_, err = stdout.Write(data)
	return err
}

func engineCatFile(r *gitlib.Repository, args []string, stdout, stderr io.Writer) error {
	if len(args) != 2 || args[0] != "blob" {
		return fail(stderr, "cat-file %v is not answered", args)
	}
	rev, path, _ := strings.Cut(args[1], ":")
	if rev == "" {
		rev = "HEAD"
	}
	h, err := resolveRev(r, rev)
	if err != nil {
		return fail(stderr, "bad revision '%s'", rev)
	}
	t, err := treeOf(r, h)
	if err != nil {
		return fail(stderr, "%s", err)
	}
	data, ok := blobAt(t, path)
	if !ok {
		return fail(stderr, "path '%s' does not exist in '%s'", path, rev)
	}
	_, err = stdout.Write(data)
	return err
}

// ---- for-each-ref / show-ref ----

func engineForEachRef(r *gitlib.Repository, args []string, stdout, stderr io.Writer) error {
	var prefix, format, sortBy string
	for _, a := range args {
		switch {
		case strings.HasPrefix(a, "--format="):
			format = strings.TrimPrefix(a, "--format=")
		case strings.HasPrefix(a, "--sort="):
			sortBy = strings.TrimPrefix(a, "--sort=")
		default:
			prefix = a
		}
	}
	if prefix == "" {
		prefix = "refs/"
	}
	type row struct {
		name string
		line string
		when time.Time
	}
	var rows []row
	refs, _ := r.Storer.IterReferences()
	refs.ForEach(func(ref *plumbing.Reference) error {
		name := string(ref.Name())
		if ref.Type() != plumbing.HashReference || !strings.HasPrefix(name, prefix) {
			return nil
		}
		when := time.Time{}
		if c, err := object.GetCommit(r.Storer, ref.Hash()); err == nil {
			when = c.Committer.When
		} else if t, err := object.GetTag(r.Storer, ref.Hash()); err == nil {
			when = t.Tagger.When
		}
		rows = append(rows, row{name: name, line: formatRef(r, ref, format), when: when})
		return nil
	})
	if sortBy == "-creatordate" {
		sort.SliceStable(rows, func(i, j int) bool { return rows[i].when.After(rows[j].when) })
	} else {
		sort.SliceStable(rows, func(i, j int) bool { return rows[i].name < rows[j].name })
	}
	for _, row := range rows {
		if format == "" {
			// No format: git prints "<hash> <refname>".
			ref, err := r.Storer.Reference(plumbing.ReferenceName(row.name))
			if err != nil {
				continue
			}
			fmt.Fprintf(stdout, "%s %s\n", ref.Hash().String(), row.name)
			continue
		}
		fmt.Fprintln(stdout, row.line)
	}
	return nil
}

// formatRef answers the fields the app reads: the ref's short name, the
// commit a tag names, the tag's own object, its date and subject, a
// branch's upstream and how it stands, as git prints them.
func formatRef(r *gitlib.Repository, ref *plumbing.Reference, format string) string {
	name := string(ref.Name())
	short := name
	short = strings.TrimPrefix(short, "refs/heads/")
	short = strings.TrimPrefix(short, "refs/tags/")
	short = strings.TrimPrefix(short, "refs/remotes/")
	if format == "" {
		return ""
	}
	h := ref.Hash()
	commit := plumbing.ZeroHash
	subject := ""
	when := ""
	if c, err := object.GetCommit(r.Storer, h); err == nil {
		commit = h
		subject = firstLine(c.Message)
		when = strconv.FormatInt(c.Committer.When.Unix(), 10)
	} else if t, err := object.GetTag(r.Storer, h); err == nil {
		subject = firstLine(t.Message)
		when = strconv.FormatInt(t.Tagger.When.Unix(), 10)
		commit = t.Target
	}
	line := strings.ReplaceAll(format, "%00", "\x00")
	line = strings.ReplaceAll(line, "%(refname:short)", short)
	line = strings.ReplaceAll(line, "%(objectname)", h.String())
	line = strings.ReplaceAll(line, "%(*objectname)", commit.String())
	line = strings.ReplaceAll(line, "%(creatordate:unix)", when)
	line = strings.ReplaceAll(line, "%(subject)", subject)
	if strings.Contains(format, "%(upstream") && strings.HasPrefix(name, "refs/heads/") {
		up := upstreamOf(r, short)
		line = strings.ReplaceAll(line, "%(upstream:short)", up)
		track := ""
		if up != "" {
			if uh, err := resolveRev(r, up); err == nil {
				// The track is the branch's own standing against its
				// upstream, whatever HEAD points at now: for-each-ref
				// answers for every ref, not only the checked-out one.
				ahead, behind := aheadBehind(r, ref.Hash(), uh)
				switch {
				case ahead == 0 && behind == 0:
				case behind == 0:
					track = fmt.Sprintf("[ahead %d]", ahead)
				case ahead == 0:
					track = fmt.Sprintf("[behind %d]", behind)
				default:
					track = fmt.Sprintf("[ahead %d, behind %d]", ahead, behind)
				}
			} else {
				track = "[gone]"
			}
		}
		line = strings.ReplaceAll(line, "%(upstream:track)", track)
	}
	return line
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return strings.TrimSpace(s)
}

func engineShowRef(r *gitlib.Repository, stdout, stderr io.Writer) error {
	branch := headBranch(r)
	if branch == "" {
		return fail(stderr, "no HEAD")
	}
	h, ok := headHash(r)
	if !ok {
		return fail(stderr, "no HEAD")
	}
	fmt.Fprintf(stdout, "%s refs/heads/%s\n", h.String(), branch)
	return nil
}

// ---- ls-files: the ignored ones, as the watcher reads them ----

func engineLsFiles(r *gitlib.Repository, root string, ig *ignorer, stdout, stderr io.Writer) error {
	idx, err := r.Storer.Index()
	if err != nil {
		return fail(stderr, "%s", err)
	}
	tracked := map[string]bool{}
	for _, e := range idx.Entries {
		if e.Stage == 0 {
			tracked[e.Name] = true
		}
	}
	var walk func(dir string)
	walk = func(dir string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, d := range entries {
			name := d.Name()
			if name == ".git" {
				continue
			}
			full := filepath.Join(dir, name)
			rel, _ := filepath.Rel(root, full)
			rel = filepath.ToSlash(rel)
			if d.IsDir() {
				switch {
				case tracked[rel]:
					walk(full)
				case ig.ignored(rel, true) && !hasTrackedUnder(idx, rel):
					fmt.Fprintf(stdout, "%s\x00", rel)
				case hasTrackedUnder(idx, rel):
					walk(full)
				case ig.ignored(rel, true):
					fmt.Fprintf(stdout, "%s\x00", rel)
				default:
					walk(full)
				}
				continue
			}
			if !tracked[rel] && ig.ignored(rel, false) {
				fmt.Fprintf(stdout, "%s\x00", rel)
			}
		}
	}
	walk(root)
	return nil
}

// ---- merge-base / ref checks ----

func engineMergeBase(r *gitlib.Repository, args []string, stdout, stderr io.Writer) error {
	isAnc := false
	revs := []string{}
	for _, a := range args {
		if a == "--is-ancestor" {
			isAnc = true
			continue
		}
		revs = append(revs, a)
	}
	if len(revs) < 2 {
		return fail(stderr, "merge-base needs two revisions")
	}
	h1, err := resolveRev(r, revs[0])
	if err != nil {
		return fail(stderr, "bad revision '%s'", revs[0])
	}
	h2, err := resolveRev(r, revs[1])
	if err != nil {
		return fail(stderr, "bad revision '%s'", revs[1])
	}
	if isAnc {
		if isAncestorOf(r, h1, h2) {
			return nil // exit 0, no output
		}
		return fail(stderr, "'%s' is not an ancestor of '%s'", revs[0], revs[1])
	}
	base := mergeBaseOf(r, h1, h2)
	if base == plumbing.ZeroHash {
		return fail(stderr, "no common ancestor")
	}
	fmt.Fprintln(stdout, base.String())
	return nil
}

func isAncestorOf(r *gitlib.Repository, anc, desc plumbing.Hash) bool {
	found := false
	walkParents(r, desc, func(h plumbing.Hash) bool {
		if h == anc {
			found = true
		}
		return !found
	})
	return found
}

// mergeBaseOf is the best common ancestor of two commits.
func mergeBaseOf(r *gitlib.Repository, a, b plumbing.Hash) plumbing.Hash {
	if ca, err := object.GetCommit(r.Storer, a); err == nil {
		if cb, err := object.GetCommit(r.Storer, b); err == nil {
			if bases, err := ca.MergeBase(cb); err == nil && len(bases) > 0 {
				return bases[0].Hash
			}
		}
	}
	inA := map[plumbing.Hash]bool{}
	walkParents(r, a, func(h plumbing.Hash) bool {
		inA[h] = true
		return true
	})
	var commons []plumbing.Hash
	seen := map[plumbing.Hash]bool{}
	stack := []plumbing.Hash{b}
	for len(stack) > 0 {
		h := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[h] {
			continue
		}
		seen[h] = true
		if inA[h] {
			commons = append(commons, h)
			continue // its ancestors are common too, but not the best ones
		}
		if c, err := object.GetCommit(r.Storer, h); err == nil {
			stack = append(stack, c.ParentHashes...)
		}
	}
	for i, c := range commons {
		for _, d := range commons {
			if d != c && isAncestorOf(r, c, d) {
				commons[i] = plumbing.ZeroHash
				break
			}
		}
	}
	for _, c := range commons {
		if c != plumbing.ZeroHash {
			return c
		}
	}
	return plumbing.ZeroHash
}

func engineCheckRefFormat(args []string, stdout, stderr io.Writer) error {
	name := ""
	for _, a := range args {
		if a != "--branch" {
			name = a
		}
	}
	if !validRefName(name) {
		return fail(stderr, "'%s' is not a valid branch name", name)
	}
	fmt.Fprintln(stdout, name)
	return nil
}

func validRefName(name string) bool {
	if name == "" || strings.HasPrefix(name, "-") || strings.HasPrefix(name, "/") ||
		strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".lock") ||
		strings.Contains(name, "..") || strings.Contains(name, "//") || strings.Contains(name, "@{") {
		return false
	}
	for _, c := range name {
		if c < 32 || strings.ContainsRune(" ~^:?*[\\", c) {
			return false
		}
	}
	return true
}

// ---- remote ----

func engineRemote(r *gitlib.Repository, args []string, stdout, stderr io.Writer) error {
	cfg, err := r.Config()
	if err != nil {
		return fail(stderr, "%s", err)
	}
	if len(args) == 0 || args[0] == "-v" {
		names := make([]string, 0, len(cfg.Remotes))
		for n := range cfg.Remotes {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			for _, url := range cfg.Remotes[n].URLs {
				fmt.Fprintf(stdout, "%s\t%s (fetch)\n", n, url)
				fmt.Fprintf(stdout, "%s\t%s (push)\n", n, url)
			}
		}
		return nil
	}
	if len(args) >= 3 && args[0] == "add" {
		cfg.Remotes[args[1]] = &config.RemoteConfig{Name: args[1], URLs: []string{args[2]}}
		return saveConfig(r, cfg, stderr)
	}
	return fail(stderr, "remote %v is not supported by the built-in git engine yet", args)
}

// ---- config ----

func engineConfig(r *gitlib.Repository, args []string, stdout, stderr io.Writer) error {
	global := false
	key, value := "", ""
	for _, a := range args {
		switch a {
		case "--global", "--local", "--get":
			global = global || a == "--global"
		case "--add", "--unset":
		default:
			if key == "" {
				key = a
			} else if value == "" {
				value = a
			}
		}
	}
	if key == "" {
		return fail(stderr, "config needs a key")
	}
	// The global file the sandbox cannot share stays the engine's own
	// affair: safe.directory and the like it has no use for.
	if global {
		return nil
	}
	parts := strings.Split(key, ".")
	if len(parts) != 2 {
		return fail(stderr, "bad config key '%s'", key)
	}
	cfg, err := r.Config()
	if err != nil {
		return fail(stderr, "%s", err)
	}
	if value == "" {
		if v := cfg.Raw.Section(parts[0]).Option(parts[1]); v != "" {
			fmt.Fprintln(stdout, v)
		}
		return nil
	}
	cfg.Raw.Section(parts[0]).SetOption(parts[1], value)
	return saveConfig(r, cfg, stderr)
}

func saveConfig(r *gitlib.Repository, cfg *config.Config, stderr io.Writer) error {
	if err := r.Storer.SetConfig(cfg); err != nil {
		return fail(stderr, "%s", err)
	}
	return nil
}

// ---- the writing commands ----

func engineAdd(r *gitlib.Repository, root string, ig *ignorer, args []string, stderr io.Writer) error {
	idx, err := r.Storer.Index()
	if err != nil {
		return fail(stderr, "%s", err)
	}
	tracked := map[string]*index.Entry{}
	for _, e := range idx.Entries {
		if e.Stage == 0 {
			tracked[e.Name] = e
		}
	}
	paths := []string{}
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			paths = append(paths, args[i+1:]...)
			break
		}
		if args[i] == "--all" || args[i] == "-A" {
			paths = append(paths, ".")
			continue
		}
		paths = append(paths, args[i])
	}

	stage := func(rel string, explicit bool) error {
		full := filepath.Join(root, rel)
		if _, err := os.Stat(full); err != nil {
			// Deleted from the worktree: the index forgets it.
			if _, ok := tracked[rel]; ok {
				removeIndex(idx, rel, false)
			}
			return nil
		}
		_, wasTracked := tracked[rel]
		if !wasTracked && !explicit && ig.ignored(rel, false) {
			return nil
		}
		h, mode, size, err := storeFileBlob(r, full)
		if err != nil {
			return err
		}
		if e, ok := tracked[rel]; ok && e.Mode != filemode.Empty {
			mode = e.Mode
		}
		for _, e := range idx.Entries {
			if e.Name == rel && e.Stage == 0 {
				e.Hash, e.Mode, e.Size = h, mode, uint32(size)
				return nil
			}
		}
		idx.Entries = append(idx.Entries, &index.Entry{
			Name: rel, Hash: h, Mode: mode, Size: uint32(size), Stage: 0,
		})
		return nil
	}

	for _, p := range paths {
		p = strings.TrimPrefix(p, "./")
		full := filepath.Join(root, p)
		fi, err := os.Stat(full)
		if err != nil {
			// A tracked file that has gone: its deletion is staged.
			if _, ok := tracked[p]; ok {
				removeIndex(idx, p, false)
			}
			continue
		}
		if fi.IsDir() {
			deletedUnder := map[string]bool{}
			for name := range tracked {
				if matchPathspec(name, []string{p}) {
					deletedUnder[name] = true
				}
			}
			filepath.WalkDir(full, func(path string, d os.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				rel, rerr := filepath.Rel(root, path)
				if rerr != nil {
					return nil
				}
				rel = filepath.ToSlash(rel)
				if rel == ".git" {
					return filepath.SkipDir
				}
				if d.IsDir() {
					return nil
				}
				delete(deletedUnder, rel)
				return stage(rel, false)
			})
			// The tracked ones that have gone are staged as deletions.
			for name := range deletedUnder {
				removeIndex(idx, name, false)
			}
			continue
		}
		if err := stage(p, true); err != nil {
			return fail(stderr, "%s", err)
		}
	}
	if err := r.Storer.SetIndex(idx); err != nil {
		return fail(stderr, "%s", err)
	}
	return nil
}

// removeIndex takes a path's stage-0 entries out of the index, its whole
// folder when asked.
func removeIndex(idx *index.Index, rel string, dir bool) {
	kept := idx.Entries[:0]
	for _, e := range idx.Entries {
		if e.Stage != 0 {
			kept = append(kept, e)
			continue
		}
		if dir {
			if !strings.HasPrefix(e.Name, rel+"/") && e.Name != rel {
				kept = append(kept, e)
			}
			continue
		}
		if e.Name != rel {
			kept = append(kept, e)
		}
	}
	idx.Entries = kept
}

func engineRm(r *gitlib.Repository, root string, args []string, stderr io.Writer) error {
	idx, err := r.Storer.Index()
	if err != nil {
		return fail(stderr, "%s", err)
	}
	paths := []string{}
	dir := false
	for _, a := range args {
		switch a {
		case "--", "-q", "--cached":
		case "-r":
			dir = true
		default:
			paths = append(paths, strings.TrimPrefix(a, "./"))
		}
	}
	for _, p := range paths {
		removeIndex(idx, p, dir || isTrackedDir(idx, p))
	}
	if err := r.Storer.SetIndex(idx); err != nil {
		return fail(stderr, "%s", err)
	}
	return nil
}

func isTrackedDir(idx *index.Index, path string) bool {
	for _, e := range idx.Entries {
		if e.Stage == 0 && strings.HasPrefix(e.Name, path+"/") {
			return true
		}
	}
	return false
}

// identity reads the user's name and mail, the repo's config first, then
// falls back to the app's own.
func identity(r *gitlib.Repository) (string, string) {
	if cfg, err := r.Config(); err == nil {
		name := cfg.Raw.Section("user").Option("name")
		if name != "" {
			return name, cfg.Raw.Section("user").Option("email")
		}
	}
	return "GitKleen", "gitkleen@localhost"
}

func engineCommit(r *gitlib.Repository, args []string, stderr io.Writer) error {
	amend, noVerify := false, false
	message := ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--amend":
			amend = true
		case "--no-verify":
			noVerify = true
		case "-m":
			if i+1 < len(args) {
				i++
				message = args[i]
			}
		}
	}
	name, email := identity(r)
	sig := &object.Signature{Name: name, Email: email, When: time.Now()}
	w, err := r.Worktree()
	if err != nil {
		return fail(stderr, "%s", err)
	}
	if _, err := w.Commit(message, &gitlib.CommitOptions{
		Author:            sig,
		Committer:         sig,
		Amend:             amend,
		AllowEmptyCommits: true,
	}); err != nil {
		return fail(stderr, "%s", err)
	}
	_ = noVerify // hooks are a git binary's affair; the engine runs none
	return nil
}

func engineRestore(r *gitlib.Repository, root string, args []string, stderr io.Writer) error {
	staged, worktree, hasSource := false, false, false
	source := ""
	paths := []string{}
	side := 0
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--staged":
			staged = true
		case a == "--worktree":
			worktree = true
		case strings.HasPrefix(a, "--source="):
			source = strings.TrimPrefix(a, "--source=")
			hasSource = true
		case a == "--ours":
			side = 2
		case a == "--theirs":
			side = 3
		case a == "--":
			paths = args[i+1:]
			i = len(args)
		default:
			paths = append(paths, a)
		}
	}
	if side > 0 {
		// checkout --ours|--theirs -- path: a conflict's side whole.
		if len(paths) == 0 {
			return fail(stderr, "restore --ours needs a path")
		}
		return takeSide(r, root, paths[0], side, stderr)
	}

	idx, err := r.Storer.Index()
	if err != nil {
		return fail(stderr, "%s", err)
	}

	if hasSource { // restore --source=X --staged --worktree -- .
		sh, err := resolveRev(r, source)
		if err != nil {
			return fail(stderr, "bad revision '%s'", source)
		}
		t, err := treeOf(r, sh)
		if err != nil {
			return fail(stderr, "%s", err)
		}
		target := treeFiles(t)
		for _, e := range idx.Entries {
			if tf, ok := target[e.Name]; ok {
				e.Hash, e.Mode = tf.hash, tf.mode
			} else {
				e.Stage = 9 // marked gone, taken out below
			}
		}
		kept := idx.Entries[:0]
		for _, e := range idx.Entries {
			if e.Stage != 9 {
				kept = append(kept, e)
				continue
			}
			if worktree {
				os.Remove(filepath.Join(root, e.Name))
			}
		}
		idx.Entries = kept
		if err := r.Storer.SetIndex(idx); err != nil {
			return fail(stderr, "%s", err)
		}
		if worktree {
			if err := syncWorktree(r, root, target); err != nil {
				return fail(stderr, "%s", err)
			}
		}
		return nil
	}

	if staged {
		// The index goes back to HEAD's, or out with no commit yet.
		var headTree map[string]treeFile
		if h, ok := headHash(r); ok {
			if t, err := treeOf(r, h); err == nil {
				headTree = treeFiles(t)
			}
		}
		for _, p := range paths {
			p = strings.TrimPrefix(p, "./")
			if headTree != nil {
				if tf, ok := headTree[p]; ok {
					setIndexEntry(idx, p, tf)
					continue
				}
			}
			removeIndex(idx, p, isTrackedDir(idx, p))
		}
		if err := r.Storer.SetIndex(idx); err != nil {
			return fail(stderr, "%s", err)
		}
	}

	if worktree {
		for _, p := range paths {
			p = strings.TrimPrefix(p, "./")
			full := filepath.Join(root, p)
			var e *index.Entry
			for _, en := range idx.Entries {
				if en.Name == p && en.Stage == 0 {
					e = en
					break
				}
			}
			if e == nil {
				os.Remove(full)
				continue
			}
			if err := writeBlobTo(r, e.Hash, full); err != nil {
				return fail(stderr, "%s", err)
			}
		}
	}
	return nil
}

func setIndexEntry(idx *index.Index, name string, tf treeFile) {
	for _, e := range idx.Entries {
		if e.Name == name && e.Stage == 0 {
			e.Hash, e.Mode = tf.hash, tf.mode
			return
		}
	}
	idx.Entries = append(idx.Entries, &index.Entry{Name: name, Hash: tf.hash, Mode: tf.mode, Stage: 0})
}

func writeBlobTo(r *gitlib.Repository, h plumbing.Hash, path string) error {
	data, err := readBlob(r, h)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

func readBlob(r *gitlib.Repository, h plumbing.Hash) ([]byte, error) {
	b, err := object.GetBlob(r.Storer, h)
	if err != nil {
		return nil, err
	}
	rd, err := b.Reader()
	if err != nil {
		return nil, err
	}
	defer rd.Close()
	return io.ReadAll(rd)
}

// syncWorktree makes the disk hold what target holds: files it lacks go,
// files it has come, with their blobs.
func syncWorktree(r *gitlib.Repository, root string, target map[string]treeFile) error {
	for name, tf := range target {
		full := filepath.Join(root, name)
		if h, _, _, err := fileHash(full); err == nil && h == tf.hash {
			continue
		}
		if err := writeBlobTo(r, tf.hash, full); err != nil {
			return err
		}
	}
	return nil
}

func engineReset(r *gitlib.Repository, root string, args []string, stderr io.Writer) error {
	mode, rev := "mixed", "HEAD"
	for _, a := range args {
		if a == "--soft" || a == "--mixed" || a == "--hard" {
			mode = strings.TrimPrefix(a, "--")
			continue
		}
		rev = a
	}
	h, err := resolveRev(r, rev)
	if err != nil {
		return fail(stderr, "bad revision '%s'", rev)
	}
	t, err := treeOf(r, h)
	if err != nil {
		return fail(stderr, "%s", err)
	}
	target := treeFiles(t)

	// HEAD goes to the revision, on its branch or detached.
	if b := headBranch(r); b != "" {
		if err := r.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(b), h)); err != nil {
			return fail(stderr, "%s", err)
		}
	} else {
		if err := r.Storer.SetReference(plumbing.NewHashReference(plumbing.HEAD, h)); err != nil {
			return fail(stderr, "%s", err)
		}
	}
	if mode == "soft" {
		return nil
	}

	idx, err := r.Storer.Index()
	if err != nil {
		return fail(stderr, "%s", err)
	}
	if mode == "hard" {
		if err := syncWorktree(r, root, target); err != nil {
			return fail(stderr, "%s", err)
		}
	}
	entries := make([]*index.Entry, 0, len(target))
	for name, tf := range target {
		entries = append(entries, &index.Entry{Name: name, Hash: tf.hash, Mode: tf.mode, Stage: 0})
	}
	idx.Entries = entries
	return r.Storer.SetIndex(idx)
}

func engineSwitch(r *gitlib.Repository, root, cmd string, args []string, stderr io.Writer) error {
	track, detach := false, false
	create, recreate := false, false // -c/-C (checkout's -b/-B): make the branch first
	start := ""                      // where a new branch starts, HEAD by default
	target := ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--track", "-t":
			track = true
		case "--detach", "-d":
			detach = true
		case "-c", "-b":
			create = true
		case "-C", "-B":
			create, recreate = true, true
		case "-f", "--force":
			return fail(stderr, "a forced checkout is not supported by the built-in git engine yet")
		case "--":
			if i+1 < len(args) {
				target = args[i+1]
			}
			i = len(args)
		default:
			if target == "" {
				target = args[i]
			} else if create && start == "" {
				start = args[i]
			}
		}
	}

	// checkout --ours|--theirs -- path: a conflict's side whole.
	side := 0
	if cmd == "checkout" {
		for _, a := range args {
			if a == "--ours" {
				side = 2
			}
			if a == "--theirs" {
				side = 3
			}
		}
		if side > 0 {
			var path string
			for i := 0; i < len(args); i++ {
				if args[i] == "--" && i+1 < len(args) {
					path = args[i+1]
				}
			}
			if path == "" {
				return fail(stderr, "checkout --ours needs a path")
			}
			return takeSide(r, root, path, side, stderr)
		}
	}

	if target == "" {
		return fail(stderr, "%s needs a branch or a commit", cmd)
	}

	idx, err := r.Storer.Index()
	if err != nil {
		return fail(stderr, "%s", err)
	}

	var newHead *plumbing.Reference
	var targetTree *object.Tree
	if detach {
		h, err := resolveRev(r, target)
		if err != nil {
			return fail(stderr, "bad revision '%s'", target)
		}
		newHead = plumbing.NewHashReference(plumbing.HEAD, h)
		if targetTree, err = treeOf(r, h); err != nil {
			return fail(stderr, "%s", err)
		}
	} else {
		branchName := target
		if track && strings.Contains(target, "/") {
			// A remote branch gets a local one tracking it.
			remote, name, _ := strings.Cut(target, "/")
			rh, err := resolveRev(r, target)
			if err != nil {
				return fail(stderr, "bad revision '%s'", target)
			}
			cfg, err := r.Config()
			if err != nil {
				return fail(stderr, "%s", err)
			}
			cfg.Branches[name] = &config.Branch{Name: name, Remote: remote, Merge: plumbing.NewBranchReferenceName(name)}
			if err := r.Storer.SetConfig(cfg); err != nil {
				return fail(stderr, "%s", err)
			}
			if err := r.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(name), rh)); err != nil {
				return fail(stderr, "%s", err)
			}
			branchName = name
		}
		if create {
			// switch -c name [start]: make the branch at start (HEAD by
			// default) before switching to it, as CreateBranch asks.
			h, ok := headHash(r)
			if start != "" {
				var err error
				if h, err = resolveRev(r, start); err != nil {
					return fail(stderr, "invalid reference: %s", start)
				}
				ok = true
			}
			if !ok {
				return fail(stderr, "fatal: invalid reference: HEAD")
			}
			ref := plumbing.NewHashReference(plumbing.NewBranchReferenceName(branchName), h)
			if _, err := r.Storer.Reference(ref.Name()); err == nil && !recreate {
				return fail(stderr, "fatal: a branch named '%s' already exists", branchName)
			}
			if err := r.Storer.SetReference(ref); err != nil {
				return fail(stderr, "%s", err)
			}
		}
		bref, err := storer.ResolveReference(r.Storer, plumbing.NewBranchReferenceName(branchName))
		if err != nil {
			return fail(stderr, "invalid reference: %s", branchName)
		}
		newHead = plumbing.NewSymbolicReference(plumbing.HEAD, plumbing.NewBranchReferenceName(branchName))
		if targetTree, err = treeOf(r, bref.Hash()); err != nil {
			return fail(stderr, "%s", err)
		}
	}

	tfiles := treeFiles(targetTree)
	oldIdx := map[string]*index.Entry{}
	for _, e := range idx.Entries {
		if e.Stage == 0 {
			oldIdx[e.Name] = e
		}
	}
	// Refuse to overwrite changes, as git does.
	for name, tf := range tfiles {
		e, was := oldIdx[name]
		if !was {
			if _, _, _, err := fileHash(filepath.Join(root, name)); err == nil {
				return fail(stderr, "error: The following untracked working tree files would be overwritten by checkout:\n\t%s", name)
			}
			continue
		}
		if h, _, _, err := fileHash(filepath.Join(root, name)); err == nil && h != e.Hash && tf.hash != e.Hash {
			return fail(stderr, "error: Your local changes to the following files would be overwritten by checkout:\n\t%s", name)
		}
	}
	for name, e := range oldIdx {
		if _, ok := tfiles[name]; !ok {
			if h, _, _, err := fileHash(filepath.Join(root, name)); err == nil && h != e.Hash {
				return fail(stderr, "error: Your local changes to the following files would be overwritten by checkout:\n\t%s", name)
			}
		}
	}

	if create && start == "" {
		// A new branch at HEAD changes no file: only HEAD moves, and
		// the working tree's and the index's changes stay, as git does.
		return r.Storer.SetReference(newHead)
	}

	// The files the two trees differ in are written; the rest stay as
	// they are, so a working tree change of an unchanged file survives
	// the switch, as git's checkout carries it.
	oldTree := map[string]treeFile{}
	if h, ok := headHash(r); ok {
		if t, err := treeOf(r, h); err == nil {
			oldTree = treeFiles(t)
		}
	}
	changed := map[string]treeFile{}
	for name, tf := range tfiles {
		if o, ok := oldTree[name]; !ok || o != tf {
			changed[name] = tf
		}
	}
	if err := syncWorktree(r, root, changed); err != nil {
		return fail(stderr, "%s", err)
	}
	for name := range oldTree {
		if _, ok := tfiles[name]; !ok {
			_ = os.Remove(filepath.Join(root, name))
		}
	}
	entries := make([]*index.Entry, 0, len(tfiles))
	for name, tf := range tfiles {
		if e, was := oldIdx[name]; was {
			if o, ok := oldTree[name]; ok && o.hash == tf.hash {
				// The switch didn't change this file: its index entry
				// stays, so a local change stays unstaged, as git does.
				entries = append(entries, &index.Entry{Name: name, Hash: e.Hash, Mode: e.Mode, Stage: 0})
				continue
			}
		}
		entries = append(entries, &index.Entry{Name: name, Hash: tf.hash, Mode: tf.mode, Stage: 0})
	}
	idx.Entries = entries
	if err := r.Storer.SetIndex(idx); err != nil {
		return fail(stderr, "%s", err)
	}
	return r.Storer.SetReference(newHead)
}

// takeSide resolves a conflict with one of its stages whole.
func takeSide(r *gitlib.Repository, root, path string, stage int, stderr io.Writer) error {
	idx, err := r.Storer.Index()
	if err != nil {
		return fail(stderr, "%s", err)
	}
	for _, e := range idx.Entries {
		if e.Name == path && int(e.Stage) == stage {
			if err := writeBlobTo(r, e.Hash, filepath.Join(root, path)); err != nil {
				return fail(stderr, "%s", err)
			}
			kept := idx.Entries[:0]
			for _, en := range idx.Entries {
				if en.Name != path {
					kept = append(kept, en)
				}
			}
			idx.Entries = append(kept, &index.Entry{
				Name: path, Hash: e.Hash, Mode: e.Mode, Stage: 0,
			})
			return r.Storer.SetIndex(idx)
		}
	}
	return fail(stderr, "path '%s' has no stage %d", path, stage)
}

func engineBranch(r *gitlib.Repository, args []string, stderr io.Writer) error {
	flag, name := "", ""
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			flag = a
			continue
		}
		if name == "" {
			name = a
			continue
		}
		return renameBranch(r, name, a, stderr) // branch -m from to
	}
	switch flag {
	case "-d", "-D":
		if _, err := r.Storer.Reference(plumbing.NewBranchReferenceName(name)); err != nil {
			return fail(stderr, "branch '%s' not found", name)
		}
		return r.Storer.RemoveReference(plumbing.NewBranchReferenceName(name))
	case "":
		return fail(stderr, "branch %s is not supported by the built-in git engine yet", name)
	}
	return fail(stderr, "branch %s %s is not supported by the built-in git engine yet", flag, name)
}

func renameBranch(r *gitlib.Repository, from, to string, stderr io.Writer) error {
	ref, err := r.Storer.Reference(plumbing.NewBranchReferenceName(from))
	if err != nil {
		return fail(stderr, "branch '%s' not found", from)
	}
	if err := r.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(to), ref.Hash())); err != nil {
		return fail(stderr, "%s", err)
	}
	if err := r.Storer.RemoveReference(plumbing.NewBranchReferenceName(from)); err != nil {
		return fail(stderr, "%s", err)
	}
	if headBranch(r) == from {
		if err := r.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, plumbing.NewBranchReferenceName(to))); err != nil {
			return fail(stderr, "%s", err)
		}
	}
	if cfg, err := r.Config(); err == nil {
		if b := cfg.Branches[from]; b != nil {
			b.Name = to
			cfg.Branches[to] = b
			delete(cfg.Branches, from)
			_ = r.Storer.SetConfig(cfg)
		}
	}
	return nil
}

func engineTag(r *gitlib.Repository, args []string, stderr io.Writer) error {
	if len(args) >= 2 && args[0] == "-d" {
		name := args[1]
		if _, err := r.Storer.Reference(plumbing.NewTagReferenceName(name)); err != nil {
			return fail(stderr, "tag '%s' not found", name)
		}
		return r.Storer.RemoveReference(plumbing.NewTagReferenceName(name))
	}
	return fail(stderr, "tag %v is not supported by the built-in git engine yet", args)
}
