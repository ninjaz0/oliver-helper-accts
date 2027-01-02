package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/mailsite"
	"github.com/ninjaz0/oliver-helper-accts/internal/signin"
)

// The test program plays the process with the window when it is started as such.
func init() {
	if len(os.Args) != 3 || os.Args[1] != "--fake-signin" {
		return
	}
	_ = os.WriteFile(filepath.Join(os.Args[2], "cookies"), []byte("x"), 0600)
	send := func(m signinMessage) { raw, _ := json.Marshal(m); _, _ = os.Stdout.Write(append(raw, '\n')) }
	lost := map[uint64]bool{}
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
		case m.Do == "eval" && strings.HasPrefix(m.Text, "too early") && !lost[m.ID]:
			lost[m.ID] = true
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

// What is sent before there is a page gets lost. That must not cost the whole
// time that a page may take to answer.
func TestSigninWindowAsksAgainUntilThereIsAPage(t *testing.T) {
	w, _, err := startFakeChild(t, "x")
	if err != nil {
		t.Fatal(err)
	}
	defer w.close()
	const look = `too early({"do":"look"})`
	ask := func(script string, limit time.Duration) (string, error) {
		ctx, cancel := context.WithTimeout(t.Context(), limit)
		defer cancel()
		text, _, err := w.Eval(ctx, script)
		return text, err
	}
	for range 2 {
		// Whatever does something is never sent twice, not even before any answer.
		for _, act := range []string{`too early({"do":"click","i":0})`, `too early({"do":"fill","value":"{\"do\":\"look\""})`} {
			if text, err := ask(act, 3*signinAsk); err == nil {
				t.Fatal("sent again", text)
			}
		}
		if text, err := ask(look, 4*time.Second); err != nil || text != "ran "+look {
			t.Fatal(text, err)
		}
		if text, err := ask(look, 3*signinAsk); err == nil {
			t.Fatal("sent again", text)
		}
		w.load("y")
	}
}

// The orders of both scripts are recognised as they are really sent.
func TestOnlyLooksAreSentAgain(t *testing.T) {
	w := &heardScripts{}
	g := &signin.Guide{Window: w, Rules: signin.RulesOr(nil), Email: "a@example.test", Say: func(signin.Status) {}}
	ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer cancel()
	_ = g.Run(ctx)
	_, _, _ = mailsite.Look(t.Context(), w, mailsite.Site{URL: "https://codes.example.test/"})
	if len(w.all) < 2 {
		t.Fatal(len(w.all))
	}
	for _, s := range w.all {
		if !onlyLooks(s) {
			t.Fatal(s[max(0, len(s)-200):])
		}
	}
	w.all = nil
	_ = mailsite.Centre(t.Context(), w)
	if len(w.all) != 1 || onlyLooks(w.all[0]) {
		t.Fatal("an act looks like a look")
	}
}

type heardScripts struct{ all []string }

func (w *heardScripts) Eval(_ context.Context, script string) (string, string, error) {
	w.all = append(w.all, script)
	return "", "", errors.New("no page")
}

func TestOnlyLooksReadsTheOuterCommand(t *testing.T) {
	if !onlyLooks(`page({"centreCheck":true,"do":"look"})`) {
		t.Fatal("missed a look with options")
	}
	for _, act := range []string{`page({"do":"click","holds":{"do":"look"}})`, `page({"do":"fill","value":"({\"do\":\"look\"})"})`, `page({"do":"look"}) + action()`} {
		if onlyLooks(act) {
			t.Fatal("replayed an action")
		}
	}
}
