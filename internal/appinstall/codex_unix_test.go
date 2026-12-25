//go:build unix

package appinstall

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func benchPlan(home, bin string) (*pathEdit, error) { return planFile(home, bin, "zsh", "") }

func benchPath(home string) string {
	raw, _ := os.ReadFile(filepath.Join(home, ".zprofile"))
	return string(raw)
}

func write(t *testing.T, p, text string, mode os.FileMode) string {
	t.Helper()
	if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0755), os.WriteFile(p, []byte(text), mode)); err != nil {
		t.Fatal(err)
	}
	return p
}

func read(t *testing.T, p string) string {
	t.Helper()
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestPathGoesAndLeavesNoTrace(t *testing.T) {
	for _, old := range []string{"", "export A=1\n", "no newline at the end", "a\n\n\n", "Umlaute äöü\r\n"} {
		home := t.TempDir()
		file := write(t, filepath.Join(home, ".zprofile"), old, 0600)
		e, err := planFile(home, filepath.Join(home, ".local", "bin"), "zsh", "")
		if err != nil || e.File != file || e.New {
			t.Fatal(e, err)
		}
		if err := e.apply(); err != nil {
			t.Fatal(err)
		}
		if got := read(t, file); got != old+"\n# >>> Codex installer >>>\nexport PATH=\"$PATH:$HOME/.local/bin\"\n# <<< Codex installer <<<\n" {
			t.Fatalf("%q", got)
		}
		applied := read(t, file)
		if err := e.undo(); err != nil || read(t, file) != old {
			t.Fatalf("%q %v", read(t, file), err)
		}
		// Somebody has written more below in the meantime.
		write(t, file, applied+"alias x=y\n", 0600)
		if err := e.undo(); err != nil || read(t, file) != old+"alias x=y\n" {
			t.Fatalf("%q %v", read(t, file), err)
		}
		// The power went in the middle.
		write(t, file, applied[:len(applied)-9], 0600)
		if err := e.undo(); err != nil || read(t, file) != old {
			t.Fatalf("%q %v", read(t, file), err)
		}
		if err := e.undo(); err != nil || read(t, file) != old {
			t.Fatal("twice", err)
		}
		if st, _ := os.Stat(file); st.Mode().Perm() != 0600 {
			t.Fatal(st.Mode())
		}
	}
}

func TestPathFile(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, ".local", "bin")
	plan := func(shell, zdotdir string) *pathEdit {
		t.Helper()
		e, err := planFile(home, bin, shell, zdotdir)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	// A file that is not there yet goes again as well.
	e := plan("zsh", "")
	if err := e.apply(); err != nil || !e.New || !exists(e.File) {
		t.Fatal(err)
	}
	if again := plan("zsh", ""); again != nil {
		t.Fatal("twice")
	}
	if err := e.undo(); err != nil || exists(e.File) {
		t.Fatal(err)
	}
	other := filepath.Join(home, "zsh")
	write(t, filepath.Join(other, ".zshrc"), "", 0644)
	if e := plan("zsh", other); e.File != filepath.Join(other, ".zprofile") {
		t.Fatal(e.File)
	}
	// A new .bash_profile would hide what bash reads now.
	if e := plan("bash", ""); filepath.Base(e.File) != ".bash_profile" || !e.New {
		t.Fatal(e)
	}
	write(t, filepath.Join(home, ".profile"), "x\n", 0644)
	if e := plan("bash", ""); filepath.Base(e.File) != ".profile" {
		t.Fatal(e.File)
	}
	// Settings that are kept elsewhere stay a link.
	real := write(t, filepath.Join(home, "dotfiles", "zprofile"), "mine\n", 0644)
	if err := os.Symlink(real, filepath.Join(home, ".zprofile")); err != nil {
		t.Fatal(err)
	}
	e = plan("zsh", "")
	if err := e.apply(); err != nil || !strings.Contains(read(t, real), "Codex installer") {
		t.Fatal(err)
	}
	write(t, real, read(t, real)+"more\n", 0644)
	if err := e.undo(); err != nil || read(t, real) != "mine\nmore\n" {
		t.Fatal(err, read(t, real))
	}
	if _, err := os.Readlink(e.File); err != nil {
		t.Fatal("no link any more")
	}
}

func TestNoRights(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root may do everything")
	}
	home := t.TempDir()
	file := write(t, filepath.Join(home, ".zprofile"), "mine", 0400)
	if _, err := planFile(home, filepath.Join(home, "bin"), "zsh", ""); !errors.Is(err, os.ErrPermission) {
		t.Fatal(err)
	}
	if read(t, file) != "mine" {
		t.Fatal("changed")
	}
	// The folders are looked at before anybody waits for the download.
	b := newBench(t, goodPackage(t))
	if err := os.MkdirAll(filepath.Dir(b.bin), 0755); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{filepath.Dir(b.bin), b.codexPlacer.home} {
		if err := b.ready(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0500); err != nil {
			t.Fatal(err)
		}
		err := b.ready(t.Context())
		if !errors.Is(err, os.ErrPermission) {
			t.Fatal(dir, err)
		}
		var s State
		if (&Job{name: codexName}).explain(&s, err); s.Title != "Codex CLI 没有装好" || s.Text != "没有权限写入 "+dir {
			t.Fatalf("%+v", s)
		}
		before := b.tree()
		if _, err := b.install(t.Context(), b.archive); !errors.Is(err, os.ErrPermission) {
			t.Fatal(dir, err)
		}
		b.same(before, dir)
		if err := os.Chmod(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAskShell(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	own := write(t, filepath.Join(home, "own", "codex"), "#!/bin/sh\n", 0755)
	write(t, filepath.Join(home, ".bash_profile"), "echo hello; export PATH=\"$HOME/own:$PATH\"\n", 0644)
	said, ok := askShell(t.Context(), bash)
	if !ok || said.codex != own || !strings.HasPrefix(said.path, filepath.Dir(own)+":") {
		t.Fatal(said, ok)
	}
	// One that waits for an answer must not hold everything up, nor stay behind.
	write(t, filepath.Join(home, ".bash_profile"), "sleep 321 & sleep 321\n", 0644)
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, ok := askShell(ctx, bash); ok || time.Since(start) > 3*time.Second {
		t.Fatal(ok, time.Since(start))
	}
	if out, _ := exec.Command("pgrep", "-f", "^sleep 321$").Output(); len(out) > 0 {
		t.Fatalf("still running: %s", out)
	}
}

// In a real shell: the command is found afterwards, and one that somebody has
// already still comes first.
func TestNewTerminalFindsIt(t *testing.T) {
	for _, shell := range []string{"zsh", "bash"} {
		path, err := exec.LookPath(shell)
		if err != nil {
			t.Log("no", shell)
			continue
		}
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("ZDOTDIR", "")
		if err := os.Unsetenv("ZDOTDIR"); err != nil {
			t.Fatal(err)
		}
		t.Setenv("SHELL", path)
		t.Setenv("PATH", "/usr/bin:/bin")
		inShell.Store(nil)
		bin := filepath.Join(home, ".local", "bin")
		ours := write(t, filepath.Join(bin, "codex"), "#!/bin/sh\n", 0755)
		e, err := planPath(t.Context(), bin)
		if err != nil || e == nil {
			t.Fatal(shell, e, err)
		}
		if err := e.apply(); err != nil {
			t.Fatal(err)
		}
		if said, _ := askShell(t.Context(), path); said.codex != ours {
			t.Fatalf("%s: %+v", shell, said)
		}
		for name, how := range terminals {
			if where, err := inTerminal(t.Context(), how, whereCodex); err != nil || where != ours {
				t.Fatalf("%s, %s: %q %v", shell, name, where, err)
			}
		}
		if again, err := planPath(t.Context(), bin); err != nil || again != nil {
			t.Fatal(shell, "twice", again, err)
		}
		theirs := write(t, filepath.Join(home, "theirs", "codex"), "#!/bin/sh\n", 0755)
		rc := map[string]string{"zsh": ".zshrc", "bash": ".bash_profile"}[shell]
		old, _ := os.ReadFile(filepath.Join(home, rc))
		write(t, filepath.Join(home, rc), string(old)+"export PATH=\"$HOME/theirs:$PATH\"\n", 0644)
		if said, _ := askShell(t.Context(), path); said.codex != theirs {
			t.Fatalf("%s: %+v", shell, said)
		}
	}
	inShell.Store(nil)
}

// What OpenAI's installer looks for before it takes a release for a complete one,
// and before it removes old ones.
func TestLikeTheInstaller(t *testing.T) {
	b := newBench(t, goodPackage(t))
	if _, err := b.install(t.Context(), b.archive); err != nil {
		t.Fatal(err)
	}
	current := filepath.Join(b.root(), "current")
	if to, err := os.Readlink(filepath.Join(current, "codex")); err != nil || to != "bin/codex" {
		t.Fatal(to, err)
	}
	history := read(t, filepath.Join(b.root(), "selection-history"))
	if !regexp.MustCompile(`^1\.2\.3-here\n\n[0-9]+ [0-9]+ [0-9]+\.[0-9]{9}\n$`).MatchString(history) {
		t.Fatalf("%q", history)
	}
	if runtime.GOOS != "darwin" {
		return // Only the stat of a Mac matters. Others round the time, like the one of Ubuntu.
	}
	// The very command of the installer. It compares the text.
	cmd := exec.Command("/usr/bin/stat", "-f", "%d %i %Fc", current)
	cmd.Env = []string{"LC_ALL=C"}
	id, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if want := "1.2.3-here\n\n" + string(id); history != want {
		t.Fatalf("%q, not %q", history, want)
	}
}

// Somebody has deleted ~/.codex, and the command leads nowhere.
func TestFindsNoCodexInDeadLink(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", "")
	t.Setenv("PATH", "/usr/bin:/bin")
	inShell.Store(nil)
	if f := FindCodex(); f.State != Missing {
		t.Skip("this computer has one:", f)
	}
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0755); err != nil {
		t.Fatal(err)
	}
	for target, want := range map[string]string{
		filepath.Join(home, ".codex", "packages", "standalone", "current", "bin", "codex"): Missing,
		filepath.Join(home, ".codex", "packages", "standalone", "current", "codex"):        Missing,
		filepath.Join(home, "mine", "codex"):                                               Unknown,
	} {
		p := filepath.Join(bin, "codex")
		_ = os.Remove(p)
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
		if f := FindCodex(); f.State != want {
			t.Fatalf("%s: %+v", target, f)
		}
	}
}

// hinder makes a folder that cannot be moved or removed.
func hinder(t *testing.T, dir string) (free func()) {
	t.Helper()
	if os.Getuid() == 0 {
		t.Skip("root may do everything")
	}
	parent := filepath.Dir(dir)
	if err := os.Chmod(parent, 0500); err != nil {
		t.Fatal(err)
	}
	free = func() { _ = os.Chmod(parent, 0755) }
	t.Cleanup(free)
	return free
}

const whereCodex = "command -v codex"

// The ways in which people get a shell on a Mac: Terminal and the one in VS Code
// begin a login shell. What is started from there inherits its PATH.
var terminals = map[string]string{
	"Terminal":             `exec "$SHELL" -l -i -c "$LINE"`,
	"a script":             `exec "$SHELL" -l -c "$LINE"`,
	"a shell in a shell":   `exec "$SHELL" -l -i -c '"$SHELL" -i -c "$LINE"'`,
	"a program in a shell": `exec "$SHELL" -l -i -c '/bin/sh -c "$LINE"'`,
}

// inTerminal runs a line without anything of the environment of this test but HOME
// and SHELL.
func inTerminal(ctx context.Context, how, line string) (string, error) {
	const mark = "__said__"
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", how)
	cmd.Env = []string{"HOME=" + os.Getenv("HOME"), "USER=" + os.Getenv("USER"), "LOGNAME=" + os.Getenv("USER"), "SHELL=" + os.Getenv("SHELL"),
		"TERM=xterm-256color", "PATH=/usr/bin:/bin:/usr/sbin:/sbin", "LINE=echo; echo " + mark + "; " + line}
	out, err := cmd.CombinedOutput()
	_, said, ok := strings.Cut(string(out), mark+"\n")
	if !ok {
		return "", fmt.Errorf("the shell itself failed: %w: %s", err, out)
	}
	return strings.TrimSpace(said), err
}

func newTerminal(ctx context.Context, line string) (string, error) {
	return inTerminal(ctx, terminals["Terminal"], line)
}

func TestFileNumberIsWithoutTheDisk(t *testing.T) {
	p := write(t, filepath.Join(t.TempDir(), "file"), "x", 0644)
	var st unix.Stat_t
	if err := unix.Lstat(p, &st); err != nil {
		t.Fatal(err)
	}
	if n, err := fileNumber(p); err != nil || n != fmt.Sprintf("%x", uint64(st.Ino)) {
		t.Fatal(n, err)
	}
}

// The lines for PATH cannot be taken back, so nobody may forget them.
func TestLinesThatStayAreNotForgotten(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root may do everything")
	}
	b := newBench(t, goodPackage(t))
	b.killAt("done")
	file := filepath.Join(b.home, ".zprofile")
	ours := read(t, file)
	write(t, file, ours+"export B=2\n", 0644)
	if err := os.Chmod(b.home, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(b.home, 0755) })
	if err := b.placer().tidy(t.Context(), 0); !errors.Is(err, errUnfinished) {
		t.Fatal(err)
	}
	if err := os.Chmod(b.home, 0755); err != nil {
		t.Fatal(err)
	}
	if err := b.placer().tidy(t.Context(), 0); err != nil || read(t, file) != "export A=1export B=2\n" {
		t.Fatalf("%v %q", err, read(t, file))
	}
}
