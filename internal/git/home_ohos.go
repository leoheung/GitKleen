//go:build openharmony

package git

import (
	"os"
	"path/filepath"
	"strings"
)

// userHome is the home the user's files live in. On HarmonyOS the app
// sets HOME to its own sandbox (mygo keeps settings there), so
// os.UserHomeDir answers the sandbox, not the user's home: the ssh keys
// and known_hosts of the terminals are under /storage/Users/<name>.
func userHome() string { return userHomeFrom("") }

// userHomeFrom finds the user's home, the hint (a repository's working
// tree) first: the process cwd is the sandbox and listing /storage/Users
// may be refused, but the tree's path names the user outright. Then the
// cwd, then the first user folder under /storage/Users; HOME last.
func userHomeFrom(hint string) string {
	for _, p := range []string{hint, cwd()} {
		if h, ok := storageUserHome(p); ok {
			return h
		}
	}
	if entries, err := os.ReadDir("/storage/Users"); err == nil {
		for _, e := range entries {
			if e.IsDir() && e.Name() != "Public" {
				return filepath.Join("/storage/Users", e.Name())
			}
		}
	}
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	return ""
}

func cwd() string {
	wd, _ := os.Getwd()
	return wd
}

// UserHome is userHome for the app: ~/.ssh and the folders of the user,
// not the sandbox mygo sets HOME to.
func UserHome() string { return userHome() }

// storageUserHome cuts /storage/Users/<name> off a path under it.
func storageUserHome(p string) (string, bool) {
	const prefix = "/storage/Users/"
	if !strings.HasPrefix(p, prefix) {
		return "", false
	}
	rest := p[len(prefix):]
	i := strings.IndexByte(rest, '/')
	if i < 0 {
		i = len(rest)
	}
	if i == 0 {
		return "", false
	}
	return prefix + rest[:i], true
}
