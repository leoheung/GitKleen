package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"gitkleen/internal/git"
	loc "gitkleen/locales"
)

// A workspace is a folder of repositories open in one window, as VS Code's
// source control has them: each repository's changes, its message and
// its sync in the sidebar, one under the other, and the history and the
// diffs of the one worked in last beside them.
type workspace struct {
	host, dir string // the folder, on host, "" for this computer
	apps      []*app // a repository each
	active    int
	opened    map[string]bool // the repositories unfolded, by folder; folded until opened
	filter    string          // the list's filter, by the repositories' names
	win       *mygo.Window
	busy      string           // a workspace-wide operation in progress, as Pull All
	msg       string           // the sidebar's status message, as a Pull All summary
	msgErr    bool             // whether msg is an error, shown in red
	failures  []pullAllFailure // the repositories a Pull All failed to pull, for the summary
}

// workspaces are the workspaces' windows, by folder.
var workspaces = map[string]*workspace{}

// folder is a folder in a folder: its whole path, and whether it is a
// repository's working tree.
type folder struct {
	path string
	repo bool
}

// lister lists a folder's folders, giving its whole path too.
type lister func(ctx context.Context, dir string) (string, []folder, error)

// Folders that hold no repositories of their own, or too much to look in.
var skipFolders = map[string]bool{"node_modules": true, "vendor": true, "Pods": true, "target": true}

