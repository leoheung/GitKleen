package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Local runs git on this computer.
var Local = &local{}

// Env adds to the environment of git run in a working tree, as the app's
// askpass for its prompts.
var Env func(dir string) []string

type local struct{}

// gitBinOnce resolves the git binary once.
var (
	gitBinOnce  sync.Once
	gitBinPath  string
	gitFound    bool   // whether a working git was found
	gitNotFound string // what was tried and why each failed, for the UI
)

// GitBinary is the git executable to run: "git" when it is on the PATH
// and works, else the first of the well-known places whose git runs. An
// app started by a desktop has the system's PATH alone, so the package
// manager's git is looked for directly, as VS Code does for node. Each
// candidate is tried with --version, as a place can hold the file yet
// the sandbox refuse to run it. When none works, NotFound tells why.
func GitBinary() string {
	gitBinOnce.Do(func() {
		candidates := []string{"git"}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			candidates = append(candidates, filepath.Join(home, ".harmonybrew", "bin", "git"))
		}
		candidates = append(candidates,
			"/storage/Users/currentUser/.harmonybrew/bin/git",
			"/usr/local/bin/git",
			"/usr/bin/git",
			"/bin/git",
		)
		var notes []string
		for _, p := range candidates {
			out, err := probe(p)
			if err == nil && bytes.Contains(out, []byte("git version")) {
				gitBinPath, gitFound = p, true
				log.Printf("git: using %s", p)
				return
			}
			notes = append(notes, p+": "+probeErr(err))
		}
		gitNotFound = "git executable not found; tried " + strings.Join(notes, "; ")
		log.Print(gitNotFound)
		gitBinPath = "git"
	})
	return gitBinPath
}

// NotFound tells why no git was found, when GitBinary has none that runs.
func NotFound() string {
	GitBinary()
	return gitNotFound
}

// probe runs git --version at p, for the resolution.
func probe(p string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, p, "--version").Output()
}

// probeErr names a probe's failure for the user.
func probeErr(err error) string {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return fmt.Sprintf("ran but failed: %s", strings.TrimSpace(string(exit.Stderr)))
	}
	return err.Error()
}

// BinDir is the folder GitBinary is in, for the PATH of git and its hooks
// when git is not on the PATH itself. It is "" when git is on the PATH.
func BinDir() string {
	if p := GitBinary(); p != "git" {
		return filepath.Dir(p)
	}
	return ""
}

func (*local) Exec(ctx context.Context, dir string, env []string, stdin io.Reader, stdout, stderr io.Writer, args ...string) error {
	GitBinary()
	if !gitFound {
		return errors.New(gitNotFound)
	}
	cmd := exec.CommandContext(ctx, gitBinPath, args...)
	cmd.Dir = dir
	// The PATH of the user's terminals, so the hooks of a repository find
	// the tools they call: node, npx, and the rest.
	cmd.Env = append(append(os.Environ(), "PATH="+Path()), env...)
	if Env != nil {
		cmd.Env = append(cmd.Env, Env(dir)...)
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	hideWindow(cmd)
	return cmd.Run()
}

func (*local) ReadFile(_ context.Context, path string) ([]byte, error) { return os.ReadFile(path) }

func (*local) WriteFile(_ context.Context, path string, data []byte) error {
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode()
	} else if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, mode)
}

func (*local) RemoveAll(_ context.Context, path string) error { return os.RemoveAll(path) }

func (*local) Exists(_ context.Context, path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func (*local) Join(dir, rel string) string { return filepath.Join(dir, filepath.FromSlash(rel)) }

func (*local) Host() string { return "" }

func (l *local) trust(dir string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	_, err = git(context.Background(), l, abs, "", nil, "config", "--global", "--add", "safe.directory", filepath.ToSlash(abs))
	return err
}
