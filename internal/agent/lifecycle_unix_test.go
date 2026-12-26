//go:build unix

package agent

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLifecycleSessionParent(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "accts-parent-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	srv, err := NewLocalIPCServer(dir, "", []string{filepath.Join(dir, "home")})
	if err != nil {
		t.Fatal(err)
	}
	srv.HostMode = "session"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	wait, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	if err := srv.WaitReady(wait); err != nil {
		t.Fatal(err)
	}
	dial := func() net.Conn {
		conn, err := net.Dial("unix", srv.SocketPath())
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
		return conn
	}
	parent, viewer := dial(), dial()
	defer viewer.Close()
	dec := json.NewDecoder(parent)
	request := func(method, params string) ipcResponse {
		if err := json.NewEncoder(parent).Encode(ipcRequest{ID: "r", Method: method, Params: json.RawMessage(params)}); err != nil {
			t.Fatal(err)
		}
		for {
			var r ipcResponse
			if err := dec.Decode(&r); err != nil {
				t.Fatal(err)
			}
			if r.ID == "r" {
				return r
			}
		}
	}
	if request("stop_hosting", "{}").OK {
		t.Fatal("unnegotiated mutation")
	}
	if request("hello", `{"protocolVersion":1}`).Data.(map[string]any)["compatible"] != false {
		t.Fatal("legacy negotiation")
	}
	if request("hello", `{"protocolVersion":2}`).Data.(map[string]any)["compatible"] != false {
		t.Fatal("missing schemaVersion must be rejected")
	}
	if request("set_hosting_intent", `{"intent":"auto"}`).OK {
		t.Fatal("incompatible mutation")
	}
	if !request("hello", `{"protocolVersion":2,"schemaVersion":2}`).OK {
		t.Fatal("viewer negotiation")
	}
	if !srv.HasViewers() {
		t.Fatal("compatible viewer not counted")
	}
	if r := request("hello", `{"protocolVersion":2,"schemaVersion":999,"sessionParent":true}`); !r.OK || r.Data.(map[string]any)["compatible"] != false || srv.HasViewers() || srv.HasSessionParent() {
		t.Fatal("mismatched schema retained viewer or claimed parent")
	}
	if !request("export_diagnostics", "{}").OK || !request("get_snapshot", "{}").OK || request("stop_hosting", "{}").OK {
		t.Fatal("incompatible peer must be read-only")
	}
	if !request("hello", `{"protocolVersion":2,"schemaVersion":2}`).OK {
		t.Fatal("viewer renegotiation")
	}
	if request("update_preferences", `{"theme":"dark"}`).OK {
		t.Fatal("mutation without dedicated session parent")
	}
	leaving := func() bool {
		srv.lifeMu.Lock()
		defer srv.lifeMu.Unlock()
		return srv.leaving
	}
	quit := func() string {
		l, err := loadLifecycle(dir)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(l.Quit, " ")
	}
	if request(QuitSession, `{"name":"x"}`).OK || quit() != "" {
		t.Fatal("somebody else quits")
	}
	if request(LeaveSession, "").OK || leaving() {
		t.Fatal("somebody else ends the session")
	}
	if r := request("hello", `{"protocolVersion":2,"schemaVersion":2,"clientType":"test","clientBuild":1,"sessionParent":true}`); !r.OK || r.Data.(map[string]any)["hostMode"] != "session" {
		t.Fatal("session negotiation")
	}
	if !request("set_hosting_intent", `{"intent":"session"}`).OK {
		t.Fatal("intent")
	}
	srv.opMu.Lock() // It does not wait for another operation.
	if !request(QuitSession, `{"name":"x"}`).OK || quit() != "x" || !request(KeepSession, `{"name":"y"}`).OK || quit() != "x" ||
		!request(KeepSession, `{"name":"x"}`).OK || quit() != "" || !request(QuitSession, `{"name":"z"}`).OK || quit() != "z" {
		t.Fatal("the shell cannot say that its user quits", quit())
	}
	srv.opMu.Unlock()
	// A click from before arrives late, one after it does not.
	if !request(QuitSession, `{"name":"z","run":"r","n":4}`).OK || request("set_hosting_intent", `{"intent":"session","run":"r","n":3}`).OK || quit() != "z" ||
		!request("set_hosting_intent", `{"intent":"session","run":"r","n":5}`).OK || quit() != "" {
		t.Fatal("the order of the clicks does not count", quit())
	}
	if !request(LeaveSession, "").OK || !leaving() {
		t.Fatal("the shell cannot say that it ends in order")
	}
	parent.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("viewer kept session alive")
	}
	wantAbsent(t, srv.SocketPath())
}
