package git

// The engine's network commands: fetch, push, pull and ls-remote, through
// go-git's transports, for computers where no git binary runs. The auth
// asks the app's own prompt (Ask), as askpass does for the binary: https
// a username and token, ssh the keys of ~/.ssh, their passphrase asked
// when one is encrypted.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	gitlib "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/index"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"golang.org/x/crypto/ssh"
)

// Ask puts a prompt of a remote operation to the user and waits for the
// answer, false when the user cancels. The app sets it to its window's
// credential prompt; without it an operation that needs an answer fails.
var Ask func(dir, prompt string) (string, bool)

func askOrCancel(dir, prompt string) (string, error) {
	if Ask == nil {
		return "", errors.New("no way to ask for credentials here")
	}
	v, ok := Ask(dir, prompt)
	if !ok {
		return "", errors.New("credentials prompt canceled")
	}
	return v, nil
}

// netAuth is the auth of a remote's URL, nil for one that needs none.
// askDir is the working tree the prompt shows in.
func netAuth(ctx context.Context, url, askDir string) (transport.AuthMethod, error) {
	ep, err := transport.NewEndpoint(url)
	if err != nil {
		return nil, err
	}
	switch ep.Protocol {
	case "http", "https":
		if ep.User != "" {
			pass := ep.Password
			if pass == "" {
				if pass, err = askOrCancel(askDir, "Password for "+ep.User+" at "+ep.Host); err != nil {
					return nil, err
				}
			}
			return &githttp.BasicAuth{Username: ep.User, Password: pass}, nil
		}
		// No credentials embedded: try without, and let the caller ask
		// again with them when the server says authentication required.
		return nil, nil
	case "ssh":
		return sshAuth(ep, askDir)
	default:
		return nil, nil // a local path or git:// needs none
	}
}

// httpAuthAsks answers a server that required authentication: it asks a
// username and a token, as git's credential prompt does.
func httpAuthAsks(askDir, host string) (transport.AuthMethod, error) {
	user, err := askOrCancel(askDir, "Username for "+host)
	if err != nil {
		return nil, err
	}
	pass, err := askOrCancel(askDir, "Password or token for "+user+" at "+host)
	if err != nil {
		return nil, err
	}
	return &githttp.BasicAuth{Username: user, Password: pass}, nil
}

// sshAuth tries the keys of ~/.ssh, the usual names first, asking the
// passphrase of an encrypted one. An agent answers when one runs.
func sshAuth(ep *transport.Endpoint, askDir string) (transport.AuthMethod, error) {
	user := ep.User
	if user == "" {
		user = "git"
	}
	if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" {
		if a, err := gitssh.NewSSHAgentAuth(user); err == nil {
			return a, nil
		}
	}
	// The repository's own tree names the user's home on HarmonyOS: the
	// process cwd is the sandbox, and listing /storage/Users may be
	// refused, so askDir (the working tree) is the surest answer there.
	home := userHomeFrom(askDir)
	log.Printf("gitkleen: ssh: home=%q keys dir=%q", home, filepath.Join(home, ".ssh"))
	dir := filepath.Join(home, ".ssh")
	names := []string{"id_ed25519", "id_ecdsa", "id_rsa", "id_dsa", "identity"}
	var tried []string
	var readErrs []string
	for _, name := range names {
		path := filepath.Join(dir, name)
		pem, err := os.ReadFile(path)
		if err != nil {
			log.Printf("gitkleen: ssh: read %s: %v", path, err)
			readErrs = append(readErrs, name+": "+err.Error())
			continue
		}
		tried = append(tried, name)
		a, err := gitssh.NewPublicKeys(user, pem, "")
		if err != nil {
			var missing *ssh.PassphraseMissingError
			if !errors.As(err, &missing) {
				continue // not a key this transport reads
			}
			pass, aerr := askOrCancel(askDir, "Passphrase for "+path)
			if aerr != nil {
				return nil, aerr
			}
			if a, err = gitssh.NewPublicKeys(user, pem, pass); err != nil {
				continue
			}
		}
		return withKnownHosts(a, dir)
	}
	if len(tried) == 0 {
		// The reads all failed: on HarmonyOS the picker grants the
		// folders it was asked for, and ~/.ssh was never one of them.
		// Ask for it once, as the folder picker does for a repository;
		// the grant persists, so this is asked only the first time.
		if AskFolder != nil {
			if picked, ok := AskFolder(dir); ok && picked != "" {
				return sshAuthIn(ep, askDir, picked)
			}
		}
		return nil, fmt.Errorf("no ssh key readable in %s (%s); grant the folder access and retry", dir, strings.Join(readErrs, "; "))
	}
	return nil, fmt.Errorf("no usable ssh key in %s", dir)
}

// AskFolder puts a folder to the system's picker for its grant, as the
// app opens a repository: on HarmonyOS the app reads only what the
// picker granted, and ~/.ssh needs its own grant. It answers the folder
// picked, "" and false when the user cancels. The app sets it.
var AskFolder func(dir string) (string, bool)

// sshAuthIn retries the keys in the folder the picker just granted.
func sshAuthIn(ep *transport.Endpoint, askDir, dir string) (transport.AuthMethod, error) {
	user := ep.User
	if user == "" {
		user = "git"
	}
	names := []string{"id_ed25519", "id_ecdsa", "id_rsa", "id_dsa", "identity"}
	var readErrs []string
	for _, name := range names {
		path := filepath.Join(dir, name)
		pem, err := os.ReadFile(path)
		if err != nil {
			readErrs = append(readErrs, name+": "+err.Error())
			continue
		}
		a, err := gitssh.NewPublicKeys(user, pem, "")
		if err != nil {
			var missing *ssh.PassphraseMissingError
			if !errors.As(err, &missing) {
				continue
			}
			pass, aerr := askOrCancel(askDir, "Passphrase for "+path)
			if aerr != nil {
				return nil, aerr
			}
			if a, err = gitssh.NewPublicKeys(user, pem, pass); err != nil {
				continue
			}
		}
		return withKnownHosts(a, dir)
	}
	return nil, fmt.Errorf("no ssh key readable in %s (%s)", dir, strings.Join(readErrs, "; "))
}

