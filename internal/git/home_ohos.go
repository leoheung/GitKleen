//go:build openharmony

package git

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// userHome is the home the user's files live in. On HarmonyOS the app
// sets HOME to its own sandbox (mygo keeps settings there), so
// os.UserHomeDir answers the sandbox, not the user's home: the ssh keys
// and known_hosts of the terminals are under /storage/Users/<name>.
// The user folder holding the repositories is found from the working
// directory when it is under /storage/Users, else the first user folder
// there; HOME stays the fallback.
func userHome() string {
	if runtime.IsOpenharmony {
		if wd, err := os.Getwd(); err == nil {
			if h, ok := storageUserHome(wd); ok {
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
	}
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	return ""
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
