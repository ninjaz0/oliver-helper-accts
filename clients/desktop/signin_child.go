package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/signin"
)

// signinChild is a sign-in window in a process of its own, see signin_windows.go.
type signinChild struct {
	cmd    *exec.Cmd
	in     io.WriteCloser
	dir    string
	happen chan string
	gone   chan struct{}
	end    sync.Once

	mu    sync.Mutex
	calls map[uint64]chan signinMessage
	n     uint64
	heard bool // a page has answered since the last one was opened
}

// A script gets lost if there is no page yet. One that only looks can be sent
// again, so that nobody has to wait until it is given up. Nothing else is ever
// sent twice: it could fill in or press something a second time.
const signinAsk = 500 * time.Millisecond

// Both scripts end in a call with a JSON object. Read the outer command,
// regardless of field order. Quotes inside string values are escaped.
func onlyLooks(script string) bool {
	i := strings.LastIndex(script, `({"`)
	if i < 0 || !strings.HasSuffix(script, ")") {
		return false
	}
	var cmd struct{ Do string }
	return json.Unmarshal([]byte(script[i+1:len(script)-1]), &cmd) == nil && cmd.Do == "look"
}

// signinMessage is one line between the two processes, in either direction.
type signinMessage struct {
	Do      string `json:"do"` // open, load, eval, say, show | ready, result, event
	ID      uint64 `json:"id,omitempty"`
	Text    string `json:"text,omitempty"` // link, script or answer
	Origin  string `json:"origin,omitempty"`
	Problem string `json:"problem,omitempty"`
	signin.Status
}

// signinFolders counts the folders of windows that are not deleted yet.
var signinFolders atomic.Int32

// signinRemoved waits until they are gone. A folder holds the cookies of a
// sign-in, so the app does not leave before, if that is a matter of seconds.
func signinRemoved(limit time.Duration) bool {
	for until := time.Now().Add(limit); signinFolders.Load() > 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(until) {
			return false
		}
	}
	return true
}

// startSigninChild starts the other process and waits until it shows the link.
// The process gets the directory for itself, and it is gone afterwards.
func startSigninChild(cmd *exec.Cmd, dir, link string) (signinWindow, error) {
	w := &signinChild{cmd: cmd, dir: dir, happen: make(chan string, 8), gone: make(chan struct{}), calls: map[uint64]chan signinMessage{}}
	fail := func(err error) (signinWindow, error) { _ = os.RemoveAll(dir); return nil, err }
	var err error
	if w.in, err = cmd.StdinPipe(); err != nil {
		return fail(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return fail(err)
	}
	if err = cmd.Start(); err != nil {
		return fail(err)
	}
	ready := make(chan struct{})
	signinFolders.Add(1)
	go w.read(out, sync.OnceFunc(func() { close(ready) }))
	w.send(signinMessage{Do: "open", Text: link})
	select {
	case <-ready:
		return w, nil
	case <-w.gone:
	case <-time.After(20 * time.Second):
	}
	w.close()
	return nil, errNoSigninWindow
}

func (w *signinChild) read(out io.Reader, ready func()) {
	defer signinFolders.Add(-1)
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	for sc.Scan() {
		var m signinMessage
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		switch m.Do {
		case "ready":
			ready()
		case "event":
			w.tell(m.Text)
		case "result":
			w.mu.Lock()
			ch := w.calls[m.ID]
			delete(w.calls, m.ID)
			w.heard = w.heard || ch != nil
			w.mu.Unlock()
			if ch != nil {
				ch <- m
			}
		}
	}
	_ = w.cmd.Wait()
	close(w.gone)
	w.tell(signinClosed)
	// The browser process lets go of its files a moment later.
	for range 50 {
		if os.RemoveAll(w.dir) == nil {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (w *signinChild) tell(event string) {
	select {
	case w.happen <- event:
	default:
	}
}

func (w *signinChild) send(m signinMessage) {
	raw, _ := json.Marshal(m)
	w.mu.Lock()
	defer w.mu.Unlock()
	_, _ = w.in.Write(append(raw, '\n'))
}

func (w *signinChild) Eval(ctx context.Context, script string) (string, string, error) {
	ch := make(chan signinMessage, 1)
	w.mu.Lock()
	w.n++
	id := w.n
	w.calls[id] = ch
	first := !w.heard && onlyLooks(script)
	w.mu.Unlock()
	w.send(signinMessage{Do: "eval", ID: id, Text: script})
	var again <-chan time.Time
	if first {
		tick := time.NewTicker(signinAsk)
		defer tick.Stop()
		again = tick.C
	}
	for {
		select {
		case m := <-ch:
			if m.Problem != "" {
				return "", "", errors.New(m.Problem)
			}
			return m.Text, m.Origin, nil
		case <-again:
			w.send(signinMessage{Do: "eval", ID: id, Text: script})
		case <-w.gone:
			return "", "", errors.New("the window is closed")
		case <-ctx.Done():
			w.mu.Lock()
			delete(w.calls, id)
			w.mu.Unlock()
			return "", "", ctx.Err()
		}
	}
}

func (w *signinChild) load(link string) {
	w.mu.Lock()
	w.heard = false
	w.mu.Unlock()
	w.send(signinMessage{Do: "load", Text: link})
}

func (w *signinChild) say(s signin.Status)   { w.send(signinMessage{Do: "say", Status: s}) }
func (w *signinChild) show()                 { w.send(signinMessage{Do: "show"}) }
func (w *signinChild) events() <-chan string { return w.happen }

// close ends the other process: it leaves when its input ends.
func (w *signinChild) close() {
	w.end.Do(func() {
		_ = w.in.Close()
		go func() {
			select {
			case <-w.gone:
			case <-time.After(5 * time.Second):
				_ = w.cmd.Process.Kill()
			}
		}()
	})
}