// withKnownHosts checks the server against the known_hosts beside the
// keys as ssh does; a host not in it is refused, its key to be added by
// the user. The file is named outright: go-git looks under $HOME, which
// on HarmonyOS is the app's sandbox, not the user's home.
func withKnownHosts(a *gitssh.PublicKeys, dir string) (transport.AuthMethod, error) {
	path := filepath.Join(dir, "known_hosts")
	if db, err := gitssh.NewKnownHostsDb(path); err == nil {
		a.HostKeyCallback = db.HostKeyCallback()
	} else {
		// No known_hosts at all: refuse rather than trust blindly.
		return nil, fmt.Errorf("no %s to check the server against; connect once with ssh to add its key", path)
	}
	return a, nil
}

// netRetry runs op with auth, asking for credentials once when the
// server required authentication and none were sent.
func netRetry(ctx context.Context, url, askDir string, op func(transport.AuthMethod) error) error {
	auth, err := netAuth(ctx, url, askDir)
	if err != nil {
		return err
	}
	err = op(auth)
	if err != nil && auth == nil && isAuthRequired(err) {
		ep, eperr := transport.NewEndpoint(url)
		if eperr != nil {
			return err
		}
		auth, aerr := httpAuthAsks(askDir, ep.Host)
		if aerr != nil {
			return aerr
		}
		return op(auth)
	}
	return err
}

func isAuthRequired(err error) bool {
	if errors.Is(err, transport.ErrAuthenticationRequired) || errors.Is(err, transport.ErrAuthorizationFailed) {
		return true
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "authentication required") || strings.Contains(s, "authentication failed") ||
		strings.Contains(s, "401") || strings.Contains(s, "invalid username or password")
}

// remoteURL is a remote's first URL, "" when it has none.
func remoteURL(r *gitlib.Repository, name string) (string, error) {
	cfg, err := r.Config()
	if err != nil {
		return "", err
	}
	rem, ok := cfg.Remotes[name]
	if !ok || len(rem.URLs) == 0 {
		return "", fmt.Errorf("'%s' does not appear to be a git repository", name)
	}
	return rem.URLs[0], nil
}

// ---- fetch ----

func engineFetch(ctx context.Context, r *gitlib.Repository, root string, args []string, stdout, stderr io.Writer) error {
	all, prune, noTags, quiet := false, false, false, false
	var names, specs []string
	for _, a := range args {
		switch a {
		case "--all":
			all = true
		case "--prune":
			prune = true
		case "--no-tags":
			noTags = true
		case "--tags":
			// the default already follows tags
		case "-q", "--quiet", "--progress", "--no-progress":
			quiet = quiet || a == "-q" || a == "--quiet"
		default:
			if strings.HasPrefix(a, "-") {
				return fail(stderr, "fetch %s is not supported by the built-in git engine yet", a)
			}
			if len(names) == 0 && !strings.ContainsAny(a, "+:") {
				names = append(names, a)
			} else {
				specs = append(specs, a)
			}
		}
	}
	cfg, err := r.Config()
	if err != nil {
		return fail(stderr, "%s", err)
	}
	if all {
		for n := range cfg.Remotes {
			names = append(names, n)
		}
		if len(names) == 0 {
			return nil
		}
	}
	if len(names) == 0 {
		names = []string{"origin"}
	}
	for _, name := range names {
		url, err := remoteURL(r, name)
		if err != nil {
			return fail(stderr, "%s", err)
		}
		var refspecs []config.RefSpec
		if len(specs) > 0 {
			for _, s := range specs {
				rs := config.RefSpec(s)
				if err := rs.Validate(); err != nil {
					return fail(stderr, "invalid refspec '%s'", s)
				}
				refspecs = append(refspecs, rs)
			}
		} else {
			if rem := cfg.Remotes[name]; rem != nil {
				refspecs = rem.Fetch
			}
			if len(refspecs) == 0 {
				refspecs = []config.RefSpec{config.RefSpec(fmt.Sprintf(config.DefaultFetchRefSpec, name))}
			}
		}
		opts := &gitlib.FetchOptions{
			RemoteName: name,
			RefSpecs:   refspecs,
			Prune:      prune,
			Force:      len(specs) == 0, // the remote's own refspec forces; explicit ones keep their +
			Tags:       gitlib.TagFollowing,
		}
		if noTags {
			opts.Tags = gitlib.NoTags
		}
		if !quiet {
			opts.Progress = stderr
		}
		err = netRetry(ctx, url, root, func(auth transport.AuthMethod) error {
			opts.Auth = auth
			e := r.FetchContext(ctx, opts)
			if errors.Is(e, gitlib.NoErrAlreadyUpToDate) {
				return nil
			}
			return e
		})
		if err != nil {
			return fail(stderr, "%s", err)
		}
		if !quiet {
			fmt.Fprintf(stderr, "From %s\n", url)
		}
	}
	return nil
}

// ---- push ----

