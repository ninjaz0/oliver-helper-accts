//go:build unix

package appinstall

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func codexHere() codexFiles {
	switch {
	case runtime.GOOS != "darwin":
		return codexFiles{}
	case appleSilicon():
		return codexFiles{target: "aarch64-apple-darwin"}
	}
	return codexFiles{target: "x86_64-apple-darwin"}
}

func codexBin() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "bin")
}

// codexLinks are the commands, by way of the current release.
func codexLinks(bin, current string) []link {
	return []link{
		{filepath.Join(bin, "codex"), filepath.Join(current, "bin", "codex")},
		{filepath.Join(bin, "codex-code-mode-host"), filepath.Join(current, "bin", "codex-code-mode-host")},
	}
}

// oldTargets are where its command led with an older version of that installer.
func oldTargets(current string) []string { return []string{filepath.Join(current, "codex")} }

// OpenAI's installer adds this link to what is in the archive, and takes a release
// without it for a broken one.
func completeRelease(dir string) error { return os.Symlink("bin/codex", filepath.Join(dir, "codex")) }

// keepsHistory: without this file the installer does not remove old releases.
const keepsHistory = true

// selection is what the installer writes about the first release that current
// leads to: its name, the one before, and which link it was.
func selection(release, previous, current string) (string, error) {
	var st unix.Stat_t
	if err := unix.Lstat(current, &st); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s\n%s\n%d %d %d.%09d\n", release, previous, st.Dev, st.Ino, st.Ctim.Sec, st.Ctim.Nsec), nil
}

func linkFolderOrFile(target, path string) error { return os.Symlink(target, path) }

// fileNumber leaves out the disk: its number can be another one after a restart.
func fileNumber(p string) (string, error) {
	var st unix.Stat_t
	err := unix.Lstat(p, &st)
	return fmt.Sprintf("%x", uint64(st.Ino)), err
}

// tryLock is what lockf and flock do. isNew says that the file was not there.
func tryLock(p string) (f *os.File, isNew bool, err error) {
	f, err = os.OpenFile(p, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0644)
	if isNew = err == nil; errors.Is(err, os.ErrExist) {
		f, err = os.OpenFile(p, os.O_RDWR, 0)
	}
	if err != nil {
		return nil, false, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			err = errBusy
		}
		return nil, false, err
	}
	return f, isNew, nil
}

// syncFolder makes a new name last. Not every disk can do that.
func syncFolder(dir string) {
	if f, err := os.Open(dir); err == nil {
		_ = f.Sync()
		f.Close()
	}
}

func plainTarget(p string) string { return filepath.Clean(p) }

func sameTarget(a, b string) bool { return a == b }

func searchPath() []string { return filepath.SplitList(os.Getenv("PATH")) }

// writable looks at the nearest folder that exists.
func writable(p string) error {
	for !exists(p) && filepath.Dir(p) != p {
		p = filepath.Dir(p)
	}
	if err := unix.Access(p, unix.W_OK); err != nil {
		return errLocked{p, err}
	}
	return nil
}

func quietCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, name, args...)
}

const (
	// The marks of OpenAI's installer. It then recognises the lines as its own.
	pathBegin = "# >>> Codex installer >>>"
	pathEnd   = "# <<< Codex installer <<<"
	shellTime = 8 * time.Second
)

// pathEdit adds a few lines to a file that the shell reads when it starts.
type pathEdit struct {
	File  string
	Lines string
	New   bool // the file did not exist
}

// apply only appends, and all at once.
func (e *pathEdit) apply() (err error) {
	f, err := os.OpenFile(e.File, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0644)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if _, err := f.WriteString(e.Lines); err != nil {
		return errors.Join(err, f.Truncate(st.Size()))
	}
	return f.Sync()
}