// findRepos are the repositories in root and the folders under it, down
// to depth folders, not looking inside a repository; at most max, and
// looking in at most 400 folders, as a home folder has thousands. Root
// comes back whole.
func findRepos(ctx context.Context, list lister, root string, depth, max int) (string, []string, error) {
	whole, top, err := list(ctx, root)
	if err != nil {
		return "", nil, err
	}
	budget := 400
	var repos []string
	level := top
	for d := 1; d <= depth && len(level) > 0 && len(repos) < max; d++ {
		var next []folder
		for _, f := range level {
			if len(repos) == max {
				break
			}
			if f.repo {
				repos = append(repos, f.path)
				continue
			}
			if d == depth || skipFolders[path.Base(strings.ReplaceAll(f.path, `\`, "/"))] {
				continue
			}
			if budget--; budget < 0 {
				break
			}
			if _, sub, err := list(ctx, f.path); err == nil {
				next = append(next, sub...)
			}
		}
		level = next
	}
	return whole, repos, nil
}

// ignoredRepos are the repositories in the folders repo ignores, down to
// depth folders from its top: working trees cloned there apart, not its
// own files or its submodules, which it tracks. Git names the folders it
// ignores, so only those are looked in, a folder or so for most
// repositories, which matters over SSH, a round trip each.
func ignoredRepos(ctx context.Context, list lister, repo *git.Repo, depth, max int) []string {
	out, err := repo.Git(ctx, "ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory", "--no-empty-directory")
	if err != nil {
		return nil
	}
	// Folders listed once, as the ignored ones share their parents.
	listed := map[string][]folder{}
	siblingsOf := func(dir string) ([]folder, error) {
		if fs, ok := listed[dir]; ok {
			return fs, nil
		}
		_, fs, err := list(ctx, dir)
		if err == nil {
			listed[dir] = fs
		}
		return fs, err
	}
	var found []string
	for _, rel := range strings.Split(out, "\x00") {
		rel, isDir := strings.CutSuffix(rel, "/")
		levels := strings.Count(rel, "/") + 1
		name := path.Base(rel)
		if !isDir || rel == "" || levels > depth || strings.HasPrefix(name, ".") || skipFolders[name] {
			continue
		}
		// The folder itself a repository, as its parent's listing tells,
		// or repositories under it.
		p := repo.Path(rel)
		siblings, err := siblingsOf(repo.Path(path.Dir(rel)))
		if err != nil {
			continue
		}
		if i := slices.IndexFunc(siblings, func(f folder) bool { return f.path == p }); i >= 0 && siblings[i].repo {
			found = append(found, p)
		} else if levels < depth {
			if _, under, err := findRepos(ctx, list, p, depth-levels, max-len(found)); err == nil {
				found = append(found, under...)
			}
		}
		if len(found) >= max {
			return found[:max]
		}
	}
	return found
}

// listLocal lists a folder of this computer, leaving out hidden folders
// and links, which could lead back up.
func listLocal(_ context.Context, dir string) (string, []folder, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", nil, err
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return "", nil, err
	}
	var fs []folder
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		p := filepath.Join(abs, e.Name())
		fs = append(fs, folder{p, exists(filepath.Join(p, ".git"))})
	}
	return abs, fs, nil
}

// listOn lists a folder of host, through its helper.
func listOn(host string) lister {
	return func(ctx context.Context, dir string) (string, []folder, error) {
		l, err := listFolder(ctx, host, dir)
		if err != nil {
			return "", nil, err
		}
		fs := make([]folder, len(l.Entries))
		for i, e := range l.Entries {
			fs[i] = folder{path.Join(l.Dir, e.Name), e.Repo}
		}
		return l.Dir, fs, nil
	}
}

// openFolders opens the repository dir is in, through run, or else the
// repositories in the folders under it: a workspace's. The folder comes
// back whole.
func openFolders(ctx context.Context, run git.Runner, list lister, dir string) (string, []*git.Repo, error) {
	repo, err := git.OpenOn(run, dir)
	if err == nil {
		// A workspace folder can itself be a repository, with separately
		// cloned repositories in folders it ignores. Keep it as one section
		// beside those, but not with the repositories it tracks (submodules).
		found := ignoredRepos(ctx, list, repo, 3, 64)
		if len(found) == 0 {
			return repo.Dir, []*git.Repo{repo}, nil
		}
		repos := []*git.Repo{repo}
		for _, p := range found {
			r, err := git.OpenOn(run, p)
			if err != nil {
				continue
			}
			repos = append(repos, r)
		}
		return repo.Dir, repos, nil
	}
	var unsafe *git.UnsafeError
	if errors.As(err, &unsafe) {
		return "", nil, err
	}
	whole, found, ferr := findRepos(ctx, list, dir, 3, 64)
	if ferr != nil {
		log.Printf("gitkleen: open %q: listing under it failed: %v", dir, ferr)
		if errors.Is(ferr, os.ErrPermission) {
			// The sandbox keeps the app out of the folder itself. That is
			// not a state a message can fix, but choosing the folder in
			// the file picker once can: say so, not "isn't a git
			// repository", which the folder of repositories in it refutes.
			return "", nil, &noAccessError{dir: dir}
		}
		return "", nil, ferr
	}
	if len(found) == 0 {
		log.Printf("gitkleen: open %q: no repositories under it, folders seen:", dir)
		if _, fs, lerr := list(ctx, dir); lerr != nil {
			log.Printf("gitkleen:   list failed again: %v", lerr)
		} else {
			for _, f := range fs {
				log.Printf("gitkleen:   %q repo=%t", f.path, f.repo)
			}
		}
		return "", nil, err // not a repository, nor a folder of them
	}
	var repos []*git.Repo
	var first error
	for _, p := range found {
		r, err := git.OpenOn(run, p)
		if err != nil {
			log.Printf("gitkleen: open %q: repository %q did not open: %v", dir, p, err)
			first = firstErr(first, err)
			continue
		}
		repos = append(repos, r)
	}
	if len(repos) == 0 {
		return "", nil, first
	}
	return whole, repos, nil
}

func firstErr(a, b error) error {
	if a != nil {
		return a
	}
	return b
}

// noAccessError says the sandbox keeps the app out of the folder itself,
// as HarmonyOS's does for folders the user hasn't chosen in the file
// picker, which grants one. Without this a folder of repositories reads
// as "isn't a git repository", and the way in — choosing it once — is
// nowhere in the message.
type noAccessError struct{ dir string }

func (e *noAccessError) Error() string { return loc.FolderNoAccess(e.dir) }

// openLocal opens the repository dir is in on this computer, or the
// workspace of those under it.
func openLocal(dir string) error {
	whole, repos, err := openFolders(context.Background(), git.Local, listLocal, dir)
	if err != nil {
		return err
	}
	show("", whole, repos)
	return nil
}

// show opens repos' window: the one's, or the workspace's of dir.
func show(host, dir string, repos []*git.Repo) {
	if len(repos) == 1 {
		open(repos[0])
		return
	}
	openWorkspace(host, dir, repos)
}

// openWorkspace shows a workspace's window, the one open already if
// there is one.
func openWorkspace(host, dir string, repos []*git.Repo) {
	key := git.Location(host, dir)
	if ws := workspaces[key]; ws != nil {
		ws.win.Show()
		ws.win.Focus()
		return
	}
	name := path.Base(strings.ReplaceAll(dir, `\`, "/"))
	title := name + " — GitKleen"
	if host == "" {
		_ = mygo.App.AddRecentDocument(dir)
	} else {
		addRemoteRecent(key)
		title = name + " — " + host
	}
	ws := &workspace{host: host, dir: dir, opened: map[string]bool{}}
	for _, r := range repos {
		a := newApp(r)
		a.ws = ws
		ws.apps = append(ws.apps, a)
	}
	ws.win = mygo.NewWindow(customTitleBar(mygo.WindowOptions{
		Title:     title,
		Width:     1200,
		Height:    800,
		MinWidth:  720,
		MinHeight: 480,
		StateKey:  "main",
		Content:   ui.View(ws.view),
	}))
	dropMenuBar(ws.win)
	workspaces[key] = ws
	ws.win.OnClosed(func() { delete(workspaces, key) })
	// A window closed with a file edited and not saved asks first, in the
	// repository it is in.
	ws.win.OnClose(func(e *mygo.CloseEvent) {
		for i, a := range ws.apps {
			if a.unsaved() {
				ws.activate(i)
				if a.leaving(ws.win.Close) {
					e.PreventDefault()
				}
				return
			}
		}
	})
	for _, a := range ws.apps {
		a.win = ws.win
		a.start()
	}
	closeWelcome()
}

// name is the workspace's folder's name.
func (ws *workspace) name() string { return path.Base(strings.ReplaceAll(ws.dir, `\`, "/")) }

// activate makes the i-th repository the one the history and the diffs
// show, keeping the window laid out as it was.
func (ws *workspace) activate(i int) {
	if i == ws.active {
		return
	}
	from, to := ws.apps[ws.active], ws.apps[i]
	to.sidebarW, to.branchesW, to.filesW, to.changesPct, to.drawerW = from.sidebarW, from.branchesW, from.filesW, from.changesPct, from.drawerW
	ws.active = i
}

func (ws *workspace) view(c *ui.Context) { ws.apps[ws.active].view(c) }

// sidebar is the repositories, one under the other under the filter
// narrowing them to the names matching, and the way to add one. One
// open shows its changes in the list's place.
func (ws *workspace) sidebar(c *ui.Context) {
	filterBar(c, &ws.filter, loc.FilterRepos(), loc.AddRepo(), ws.addRepo, ws.pullAllButton)
	ws.pullAllMsg(c)
	// An open repository takes the list's place, its changes panel
	// filling the room below its name; the list is back as it is folded.
	if o := slices.IndexFunc(ws.apps, func(a *app) bool { return ws.opened[a.repo.Dir] }); o >= 0 {
		ws.section(c, o, ws.apps[o], true)
	} else {
		ui.Scroll(c).Fill().Children(func() {
			var shown []int
			for i, a := range ws.apps {
				if ws.filter == "" || strings.Contains(strings.ToLower(a.repo.Name()), strings.ToLower(ws.filter)) {
					shown = append(shown, i)
				}
			}
			for n, i := range shown {
				ws.section(c, i, ws.apps[i], n == len(shown)-1) // the last one ends the list, without a line
			}
		})
	}
	c.OnShortcut(ui.Cmd, ui.KeyEnter, ws.apps[ws.active].commit)
}

// pullAllFailure is a repository a Pull All failed to pull, with its error.
type pullAllFailure struct {
	name string
	err  string
}

// pullAllResult is what a Pull All run reports back to the interface.
type pullAllResult struct {
	ok       int
	skipped  int
	failures []pullAllFailure
}

// pullAll pulls the current branch of every repository in the workspace that
// tracks an upstream, all at once. Repositories already running an operation
// or without an upstream are left aside; a failure of one does not stop the
// others. The run is concurrent and never blocks the interface.
func (ws *workspace) pullAll() {
	if ws.busy != "" || len(ws.apps) == 0 {
		return
	}
	// Snapshot on the main thread: a.status must not be read from the workers.
	type job struct {
		a    *app
		name string
	}
	var jobs []job
	skipped := 0
	for _, a := range ws.apps {
		if a.busy != "" {
			continue // already running a remote operation; don't clobber its state
		}
		if a.status.Upstream == "" {
			skipped++
			continue
		}
		jobs = append(jobs, job{a: a, name: a.repo.Name()})
	}
	res := pullAllResult{skipped: skipped}
	if len(jobs) == 0 {
		ws.failures = nil
		ws.setPullAllMsg(loc.PullAllSummary("0", strconv.Itoa(skipped), "0"), false)
		return
	}
	ws.busy = loc.OpPull()
	ws.msg = ""
	ws.msgErr = false
	ws.failures = nil
	// Light every spinner up front, so the whole list looks busy at once.
	for _, j := range jobs {
		j.a.busy = loc.OpPull()
	}
	host := ws.apps[0]
	work(host, func(ctx context.Context) (pullAllResult, error) {
		jobCh := make(chan job, len(jobs))
		for _, j := range jobs {
			jobCh <- j
		}
		close(jobCh)
		var (
			mu       sync.Mutex
			ok       int
			failures []pullAllFailure
		)
		const workers = 4
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := range jobCh {
					select {
					case <-ctx.Done():
						return
					default:
					}
					err := trySSHKeys(ctx, j.a.repo.Dir, func(ctx context.Context) error {
						return j.a.repo.Pull(ctx, git.PullConfigured)
					})
					host.update(func() {
						j.a.busy = ""
						if err != nil {
							j.a.errMsg = loc.OpFailed(loc.OpPull(), err.Error())
						}
						j.a.refresh()
					})
					mu.Lock()
					if err != nil {
						failures = append(failures, pullAllFailure{name: j.name, err: err.Error()})
					} else {
						ok++
					}
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		res.ok = ok
		res.failures = failures
		return res, ctx.Err()
	}, func(r pullAllResult, runErr error) {
		ws.busy = ""
		// On a time limit, jobs still queued (never started) keep their spinner
		// lit and are absent from the tally. Clear them and count them as
		// failures so the list and summary stay accurate.
		if runErr != nil {
			timeout := loc.PullAllTimeout()
			for _, j := range jobs {
				if j.a.busy == loc.OpPull() {
					j.a.busy = ""
					j.a.errMsg = loc.OpFailed(loc.OpPull(), timeout)
					j.a.refresh()
					r.failures = append(r.failures, pullAllFailure{name: j.name, err: timeout})
				}
			}
		}
		failed := len(r.failures)
		ws.failures = r.failures
		ws.setPullAllMsg(loc.PullAllSummary(strconv.Itoa(r.ok), strconv.Itoa(r.skipped), strconv.Itoa(failed)), failed > 0)
	})
}

// setPullAllMsg shows a Pull All summary in the sidebar, red when it failed.
func (ws *workspace) setPullAllMsg(msg string, isErr bool) {
	ws.msg = msg
	ws.msgErr = isErr
}

// pullAllMsg renders the sidebar's Pull All summary, if any.
func (ws *workspace) pullAllMsg(c *ui.Context) {
	if ws.msg == "" {
		return
	}
	t := c.Theme()
	ui.Row(c).Padding(6, 8, 0, 4).Gap(8).AlignItems(ui.Center).Children(func() {
		col := t.TextMuted
		if ws.msgErr {
			col = t.Danger
		}
		ui.Text(c, ws.msg).TextColor(col).Grow(1)
		if iconButton(c, "x", loc.Close()) {
			ws.msg = ""
			ws.msgErr = false
			ws.failures = nil
		}
	})
	for _, f := range ws.failures {
		ui.Row(c).Padding(2, 8, 0, 0).Children(func() {
			ui.Text(c, f.name+" — "+f.err).TextColor(t.Danger).Grow(1)
		})
	}
}

// pullAllButton is the sidebar's Pull All button: a borderless icon like
// iconButton, but disabled, with a spinner, while a run is in progress.
func (ws *workspace) pullAllButton(c *ui.Context) {
	t := c.Theme()
	disabled := ws.busy != ""
	b := ui.ButtonBase(c.Key("pull-all")).Size(22, 22).Radius(5).Center().
		Tooltip(loc.PullAll()).Label(loc.PullAll()).Cursor(ui.CursorPointer)
	b.Disabled(disabled)
	if !disabled && b.Hovered() {
		b.Background(t.Text.Alpha(0.12))
	}
	b.Children(func() {
		if disabled {
			ui.Spinner(c).Size(14, 14)
		} else {
			ui.Icon(c, icons["cloud-download"]).Size(14, 14)
		}
	})
	if b.Clicked() {
		ws.pullAll()
	}
}

// addRepo opens a window of the page a repository is opened by, which
// adds what it opens to the top of the list.
func (ws *workspace) addRepo() {
	w := &welcome{recent: recentRepos()}
	w.opener = func(_, _ string, repos []*git.Repo) {
		ws.addRepos(repos)
		w.win.Close() // added, its work done
	}
	w.win = mygo.NewWindow(customTitleBar(mygo.WindowOptions{
		Title:     loc.AddRepo(),
		Width:     520,
		Height:    640,
		MinWidth:  420,
		MinHeight: 520,
		// A small helper window: never fullscreen, even when the app's
		// other windows are, or macOS opens it fullscreen with them.
		DisableFullScreen: true,
		Content:           ui.View(w.view),
	}))
	dropMenuBar(w.win)
	credAsker = w // a password git asks for connects or clones in the window
	w.win.OnClosed(func() {
		if credAsker == w {
			credAsker = welcomeWin // back to the welcome window, if it's open
		}
	})
}

// addRepos puts repositories on top of the list, the ones there already
// only worked in; call it on the main thread.
func (ws *workspace) addRepos(repos []*git.Repo) {
	added := false
	for _, r := range repos {
		if slices.ContainsFunc(ws.apps, func(a *app) bool { return a.repo.Location() == r.Location() }) {
			continue // in the list already
		}
		a := newApp(r)
		a.ws = ws
		a.win = ws.win
		ws.apps = append([]*app{a}, ws.apps...) // on top
		if r.Host() == "" {
			_ = mygo.App.AddRecentDocument(r.Dir)
		}
		if ws.win != nil {
			a.start() // without a window, as the tests have it, nothing to run
		}
		added = true
	}
	if added {
		ws.active = 0                                          // work in the one on top, laid out as a new window is
		ws.opened = map[string]bool{ws.apps[0].repo.Dir: true} // its changes at hand, alone
	} else if len(repos) > 0 {
		if j := slices.IndexFunc(ws.apps, func(a *app) bool { return a.repo.Location() == repos[0].Location() }); j >= 0 {
			ws.activate(j)
		}
	}
}

// section is a repository of the workspace: its name and its actions,
// then, when it is the one open, the changes panel of a window of its
// own in the list's place. Opening it takes the list's place; folding
// it brings the list back. Working in it makes it the one the history
// and the diffs show.
func (ws *workspace) section(c *ui.Context, i int, a *app, last bool) {
	t := c.Theme()
	st := a.status
	dir := a.repo.Dir
	open := ws.opened[dir]
	sec := ui.Column(c.Key(dir))
	if open {
		sec.Fill() // the changes panel is all of the room the list had
	} else if !last {
		sec.BorderWidth(0, 0, 1, 0).BorderColor(t.Border) // a line under the repository, between the others
	}
	sec.Children(func() {
		// The collapsible's hidden trigger keeps the panel's opening
		// animation across frames; the chevron opens and folds it.
		p := ui.CollapsibleBase(c, &open)
		p.Trigger.Height(0)
		head := ui.Row(c).Height(30).Padding(0, 6, 0, 4).Gap(5).AlignItems(ui.Center)
		if i == ws.active {
			head.Background(t.Selection.Alpha(0.5))
		}
		head.Children(func() {
			chevron := "chevron-right"
			if open {
				chevron = "chevron-down"
			}
			if iconButton(c, chevron, a.repo.Name()) {
				if open {
					delete(ws.opened, dir)
				} else {
					ws.opened = map[string]bool{dir: true} // one repository at a time
				}
			}
			ui.Icon(c, icons["repo"]).Size(13, 13)
			ui.Text(c, a.repo.Name()).Bold().SingleLine().Grow(1).Basis(0).Tooltip(a.repo.Location())
			if n := counts(st); n != "" {
				ui.Text(c, n).FontSize(11).TextColor(t.TextMuted).Shrink(0)
			}
			if n := len(a.staged) + len(a.unstaged); n > 0 && !open {
				ui.Badge(c, fmt.Sprint(n))
			}
			if a.busy != "" {
				ui.Spinner(c).Size(12, 12)
			}
		})
		if open {
			// A window's own changes panel: the changes and the
			// message under them, growing into view as the
			// repository opens.
			panel := ui.Column(c).ClipY().Grow(1).Basis(0)
			if prog := p.Progress(); prog < 1 {
				panel.MaxHeightPercent(100 * prog) // only the room it has grown into shows
			}
			panel.Children(func() { a.changesPanel(c) })
		}
	})
	if sec.Pressed() || sec.FocusWithin() {
		ws.activate(i)
	}
}

// counts are the commits the branch is behind its upstream and ahead of
// it, those there are: 3↓ 1↑, 126↓.
func counts(st git.Status) string {
	var parts []string
	if st.Behind > 0 {
		parts = append(parts, fmt.Sprintf("%d↓", st.Behind))
	}
	if st.Ahead > 0 {
		parts = append(parts, fmt.Sprintf("%d↑", st.Ahead))
	}
	return strings.Join(parts, " ")
}

// appAt is the window's repository at a location, of a window of its own
// or of a workspace's.
func appAt(location string) *app {
	if a := apps[location]; a != nil {
		return a
	}
	for _, ws := range workspaces {
		for _, a := range ws.apps {
			if a.repo.Location() == location {
				return a
			}
		}
	}
	return nil
}

// allApps are the repositories of every window.
func allApps() []*app {
	var all []*app
	for _, a := range apps {
		all = append(all, a)
	}
	for _, ws := range workspaces {
		all = append(all, ws.apps...)
	}
	return all
}