func enginePush(ctx context.Context, r *gitlib.Repository, root string, args []string, stdout, stderr io.Writer) error {
	setUpstream, force, lease, tags, del, quiet := false, false, false, false, false, false
	var pos []string
	for _, a := range args {
		switch a {
		case "-u", "--set-upstream":
			setUpstream = true
		case "--force", "-f":
			force = true
		case "--force-with-lease":
			lease = true
		case "--tags":
			tags = true
		case "--delete", "-d":
			del = true
		case "-q", "--quiet":
			quiet = true
		case "--progress", "--no-progress":
		default:
			if strings.HasPrefix(a, "-") {
				return fail(stderr, "push %s is not supported by the built-in git engine yet", a)
			}
			pos = append(pos, a)
		}
	}
	name := "origin"
	var refs []string
	if len(pos) > 0 {
		name = pos[0]
		refs = pos[1:]
	}
	url, err := remoteURL(r, name)
	if err != nil {
		return fail(stderr, "%s", err)
	}

	var refspecs []config.RefSpec
	switch {
	case del:
		for _, ref := range refs {
			dst := ref
			if !strings.HasPrefix(dst, "refs/") {
				dst = "refs/heads/" + dst
			}
			refspecs = append(refspecs, config.RefSpec(":"+dst))
		}
	case tags:
		refspecs = []config.RefSpec{"refs/tags/*:refs/tags/*"}
	case len(refs) > 0:
		for _, ref := range refs {
			rs := config.RefSpec(ref)
			if !strings.Contains(ref, ":") {
				src := ref
				if !strings.HasPrefix(src, "refs/") {
					src = "refs/heads/" + src
				}
				rs = config.RefSpec(src + ":" + src)
			}
			if force || lease {
				rs = config.RefSpec("+" + strings.TrimPrefix(string(rs), "+"))
			}
			if err := rs.Validate(); err != nil {
				return fail(stderr, "invalid refspec '%s'", ref)
			}
			refspecs = append(refspecs, rs)
		}
	default:
		// As git's push.default=simple: the current branch to its own
		// name, only when it tracks that name (or has no upstream yet).
		branch := headBranch(r)
		if branch == "" {
			return fail(stderr, "You are not currently on a branch.\nTo push the history leading to the current (detached HEAD) state now, use\n    git push %s HEAD:<name-of-remote-branch>", name)
		}
		if up := upstreamOf(r, branch); up != "" {
			remote, upBranch, _ := strings.Cut(up, "/")
			if remote != name || upBranch != branch {
				return fail(stderr, "The upstream branch of your current branch does not match\nthe name of your current branch.  To push to the upstream branch\non the remote, use\n    git push %s HEAD:%s", name, upBranch)
			}
		}
		rs := config.RefSpec("refs/heads/" + branch + ":refs/heads/" + branch)
		if force || lease {
			rs = config.RefSpec("+" + string(rs))
		}
		refspecs = []config.RefSpec{rs}
	}
	if len(refspecs) == 0 {
		return fail(stderr, "push needs a refspec")
	}

	opts := &gitlib.PushOptions{RemoteName: name, RefSpecs: refspecs}
	if lease {
		opts.ForceWithLease = &gitlib.ForceWithLease{}
	}
	if !quiet {
		opts.Progress = stderr
	}
	err = netRetry(ctx, url, root, func(auth transport.AuthMethod) error {
		opts.Auth = auth
		e := r.PushContext(ctx, opts)
		if errors.Is(e, gitlib.NoErrAlreadyUpToDate) {
			if !quiet {
				fmt.Fprintln(stderr, "Everything up-to-date")
			}
			return nil
		}
		return e
	})
	if err != nil {
		msg := err.Error()
		if strings.Contains(msg, "non-fast-forward") {
			return fail(stderr, "error: failed to push some refs to '%s'\nhint: Updates were rejected because the tip of your current branch is behind\nhint: its remote counterpart. Pull first, or push with lease if you mean to overwrite.", url)
		}
		return fail(stderr, "%s", err)
	}
	if setUpstream && !del && !tags {
		branch := headBranch(r)
		if branch != "" {
			cfg, err := r.Config()
			if err == nil {
				cfg.Branches[branch] = &config.Branch{Name: branch, Remote: name, Merge: plumbing.NewBranchReferenceName(branch)}
				_ = r.Storer.SetConfig(cfg)
				if !quiet {
					fmt.Fprintf(stderr, "branch '%s' set up to track '%s/%s'.\n", branch, name, branch)
				}
			}
		}
	}
	return nil
}

// ---- ls-remote ----

func engineLsRemote(ctx context.Context, r *gitlib.Repository, root string, args []string, stdout, stderr io.Writer) error {
	tagsOnly := false
	name := "origin"
	for _, a := range args {
		switch a {
		case "--tags", "-t":
			tagsOnly = true
		case "--heads", "-h", "-q", "--quiet":
		default:
			if strings.HasPrefix(a, "-") {
				return fail(stderr, "ls-remote %s is not supported by the built-in git engine yet", a)
			}
			name = a
		}
	}
	url, err := remoteURL(r, name)
	if err != nil {
		// git also takes a URL in place of a remote's name.
		if strings.Contains(name, "://") || strings.Contains(name, "@") {
			url, err = name, nil
		}
		if err != nil {
			return fail(stderr, "%s", err)
		}
	}
	var refs []*plumbing.Reference
	err = netRetry(ctx, url, root, func(auth transport.AuthMethod) error {
		rem, e := r.Remote(name)
		if e != nil {
			// a bare URL: a remote of it, in memory only
			rem = gitlib.NewRemote(r.Storer, &config.RemoteConfig{Name: name, URLs: []string{url}})
		}
		refs, e = rem.ListContext(ctx, &gitlib.ListOptions{Auth: auth})
		return e
	})
	if err != nil {
		return fail(stderr, "%s", err)
	}
	for _, ref := range refs {
		n := string(ref.Name())
		if tagsOnly && !strings.HasPrefix(n, "refs/tags/") {
			continue
		}
		fmt.Fprintf(stdout, "%s\t%s\n", ref.Hash().String(), n)
	}
	return nil
}

// ---- pull ----