// undo takes out exactly these lines, wherever they are by now.
func (e *pathEdit) undo() error {
	raw, err := os.ReadFile(e.File)
	if err != nil {
		return err
	}
	before, after, ours := strings.Cut(string(raw), e.Lines)
	if !ours {
		// The power may have gone in the middle of them.
		for n := len(e.Lines) - 1; n > len(pathBegin); n-- {
			if cut, ok := strings.CutSuffix(string(raw), e.Lines[:n]); ok {
				before, after, ours = cut, "", true
				break
			}
		}
	}
	if !ours {
		return nil
	}
	if e.New && before+after == "" {
		return os.Remove(e.File)
	}
	if after == "" {
		return os.Truncate(e.File, int64(len(before)))
	}
	// Something was added below. Replace the file as a whole, or a power cut could
	// cost somebody the settings of their shell. Links to it stay links.
	file, err := filepath.EvalSymlinks(e.File)
	if err != nil {
		return err
	}
	st, err := os.Stat(file)
	if err != nil {
		return err
	}
	next := file + ".accts"
	if err := writeSynced(next, []byte(before+after), st.Mode().Perm()); err != nil {
		_ = os.Remove(next)
		return err
	}
	return os.Rename(next, file)
}

// planPath says what has to be added so that a new terminal finds the command.
// Nothing, if it does already. The folder goes last: another Codex, or any other
// program that somebody has, stays the one that runs.
func planPath(ctx context.Context, bin string) (*pathEdit, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/zsh"
	}
	said, _ := askShell(ctx, shell)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if said.codex != "" {
		inShell.Store(&said.codex) // a path, or the text of an alias
	}
	if slices.Contains(filepath.SplitList(said.path), bin) {
		return nil, nil
	}
	return planFile(home, bin, filepath.Base(shell), said.zdotdir)
}

func planFile(home, bin, shell, zdotdir string) (*pathEdit, error) {
	dir := bin
	if rest, ok := strings.CutPrefix(bin, home+"/"); ok {
		dir = "$HOME/" + rest
	}
	line := `export PATH="$PATH:` + dir + `"`
	var file string
	switch shell {
	case "zsh":
		if zdotdir == "" {
			zdotdir = home
		}
		file = filepath.Join(zdotdir, ".zprofile")
	case "bash":
		// It only reads the first of these. A new one would hide the others.
		file = filepath.Join(home, ".bash_profile")
		for _, name := range []string{".bash_profile", ".bash_login", ".profile"} {
			if exists(filepath.Join(home, name)) {
				file = filepath.Join(home, name)
				break
			}
		}
	case "fish":
		file, line = filepath.Join(home, ".config", "fish", "config.fish"), `set -gx PATH $PATH "`+dir+`"`
	default:
		file = filepath.Join(home, ".profile")
	}
	edit := &pathEdit{File: file, Lines: "\n" + pathBegin + "\n" + line + "\n" + pathEnd + "\n"}
	raw, err := os.ReadFile(file)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if _, err := os.Lstat(file); err == nil {
			return nil, fmt.Errorf("%s leads nowhere", file)
		}
		edit.New = true
		if !exists(filepath.Dir(file)) {
			return nil, &os.PathError{Op: "open", Path: filepath.Dir(file), Err: os.ErrNotExist}
		}
		return edit, writable(filepath.Dir(file))
	case err != nil:
		return nil, err
	}
	// Twice would not help, and taking ours back could hit the ones of before.
	if strings.Contains(string(raw), edit.Lines) {
		return nil, nil
	}
	return edit, writable(file)
}

type shellSays struct{ path, codex, zdotdir string }

// askShell starts the person's own shell like a new terminal does, to learn its
// PATH and whether it knows a Codex. It gives up on one that takes too long.
func askShell(ctx context.Context, shell string) (said shellSays, ok bool) {
	const mark = "__accts__"
	ctx, cancel := context.WithTimeout(ctx, shellTime)
	defer cancel()
	cmd := exec.CommandContext(ctx, shell, "-l", "-i", "-c",
		`printf '\n`+mark+`%s\n`+mark+`%s\n`+mark+`%s\n' "$PATH" "$(command -v codex)" "$ZDOTDIR"`)
	cmd.Env = append(os.Environ(), "TERM=dumb")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // away from any terminal, and killed with all it started
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	if home, err := os.UserHomeDir(); err == nil {
		cmd.Dir = home
	}
	out, _ := cmd.Output()
	var got []string
	for line := range strings.SplitSeq(string(out), "\n") {
		if v, ok := strings.CutPrefix(line, mark); ok {
			got = append(got, strings.TrimSpace(v))
		}
	}
	if len(got) != 3 {
		return shellSays{}, false
	}
	return shellSays{got[0], got[1], got[2]}, true
}
