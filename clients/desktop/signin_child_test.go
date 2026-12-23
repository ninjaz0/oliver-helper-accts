package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/signin"
)

// The test program plays the process with the window when it is started as such.
func init() {
	if len(os.Args) != 3 || os.Args[1] != "--fake-signin" {
		return
	}
	_ = os.WriteFile(filepath.Join(os.Args[2], "cookies"), []byte("x"), 0600)
	send := func(m signinMessage) { raw, _ := json.Marshal(m); _, _ = os.Stdout.Write(append(raw, '\n')) }
	for in := bufio.NewScanner(os.Stdin); in.Scan(); {
		var m signinMessage
		_ = json.Unmarshal(in.Bytes(), &m)
		switch {
		case m.Do == "open" && m.Text == "nothing":
			os.Exit(3)
		case m.Do == "open":
			_, _ = os.Stdout.WriteString("noise of a library\n")
			send(signinMessage{Do: "ready"})
		case m.Do == "eval" && m.Text == "bad":
			send(signinMessage{Do: "result", ID: m.ID, Problem: "SyntaxError"})
		case m.Do == "eval" && m.Text != "silence":
			send(signinMessage{Do: "result", ID: m.ID + 1000}) // of nobody
			send(signinMessage{Do: "result", ID: m.ID, Text: "ran " + m.Text, Origin: "https://auth.openai.com"})
		case m.Do == "say" && m.Ask:
			send(signinMessage{Do: "event", Text: m.Step + m.Note})
		case m.Do == "show":
			os.Exit(0) // somebody closes the window
		}
	}
	os.Exit(0)
}

func startFakeChild(t *testing.T, link string) (signinWindow, string, error) {
	t.Helper()
	dir, err := os.MkdirTemp(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	w, err := startSigninChild(exec.Command(exe, "--fake-signin", dir), dir, link)
	return w, dir, err
}

func gone(t *testing.T, dir string) {
	t.Helper()
	for until := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			return
		}
		if time.Now().After(until) {
			t.Fatal("the cookies stay on the disk")
		}
	}
}

func TestSigninWindowInItsOwnProcess(t *testing.T) {
	w, dir, err := startFakeChild(t, "https://auth.openai.com/x")
	if err != nil {
		t.Fatal(err)
	}
	if text, origin, err := w.Eval(t.Context(), "1+1"); err != nil || text != "ran 1+1" || origin != "https://auth.openai.com" {
		t.Fatal(text, origin, err)
	}
	if _, _, err = w.Eval(t.Context(), "bad"); err == nil {
		t.Fatal("no error from a script that failed")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, _, err = w.Eval(ctx, "silence"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	w.say(signin.Status{Step: "a", Note: "b", Ask: true})
	if e := <-w.events(); e != "ab" {
		t.Fatal(e)
	}
	if signinRemoved(50 * time.Millisecond) {
		t.Fatal("the app could leave while the folder is there")
	}
	w.close()
	w.close()
	if !signinRemoved(5 * time.Second) {
		t.Fatal("still waiting")
	}
	gone(t, dir)
	if _, _, err = w.Eval(t.Context(), "1"); err == nil {
		t.Fatal("answers after the end")
	}

	// Closed by hand.
	if w, dir, err = startFakeChild(t, "x"); err != nil {
		t.Fatal(err)
	}
	w.show()
	if e := <-w.events(); e != signinClosed {
		t.Fatal(e)
	}
	gone(t, dir)
	w.close()

	// If it cannot open its window, the browser takes over at once.
	begin := time.Now()
	if _, dir, err = startFakeChild(t, "nothing"); err == nil || time.Since(begin) > 5*time.Second {
		t.Fatal(err, time.Since(begin))
	}
	gone(t, dir)
}

// The title bar of the window on Windows cut the end of a sentence off that tells
// the person what to do.
func TestSigninTitleFits(t *testing.T) {
	raw, err := os.ReadFile("../../internal/signin/flow.go")
	if err != nil {
		t.Fatal(err)
	}
	columns := func(s string) (n int) {
		for _, r := range s {
			n++
			if r > 0x2e80 {
				n++
			}
		}
		return n
	}
	notes := regexp.MustCompile(`(?:Note: |f\.lost\(now, )"([^"]+)"`).FindAllStringSubmatch(string(raw), -1)
	if len(notes) < 8 {
		t.Fatal("does not find the notes", len(notes))
	}
	for _, n := range notes {
		for _, step := range []string{signin.StepHuman, signin.StepManual, signin.StepCheck, signin.StepEmailCode} {
			title := signinTitle(step, n[1])
			if columns(title) > signinTitleRoom || !strings.HasSuffix(title, n[1]) {
				t.Errorf("%d columns: %s", columns(title), title)
			}
		}
	}
	if got := signinTitle(signin.StepHuman, "请在登录窗口里完成安全验证，完成后会自动继续"); got != "请在登录窗口里完成安全验证，完成后会自动继续" {
		t.Fatal(got)
	}
	if got := signinTitle(signin.StepManual, "请手动登录"); got != "没认出的页面：请手动登录" {
		t.Fatal(got)
	}
	if got := signinTitle(signin.StepPassword, ""); got != signin.StepPassword {
		t.Fatal(got)
	}
}