func enginePull(ctx context.Context, r *gitlib.Repository, root string, args []string, stdout, stderr io.Writer) error {
	mode := ""
	for _, a := range args {
		switch a {
		case "--ff-only":
			mode = "ff"
		case "--rebase":
			mode = "rebase"
		case "--no-rebase":
			mode = "merge"
		case "-q", "--quiet", "--progress", "--no-progress":
		default:
			return fail(stderr, "pull %s is not supported by the built-in git engine yet", a)
		}
	}
	if mode == "" {
		cfg, err := r.Config()
		if err == nil && cfg.Raw.Section("pull").Option("rebase") == "true" {
			mode = "rebase"
		} else {
			mode = "ff" // the safe default: never a surprise merge commit
		}
	}
	branch := headBranch(r)
	if branch == "" {
		return fail(stderr, "You are not currently on a branch.\nPlease specify which branch you want to pull against.")
	}
	cfg, err := r.Config()
	if err != nil {
		return fail(stderr, "%s", err)
	}
	b := cfg.Branches[branch]
	if b == nil || b.Remote == "" || b.Merge == "" {
		return fail(stderr, "There is no tracking information for the current branch.\nPlease specify which branch you want to pull against.")
	}
	if b.Remote == "." {
		return fail(stderr, "pull from a local branch is not supported by the built-in git engine yet")
	}
	upBranch := strings.TrimPrefix(string(b.Merge), "refs/heads/")

	// Fetch the upstream branch, as fetch does.
	if err := engineFetch(ctx, r, root, []string{b.Remote}, stdout, stderr); err != nil {
		return err
	}
	upRef := b.Remote + "/" + upBranch
	uh, err := resolveRev(r, upRef)
	if err != nil {
		return fail(stderr, "no upstream branch '%s' after fetch", upRef)
	}
	h, ok := headHash(r)
	if !ok {
		return fail(stderr, "no HEAD")
	}
	if h == uh {
		fmt.Fprintln(stdout, "Already up to date.")
		return nil
	}
	if isAncestorOf(r, h, uh) {
		return pullFastForward(r, root, branch, uh, stdout, stderr)
	}
	if isAncestorOf(r, uh, h) {
		fmt.Fprintln(stdout, "Already up to date.")
		return nil
	}
	switch mode {
	case "ff":
		return fail(stderr, "fatal: Not possible to fast-forward, aborting.\nhint: Diverging branches can't be fast-forwarded, you need to either:\nhint: Pull with merge, or Pull with rebase.")
	case "merge":
		return engineMerge(ctx, r, root, []string{"--no-edit", upRef}, stdout, stderr)
	case "rebase":
		return engineRebase(ctx, r, root, []string{upRef}, stdout, stderr)
	}
	return nil
}

// pullFastForward moves the branch and the working tree to the upstream
// commit, refusing to touch a file the user changed, as git does.
func pullFastForward(r *gitlib.Repository, root, branch string, uh plumbing.Hash, stdout, stderr io.Writer) error {
	h, _ := headHash(r)
	oldTree, err := treeOf(r, h)
	if err != nil {
		return fail(stderr, "%s", err)
	}
	newTree, err := treeOf(r, uh)
	if err != nil {
		return fail(stderr, "%s", err)
	}
	oldFiles, newFiles := treeFiles(oldTree), treeFiles(newTree)
	idx, err := r.Storer.Index()
	if err != nil {
		return fail(stderr, "%s", err)
	}
	idxFiles := map[string]*index.Entry{}
	for _, e := range idx.Entries {
		if e.Stage == 0 {
			idxFiles[e.Name] = e
		}
	}
	for name, nf := range newFiles {
		of, was := oldFiles[name]
		if was && of.hash == nf.hash && of.mode == nf.mode {
			continue // the pull doesn't touch it
		}
		full := filepath.Join(root, name)
		if dh, _, _, err := fileHash(full); err == nil {
			base := of.hash
			if e := idxFiles[name]; e != nil {
				base = e.Hash
			}
			if !was {
				base = plumbing.ZeroHash
			}
			if dh != base {
				return fail(stderr, "error: Your local changes to the following files would be overwritten by merge:\n\t%s\nPlease commit your changes or stash them before you merge.", name)
			}
		}
	}
	for name, of := range oldFiles {
		if _, stays := newFiles[name]; stays {
			continue
		}
		full := filepath.Join(root, name)
		if dh, _, _, err := fileHash(full); err == nil {
			base := of.hash
			if e := idxFiles[name]; e != nil {
				base = e.Hash
			}
			if dh != base {
				return fail(stderr, "error: Your local changes to the following files would be overwritten by merge:\n\t%s\nPlease commit your changes or stash them before you merge.", name)
			}
		}
	}
	// Move the branch and HEAD, then make the tree match: write what
	// changed, remove what went, keep the rest of the index as it was.
	if err := r.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(branch), uh)); err != nil {
		return fail(stderr, "%s", err)
	}
	for name, nf := range newFiles {
		of, was := oldFiles[name]
		if was && of.hash == nf.hash && of.mode == nf.mode {
			continue
		}
		if err := writeBlobTo(r, nf.hash, filepath.Join(root, name)); err != nil {
			return fail(stderr, "%s", err)
		}
	}
	for name := range oldFiles {
		if _, stays := newFiles[name]; !stays {
			_ = os.Remove(filepath.Join(root, name))
		}
	}
	kept := idx.Entries[:0]
	for _, e := range idx.Entries {
		if e.Stage != 0 {
			kept = append(kept, e)
			continue
		}
		if nf, ok := newFiles[e.Name]; ok {
			e.Hash, e.Mode = nf.hash, nf.mode
			kept = append(kept, e)
		} else if _, was := oldFiles[e.Name]; !was {
			kept = append(kept, e) // staged additions stay staged
		}
	}
	for name, nf := range newFiles {
		if _, had := idxFiles[name]; !had {
			kept = append(kept, &index.Entry{Name: name, Hash: nf.hash, Mode: nf.mode, Stage: 0})
		}
	}
	idx.Entries = kept
	if err := r.Storer.SetIndex(idx); err != nil {
		return fail(stderr, "%s", err)
	}
	fmt.Fprintf(stdout, "Updating %s..%s\nFast-forward\n", h.String()[:7], uh.String()[:7])
	return nil
}

// ---- merge (fast-forward and clean three-way; conflicts stop as git's) ----

func engineMerge(ctx context.Context, r *gitlib.Repository, root string, args []string, stdout, stderr io.Writer) error {
	rev := ""
	for _, a := range args {
		switch a {
		case "--no-edit", "--no-ff":
			// --no-ff would force a merge commit; the engine fast-forwards
			// when it can, which is what the app's flows need.
		case "--ff-only":
		case "--abort":
			return mergeAbort(r, root, stderr)
		default:
			if strings.HasPrefix(a, "-") {
				return fail(stderr, "merge %s is not supported by the built-in git engine yet", a)
			}
			rev = a
		}
	}
	if rev == "" {
		return fail(stderr, "merge needs a revision")
	}
	th, err := resolveRev(r, rev)
	if err != nil {
		return fail(stderr, "bad revision '%s'", rev)
	}
	h, ok := headHash(r)
	if !ok {
		return fail(stderr, "no HEAD")
	}
	branch := headBranch(r)
	if isAncestorOf(r, th, h) {
		fmt.Fprintln(stdout, "Already up to date.")
		return nil
	}
	if isAncestorOf(r, h, th) {
		if branch == "" {
			return fail(stderr, "a detached HEAD cannot fast-forward here")
		}
		return pullFastForward(r, root, branch, th, stdout, stderr)
	}
	base := mergeBaseOf(r, h, th)
	if base == plumbing.ZeroHash {
		return fail(stderr, "fatal: refusing to merge unrelated histories")
	}
	return mergeThreeWay(ctx, r, root, branch, base, h, th, rev, stdout, stderr)
}

