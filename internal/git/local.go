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
	"runtime"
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
	gitLibs     string // the loader's search path a non-PATH git needs
	gitFound    bool   // whether a working git was found
	gitNotFound string // what was tried and why each failed, for the UI
)

// bundledGit is the git shipped in the app's own libs folder: the sandbox
// refuse to run the user's installed one, but runs what the app itself
// brought. Its dependencies, renamed to end in .so as the package wants,
// sit beside it and join the loader's path when it runs.
const bundledGit = "/data/storage/el1/bundle/libs/arm64/libgit.so"

// candidate is a place a git may be, with the library path it needs.
type candidate struct {
	path string
	libs string
}

// GitBinary is the git executable to run: "git" when it is on the PATH
// and works, else the first of the well-known places whose git runs. An
// app started by a desktop has the system's PATH alone, so the package
// manager's git is looked for directly, as VS Code does for node. Each
// candidate is tried with --version, as a place can hold the file yet
// the sandbox refuse to run it. When none works, NotFound tells why.
func GitBinary() string {
	gitBinOnce.Do(func() {
		// Where the sandbox forbids executing a file of the user's
		// folders, as HarmonyOS's does, no probe finds a git: the engine
		// answers the commands there.
		if runtime.GOOS == "openharmony" {
			gitBinPath, gitFound = "git", false
			return
		}
		cands := []candidate{{"git", ""}, {bundledGit, filepath.Dir(bundledGit)}}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			dir := filepath.Join(home, ".harmonybrew", "bin")
			cands = append(cands, candidate{filepath.Join(dir, "git"), dir})
		}
		for _, dir := range []string{"/storage/Users/currentUser/.harmonybrew/bin", "/usr/local/bin", "/usr/bin", "/bin"} {
			cands = append(cands, candidate{filepath.Join(dir, "git"), dir})
		}
		var notes []string
		for _, c := range cands {
			out, err := probe(c.path, c.libs)
			if err == nil && bytes.Contains(out, []byte("git version")) {
				gitBinPath, gitLibs, gitFound = c.path, c.libs, true
				log.Printf("git: using %s", c.path)
				return
			}
			notes = append(notes, c.path+": "+probeErr(err))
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

// probe runs git --version at p, with libs as its loader's search path.
func probe(p, libs string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, p, "--version")
	if libs != "" {
		cmd.Env = append(os.Environ(), "LD_LIBRARY_PATH="+libs)
	}
	return cmd.Output()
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
	if !gitFound || os.Getenv("GITKLEEN_ENGINE") == "1" {
		// No git runs here: the engine answers instead, in git's words.
		return runEngine(ctx, dir, stdin, stdout, stderr, args)
	}
	cmd := exec.CommandContext(ctx, gitBinPath, args...)
	cmd.Dir = dir
	// The PATH of the user's terminals, so the hooks of a repository find
	// the tools they call: node, npx, and the rest.
	cmd.Env = append(append(os.Environ(), "PATH="+Path()), env...)
	if gitLibs != "" { // the git the app brought needs its own libraries
		cmd.Env = append(cmd.Env, "LD_LIBRARY_PATH="+gitLibs)
	}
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
