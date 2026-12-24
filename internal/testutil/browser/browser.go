// Package browser runs pages in a real browser engine, for tests.
package browser

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// Chromium shows pages in a real browser engine, one tab for each sign-in.
type Chromium struct {
	conn *websocket.Conn
	mu   sync.Mutex
	n    int
	wait map[int]chan json.RawMessage
}

var errGone = errors.New("the browser is gone")

func Start(t *testing.T) *Chromium {
	t.Helper()
	path := os.Getenv("CHROMIUM")
	for _, name := range []string{"chromium", "chromium-browser", "google-chrome"} {
		if p, err := exec.LookPath(name); err == nil && path == "" {
			path = p
		}
	}
	if path == "" {
		t.Skip("no Chromium on this computer")
	}
	dir, err := os.MkdirTemp("", "signin-test-")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(path, "--headless=new", "--remote-debugging-port=0", "--user-data-dir="+dir, "--no-first-run", "--no-sandbox", "--disable-gpu", "about:blank")
	out, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		for range 30 { // its helpers take a moment to end
			if os.RemoveAll(dir) == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	})
	address := make(chan string, 1)
	go func() {
		for sc := bufio.NewScanner(out); sc.Scan(); {
			if _, at, ok := strings.Cut(sc.Text(), "DevTools listening on "); ok {
				address <- at
			}
		}
	}()
	select {
	case at := <-address:
		conn, _, err := websocket.Dial(t.Context(), at, nil)
		if err != nil {
			t.Fatal(err)
		}
		conn.SetReadLimit(16 << 20)
		c := &Chromium{conn: conn, wait: map[int]chan json.RawMessage{}}
		go func() {
			for {
				var m struct {
					ID     int
					Result json.RawMessage
				}
				err := wsjson.Read(context.Background(), conn, &m)
				c.mu.Lock()
				if err != nil { // nobody will get an answer any more
					for _, ch := range c.wait {
						close(ch)
					}
					c.wait = nil
					c.mu.Unlock()
					return
				}
				if ch := c.wait[m.ID]; ch != nil {
					ch <- m.Result
					delete(c.wait, m.ID)
				}
				c.mu.Unlock()
			}
		}()
		return c
	case <-time.After(20 * time.Second):
		t.Skip("Chromium does not start here")
	}
	return nil
}

func (c *Chromium) Call(ctx context.Context, session, method string, params, out any) error {
	c.mu.Lock()
	if c.wait == nil {
		c.mu.Unlock()
		return errGone
	}
	c.n++
	id, ch := c.n, make(chan json.RawMessage, 1)
	c.wait[id] = ch
	msg := map[string]any{"id": id, "method": method, "params": params}
	if session != "" {
		msg["sessionId"] = session
	}
	// All tabs share the connection, and it ends with a write that is given up.
	write, done := context.WithTimeout(context.Background(), 10*time.Second)
	err := wsjson.Write(write, c.conn, msg)
	done()
	c.mu.Unlock()
	if err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case raw, ok := <-ch:
		if !ok {
			return errGone
		}
		if out == nil || len(raw) == 0 {
			return nil
		}
		return json.Unmarshal(raw, out)
	}
}

// Tab has cookies of its own.
type Tab struct {
	c               *Chromium
	target, session string
}

// Go opens another page in the tab.
func (w *Tab) Go(ctx context.Context, link string) error {
	return w.c.Call(ctx, w.session, "Page.navigate", map[string]any{"url": link}, nil)
}

func (c *Chromium) Open(t *testing.T, link string) *Tab {
	t.Helper()
	w := &Tab{c: c}
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	var own struct{ BrowserContextID, TargetID, SessionID string }
	// A context of its own has its own cookies, like a private window.
	for _, step := range []struct {
		method string
		params func() any
	}{
		{"Target.createBrowserContext", func() any { return struct{}{} }},
		{"Target.createTarget", func() any { return map[string]any{"url": link, "browserContextId": own.BrowserContextID} }},
		{"Target.attachToTarget", func() any { return map[string]any{"targetId": own.TargetID, "flatten": true} }},
	} {
		if err := c.Call(ctx, "", step.method, step.params(), &own); err != nil {
			t.Fatal(err)
		}
	}
	w.target, w.session = own.TargetID, own.SessionID
	return w
}

func (w *Tab) Eval(ctx context.Context, script string) (string, string, error) {
	var got struct {
		Result           struct{ Value string }
		ExceptionDetails *struct{ Text string }
	}
	if err := w.c.Call(ctx, w.session, "Runtime.evaluate", map[string]any{"expression": script, "returnByValue": true}, &got); err != nil {
		return "", "", err
	}
	if got.ExceptionDetails != nil {
		return "", "", errors.New(got.ExceptionDetails.Text)
	}
	var info struct{ TargetInfo struct{ URL string } }
	if err := w.c.Call(ctx, "", "Target.getTargetInfo", map[string]any{"targetId": w.target}, &info); err != nil {
		return "", "", err
	}
	u, err := url.Parse(info.TargetInfo.URL)
	if err != nil {
		return "", "", err
	}
	return got.Result.Value, u.Scheme + "://" + u.Host, nil
}