// mergeThreeWay merges file by file: a side that alone changed a file
// takes it whole; both changing it the same way is one change; both
// changing it differently is a conflict, written with git's markers and
// staged at 1/2/3, MERGE_HEAD left for the app's conflict flow.
func mergeThreeWay(ctx context.Context, r *gitlib.Repository, root, branch string, base, ours, theirs plumbing.Hash, rev string, stdout, stderr io.Writer) error {
	bt, err := treeOf(r, base)
	if err != nil {
		return fail(stderr, "%s", err)
	}
	ot, err := treeOf(r, ours)
	if err != nil {
		return fail(stderr, "%s", err)
	}
	tt, err := treeOf(r, theirs)
	if err != nil {
		return fail(stderr, "%s", err)
	}
	bf, of, tf := treeFiles(bt), treeFiles(ot), treeFiles(tt)
	idx, err := r.Storer.Index()
	if err != nil {
		return fail(stderr, "%s", err)
	}
	// Refuse when the working tree holds changes the merge would touch.
	for name, nf := range tf {
		if of[name] == nf {
			continue
		}
		if dh, _, _, err := fileHash(filepath.Join(root, name)); err == nil {
			if e := findEntry(idx, name); e != nil && dh != e.Hash {
				return fail(stderr, "error: Your local changes to the following files would be overwritten by merge:\n\t%s\nPlease commit your changes or stash them before you merge.", name)
			}
		}
	}

	var conflicts []string
	newEntries := map[string]*index.Entry{}
	var conflictEntries []*index.Entry

	names := map[string]bool{}
	for n := range bf {
		names[n] = true
	}
	for n := range of {
		names[n] = true
	}
	for n := range tf {
		names[n] = true
	}
	for name := range names {
		b, bok := bf[name]
		o, ook := of[name]
		t, tok := tf[name]
		switch {
		case ook && tok && o == t:
			newEntries[name] = &index.Entry{Name: name, Hash: o.hash, Mode: o.mode}
		case !ook && !tok:
			// gone on both sides
		case bok && tok && b == t:
			if ook {
				newEntries[name] = &index.Entry{Name: name, Hash: o.hash, Mode: o.mode}
			} // theirs unchanged: ours stays, or stays gone
		case bok && ook && b == o:
			if tok {
				if err := writeBlobTo(r, t.hash, filepath.Join(root, name)); err != nil {
					return fail(stderr, "%s", err)
				}
				newEntries[name] = &index.Entry{Name: name, Hash: t.hash, Mode: t.mode}
			} else {
				_ = os.Remove(filepath.Join(root, name))
			}
		case !bok && tok && !ook:
			if err := writeBlobTo(r, t.hash, filepath.Join(root, name)); err != nil {
				return fail(stderr, "%s", err)
			}
			newEntries[name] = &index.Entry{Name: name, Hash: t.hash, Mode: t.mode}
		case !bok && ook && !tok:
			newEntries[name] = &index.Entry{Name: name, Hash: o.hash, Mode: o.mode}
		default:
			// Both sides changed it differently: try a line merge of the
			// text; what it cannot join is a conflict.
			merged, ok := mergeFileLines(r, b, bok, o, ook, t, tok)
			if ok {
				h, err := storeBlob(r, merged)
				if err != nil {
					return fail(stderr, "%s", err)
				}
				mode := o.mode
				if !ook {
					mode = t.mode
				}
				if err := os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o755); err != nil {
					return fail(stderr, "%s", err)
				}
				if err := os.WriteFile(filepath.Join(root, name), merged, 0o644); err != nil {
					return fail(stderr, "%s", err)
				}
				newEntries[name] = &index.Entry{Name: name, Hash: h, Mode: mode}
				continue
			}
			conflicts = append(conflicts, name)
			writeConflictFile(r, root, name, o, ook, t, tok)
			mk := func(stage int, f treeFile, ok bool) {
				if ok {
					conflictEntries = append(conflictEntries, &index.Entry{Name: name, Hash: f.hash, Mode: f.mode, Stage: index.Stage(stage)})
				}
			}
			mk(1, b, bok)
			mk(2, o, ook)
			mk(3, t, tok)
		}
	}

	gitDir := filepath.Join(root, ".git")
	if len(conflicts) > 0 {
		entries := make([]*index.Entry, 0, len(newEntries)+len(conflictEntries))
		for _, e := range newEntries {
			entries = append(entries, e)
		}
		entries = append(entries, conflictEntries...)
		idx.Entries = entries
		if err := r.Storer.SetIndex(idx); err != nil {
			return fail(stderr, "%s", err)
		}
		_ = os.WriteFile(filepath.Join(gitDir, "MERGE_HEAD"), []byte(theirs.String()+"\n"), 0o644)
		_ = os.WriteFile(filepath.Join(gitDir, "MERGE_MSG"), []byte("Merge "+rev+"\n"), 0o644)
		for _, name := range conflicts {
			fmt.Fprintf(stdout, "CONFLICT (content): Merge conflict in %s\n", name)
		}
		return fail(stderr, "Automatic merge failed; fix conflicts and then commit the result.")
	}

	// Clean merge: a merge commit of the two heads.
	entries := make([]*index.Entry, 0, len(newEntries))
	for _, e := range newEntries {
		entries = append(entries, e)
	}
	idx.Entries = entries
	if err := r.Storer.SetIndex(idx); err != nil {
		return fail(stderr, "%s", err)
	}
	name, email := identity(r)
	sig := &object.Signature{Name: name, Email: email, When: time.Now()}
	msg := "Merge " + rev
	c := &object.Commit{
		Author:       *sig,
		Committer:    *sig,
		Message:      msg + "\n",
		ParentHashes: []plumbing.Hash{ours, theirs},
	}
	t, err := indexTree(r, idx)
	if err != nil {
		return fail(stderr, "%s", err)
	}
	tobj := r.Storer.NewEncodedObject()
	if err := t.Encode(tobj); err != nil {
		return fail(stderr, "%s", err)
	}
	th2, err := r.Storer.SetEncodedObject(tobj)
	if err != nil {
		return fail(stderr, "%s", err)
	}
	c.TreeHash = th2
	obj := r.Storer.NewEncodedObject()
	if err := c.Encode(obj); err != nil {
		return fail(stderr, "%s", err)
	}
	ch, err := r.Storer.SetEncodedObject(obj)
	if err != nil {
		return fail(stderr, "%s", err)
	}
	if branch != "" {
		if err := r.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(branch), ch)); err != nil {
			return fail(stderr, "%s", err)
		}
	} else {
		if err := r.Storer.SetReference(plumbing.NewHashReference(plumbing.HEAD, ch)); err != nil {
			return fail(stderr, "%s", err)
		}
	}
	fmt.Fprintf(stdout, "Merge made by the 'ort' strategy.\n")
	return nil
}

