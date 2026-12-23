package git

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
)

// Local runs git on this computer.
var Local = &local{}

// Env adds to the environment of git run in a working tree, as the app's
// askpass for its prompts.
var Env func(dir string) []string

type local struct{}

// gitBinOnce resolves the git binary once.
var (
	gitBinOnce sync.Once
	gitBinPath string
)

// GitBinary is the git executable to run: "git" when it is on the PATH,
// else the first of the well-known places that holds one. An app started
// by a desktop has the system's PATH alone, so the package manager's git
// is looked for directly, as VS Code does for node.
func GitBinary() string {
	gitBinOnce.Do(func() {
		if _, err := exec.LookPath("git"); err == nil {
			gitBinPath = "git"
			return
		}
		candidates := []string{}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			candidates = append(candidates, filepath.Join(home, ".harmonybrew", "bin", "git"))
		}
		candidates = append(candidates,
			"/usr/local/bin/git",
			"/usr/bin/git",
			"/bin/git",
		)
		for _, p := range candidates {
			if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
				gitBinPath = p
				return
			}
		}
		gitBinPath = "git"
	})
	return gitBinPath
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
	cmd := exec.CommandContext(ctx, GitBinary(), args...)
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