func findEntry(idx *index.Index, name string) *index.Entry {
	for _, e := range idx.Entries {
		if e.Name == name && e.Stage == 0 {
			return e
		}
	}
	return nil
}

// mergeFileLines joins two sides' changes of a text file line by line,
// as git's merge does for the simple cases: changes of different parts
// join; the same part changed differently is a conflict (false).
func mergeFileLines(r *gitlib.Repository, b treeFile, bok bool, o treeFile, ook bool, t treeFile, tok bool) ([]byte, bool) {
	read := func(f treeFile, ok bool) []string {
		if !ok {
			return nil
		}
		data, err := readBlob(r, f.hash)
		if err != nil || strings.IndexByte(string(data), 0) >= 0 {
			return nil // binary: no line merge
		}
		return strings.Split(string(data), "\n")
	}
	bl, ol, tl := read(b, bok), read(o, ook), read(t, tok)
	if !bok {
		return nil, false // added on both sides: conflict unless equal (handled earlier)
	}
	om := diffLines(bl, ol)
	tm := diffLines(bl, tl)
	var out []string
	i, oi, ti := 0, 0, 0
	for i < len(bl) || oi < len(om) || ti < len(tm) {
		oc := nextChange(om, oi, i)
		tc := nextChange(tm, ti, i)
		if oc == nil && tc == nil {
			// copy base lines up to the next change (or the end)
			next := len(bl)
			if oi < len(om) && om[oi].start < next {
				next = om[oi].start
			}
			if ti < len(tm) && tm[ti].start < next {
				next = tm[ti].start
			}
			if i >= len(bl) && next == len(bl) {
				break
			}
			out = append(out, bl[i:next]...)
			i = next
			continue
		}
		switch {
		case oc != nil && tc == nil:
			out = append(out, oc.add...)
			i = oc.end
			oi++
		case oc == nil && tc != nil:
			out = append(out, tc.add...)
			i = tc.end
			ti++
		default:
			if oc.start == tc.start && oc.end == tc.end && strings.Join(oc.add, "\n") == strings.Join(tc.add, "\n") {
				out = append(out, oc.add...)
				i = oc.end
				oi++
				ti++
				continue
			}
			if oc.end <= tc.start {
				out = append(out, oc.add...)
				i = oc.end
				oi++
				continue
			}
			if tc.end <= oc.start {
				out = append(out, tc.add...)
				i = tc.end
				ti++
				continue
			}
			return nil, false // overlapping changes
		}
	}
	return out2bytes(out), true
}

func out2bytes(lines []string) []byte { return []byte(strings.Join(lines, "\n")) }

type lineChange struct {
	start, end int // the base lines [start,end) replaced
	add        []string
}

func nextChange(cs []lineChange, idx, at int) *lineChange {
	if idx < len(cs) && cs[idx].start <= at {
		return &cs[idx]
	}
	return nil
}

// diffLines is the edits of base to side, by a longest-common-subsequence
// walk: equal runs pass, the rest is one change.
func diffLines(base, side []string) []lineChange {
	// Trim the common prefix and suffix, then LCS the middle.
	p := 0
	for p < len(base) && p < len(side) && base[p] == side[p] {
		p++
	}
	s := 0
	for s < len(base)-p && s < len(side)-p && base[len(base)-1-s] == side[len(side)-1-s] {
		s++
	}
	bm := base[p : len(base)-s]
	sm := side[p : len(side)-s]
	if len(bm) == 0 && len(sm) == 0 {
		return nil
	}
	if len(bm) == 0 {
		return []lineChange{{start: p, end: p, add: sm}}
	}
	if len(sm) == 0 {
		return []lineChange{{start: p, end: p + len(bm)}}
	}
	// LCS table (sizes are a file's lines; cap the quadratic cost).
	if len(bm)*len(sm) > 4_000_000 {
		return []lineChange{{start: p, end: p + len(bm), add: sm}}
	}
	lcs := make([][]int, len(bm)+1)
	for i := range lcs {
		lcs[i] = make([]int, len(sm)+1)
	}
	for i := len(bm) - 1; i >= 0; i-- {
		for j := len(sm) - 1; j >= 0; j-- {
			if bm[i] == sm[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else if lcs[i+1][j] >= lcs[i][j+1] {
				lcs[i][j] = lcs[i+1][j]
			} else {
				lcs[i][j] = lcs[i][j+1]
			}
		}
	}
	var cs []lineChange
	i, j := 0, 0
	var cur *lineChange
	flush := func() {
		if cur != nil {
			cs = append(cs, *cur)
			cur = nil
		}
	}
	for i < len(bm) && j < len(sm) {
		if bm[i] == sm[j] {
			flush()
			i++
			j++
			continue
		}
		if cur == nil {
			cur = &lineChange{start: p + i, end: p + i}
		}
		if lcs[i+1][j] >= lcs[i][j+1] {
			cur.end = p + i + 1
			i++
		} else {
			cur.add = append(cur.add, sm[j])
			j++
		}
	}
	if i < len(bm) || j < len(sm) {
		if cur == nil {
			cur = &lineChange{start: p + i, end: p + i}
		}
		cur.end = p + len(bm)
		cur.add = append(cur.add, sm[j:]...)
	}
	flush()
	return cs
}

// writeConflictFile writes git's conflict markers into the working tree.
func writeConflictFile(r *gitlib.Repository, root, name string, o treeFile, ook bool, t treeFile, tok bool) {
	var b strings.Builder
	od, td := []byte(nil), []byte(nil)
	if ook {
		od, _ = readBlob(r, o.hash)
	}
	if tok {
		td, _ = readBlob(r, t.hash)
	}
	b.WriteString("<<<<<<< HEAD\n")
	b.Write(od)
	if len(od) > 0 && od[len(od)-1] != '\n' {
		b.WriteByte('\n')
	}
	b.WriteString("=======\n")
	b.Write(td)
	if len(td) > 0 && td[len(td)-1] != '\n' {
		b.WriteByte('\n')
	}
	b.WriteString(">>>>>>> theirs\n")
	_ = os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o755)
	_ = os.WriteFile(filepath.Join(root, name), []byte(b.String()), 0o644)
}

func mergeAbort(r *gitlib.Repository, root string, stderr io.Writer) error {
	gitDir := filepath.Join(root, ".git")
	data, err := os.ReadFile(filepath.Join(gitDir, "ORIG_HEAD"))
	if err != nil {
		return fail(stderr, "fatal: There is no merge to abort (MERGE_HEAD missing).")
	}
	h := plumbing.NewHash(strings.TrimSpace(string(data)))
	branch := headBranch(r)
	if branch != "" {
		_ = r.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(branch), h))
	}
	t, err := treeOf(r, h)
	if err != nil {
		return fail(stderr, "%s", err)
	}
	tf := treeFiles(t)
	if err := syncWorktree(r, root, tf); err != nil {
		return fail(stderr, "%s", err)
	}
	idx, err := r.Storer.Index()
	if err == nil {
		entries := make([]*index.Entry, 0, len(tf))
		for name, f := range tf {
			entries = append(entries, &index.Entry{Name: name, Hash: f.hash, Mode: f.mode, Stage: 0})
		}
		idx.Entries = entries
		_ = r.Storer.SetIndex(idx)
	}
	_ = os.Remove(filepath.Join(gitDir, "MERGE_HEAD"))
	_ = os.Remove(filepath.Join(gitDir, "MERGE_MSG"))
	return nil
}

// ---- rebase (replay by cherry-pick; conflicts stop for the app) ----

func engineRebase(ctx context.Context, r *gitlib.Repository, root string, args []string, stdout, stderr io.Writer) error {
	onto := ""
	for _, a := range args {
		switch a {
		case "--abort":
			return rebaseAbort(r, root, stderr)
		case "--continue":
			return fail(stderr, "rebase --continue is not supported by the built-in git engine yet; resolve and commit, then rebase again")
		default:
			if strings.HasPrefix(a, "-") {
				return fail(stderr, "rebase %s is not supported by the built-in git engine yet", a)
			}
			onto = a
		}
	}
	if onto == "" {
		return fail(stderr, "rebase needs a branch or commit to rebase onto")
	}
	oh, err := resolveRev(r, onto)
	if err != nil {
		return fail(stderr, "bad revision '%s'", onto)
	}
	h, ok := headHash(r)
	if !ok {
		return fail(stderr, "no HEAD")
	}
	branch := headBranch(r)
	if branch == "" {
		return fail(stderr, "a detached HEAD cannot rebase here")
	}
	if isAncestorOf(r, h, oh) {
		return pullFastForward(r, root, branch, oh, stdout, stderr)
	}
	// The commits of the branch the onto side doesn't have, oldest first.
	onOnto := map[plumbing.Hash]bool{}
	walkParents(r, oh, func(hh plumbing.Hash) bool {
		onOnto[hh] = true
		return true
	})
	var picks []*object.Commit
	walkParents(r, h, func(hh plumbing.Hash) bool {
		if onOnto[hh] {
			return false
		}
		if c, err := object.GetCommit(r.Storer, hh); err == nil {
			picks = append(picks, c)
		}
		return true
	})
	// walkParents visits newest first; reverse for replay order.
	for i, j := 0, len(picks)-1; i < j; i, j = i+1, j-1 {
		picks[i], picks[j] = picks[j], picks[i]
	}
	gitDir := filepath.Join(root, ".git")
	_ = os.WriteFile(filepath.Join(gitDir, "ORIG_HEAD"), []byte(h.String()+"\n"), 0o644)
	cur := oh
	for _, c := range picks {
		nh, conflict, err := cherryPick(r, root, cur, c)
		if err != nil {
			return fail(stderr, "%s", err)
		}
		if conflict != "" {
			_ = os.WriteFile(filepath.Join(gitDir, "CHERRY_PICK_HEAD"), []byte(c.Hash.String()+"\n"), 0o644)
			_ = os.MkdirAll(filepath.Join(gitDir, "rebase-merge"), 0o755)
			_ = os.WriteFile(filepath.Join(gitDir, "rebase-merge", "head-name"), []byte("refs/heads/"+branch+"\n"), 0o644)
			_ = os.WriteFile(filepath.Join(gitDir, "rebase-merge", "onto"), []byte(oh.String()+"\n"), 0o644)
			_ = os.WriteFile(filepath.Join(gitDir, "rebase-merge", "orig-head"), []byte(h.String()+"\n"), 0o644)
			fmt.Fprintf(stdout, "CONFLICT (content): Merge conflict in %s\n", conflict)
			return fail(stderr, "error: could not apply %s... %s\nResolve all conflicts manually, mark them as resolved, then commit.", c.Hash.String()[:7], firstLine(c.Message))
		}
		cur = nh
	}
	if err := r.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(branch), cur)); err != nil {
		return fail(stderr, "%s", err)
	}
	fmt.Fprintf(stdout, "Successfully rebased and updated refs/heads/%s.\n", branch)
	return nil
}

// cherryPick applies one commit's changes onto cur, returning the new
// commit, or the first conflicted path ("" when clean).
func cherryPick(r *gitlib.Repository, root string, cur plumbing.Hash, c *object.Commit) (plumbing.Hash, string, error) {
	ct, err := c.Tree()
	if err != nil {
		return plumbing.ZeroHash, "", err
	}
	var pt *object.Tree
	if len(c.ParentHashes) > 0 {
		if pt, err = treeOf(r, c.ParentHashes[0]); err != nil {
			return plumbing.ZeroHash, "", err
		}
	} else {
		pt = emptyTree(r)
	}
	ut, err := treeOf(r, cur)
	if err != nil {
		return plumbing.ZeroHash, "", err
	}
	pf, cf, uf := treeFiles(pt), treeFiles(ct), treeFiles(ut)
	idx, err := r.Storer.Index()
	if err != nil {
		return plumbing.ZeroHash, "", err
	}
	names := map[string]bool{}
	for n := range pf {
		names[n] = true
	}
	for n := range cf {
		names[n] = true
	}
	newFiles := map[string]treeFile{}
	for n, f := range uf {
		newFiles[n] = f
	}
	for name := range names {
		p, pok := pf[name]
		cc, cok := cf[name]
		if pok && cok && p == cc {
			continue // the commit didn't change it
		}
		u, uok := uf[name]
		if uok && cok && u == cc {
			continue // already there
		}
		if !cok {
			// the commit removed it
			if uok && (!pok || u == p) {
				delete(newFiles, name)
				_ = os.Remove(filepath.Join(root, name))
			} else if uok {
				return plumbing.ZeroHash, name, nil
			}
			continue
		}
		if !uok || (pok && u == p) {
			if err := writeBlobTo(r, cc.hash, filepath.Join(root, name)); err != nil {
				return plumbing.ZeroHash, "", err
			}
			newFiles[name] = cc
			continue
		}
		// Both changed it: try the line merge against the commit's base.
		merged, ok := mergeFileLines(r, p, pok, u, true, cc, true)
		if !ok {
			writeConflictFile(r, root, name, u, true, cc, true)
			entries := make([]*index.Entry, 0, len(newFiles)+3)
			for n, f := range newFiles {
				entries = append(entries, &index.Entry{Name: n, Hash: f.hash, Mode: f.mode, Stage: 0})
			}
			if pok {
				entries = append(entries, &index.Entry{Name: name, Hash: p.hash, Mode: p.mode, Stage: 1})
			}
			entries = append(entries, &index.Entry{Name: name, Hash: u.hash, Mode: u.mode, Stage: 2})
			entries = append(entries, &index.Entry{Name: name, Hash: cc.hash, Mode: cc.mode, Stage: 3})
			idx.Entries = entries
			_ = r.Storer.SetIndex(idx)
			return plumbing.ZeroHash, name, nil
		}
		h, err := storeBlob(r, merged)
		if err != nil {
			return plumbing.ZeroHash, "", err
		}
		if err := os.WriteFile(filepath.Join(root, name), merged, 0o644); err != nil {
			return plumbing.ZeroHash, "", err
		}
		newFiles[name] = treeFile{hash: h, mode: cc.mode}
	}
	entries := make([]*index.Entry, 0, len(newFiles))
	for n, f := range newFiles {
		entries = append(entries, &index.Entry{Name: n, Hash: f.hash, Mode: f.mode, Stage: 0})
	}
	idx.Entries = entries
	if err := r.Storer.SetIndex(idx); err != nil {
		return plumbing.ZeroHash, "", err
	}
	t, err := buildTree(r, newFiles)
	if err != nil {
		return plumbing.ZeroHash, "", err
	}
	tobj := r.Storer.NewEncodedObject()
	if err := t.Encode(tobj); err != nil {
		return plumbing.ZeroHash, "", err
	}
	th, err := r.Storer.SetEncodedObject(tobj)
	if err != nil {
		return plumbing.ZeroHash, "", err
	}
	nc := &object.Commit{
		Author:       c.Author,
		Committer:    object.Signature{Name: c.Committer.Name, Email: c.Committer.Email, When: time.Now()},
		Message:      c.Message,
		TreeHash:     th,
		ParentHashes: []plumbing.Hash{cur},
	}
	obj := r.Storer.NewEncodedObject()
	if err := nc.Encode(obj); err != nil {
		return plumbing.ZeroHash, "", err
	}
	nh, err := r.Storer.SetEncodedObject(obj)
	if err != nil {
		return plumbing.ZeroHash, "", err
	}
	return nh, "", nil
}

func rebaseAbort(r *gitlib.Repository, root string, stderr io.Writer) error {
	gitDir := filepath.Join(root, ".git")
	data, err := os.ReadFile(filepath.Join(gitDir, "rebase-merge", "orig-head"))
	if err != nil {
		data, err = os.ReadFile(filepath.Join(gitDir, "ORIG_HEAD"))
		if err != nil {
			return fail(stderr, "fatal: No rebase in progress?")
		}
	}
	h := plumbing.NewHash(strings.TrimSpace(string(data)))
	branch := headBranch(r)
	if branch != "" {
		_ = r.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(branch), h))
	}
	if t, err := treeOf(r, h); err == nil {
		tf := treeFiles(t)
		_ = syncWorktree(r, root, tf)
		if idx, err := r.Storer.Index(); err == nil {
			entries := make([]*index.Entry, 0, len(tf))
			for name, f := range tf {
				entries = append(entries, &index.Entry{Name: name, Hash: f.hash, Mode: f.mode, Stage: 0})
			}
			idx.Entries = entries
			_ = r.Storer.SetIndex(idx)
		}
	}
	_ = os.RemoveAll(filepath.Join(gitDir, "rebase-merge"))
	_ = os.RemoveAll(filepath.Join(gitDir, "rebase-apply"))
	_ = os.Remove(filepath.Join(gitDir, "CHERRY_PICK_HEAD"))
	return nil
}
