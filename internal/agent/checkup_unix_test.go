//go:build unix

package agent

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

func TestCheckupDisconnectCancelsStateRequest(t *testing.T) {
	started, stopped := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-ACCTS-Local-State") != "switching" {
			t.Error("did not use the running helper's state")
		}
		close(started)
		<-r.Context().Done()
		close(stopped)
	}))
	defer srv.Close()
	// Serve a real socket without starting periodic refreshes against the fixture.
	c, _ := newTestCore(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c.runCtx, c.ready, c.HostMode = ctx, true, "background"
	c.cfg = UIConfig{DeviceID: "d", TenantID: "t", ServerURL: srv.URL, InsecureLocal: true}
	c.unconfirmedServer = false
	c.desk.phase = "install"
	writeTestFile(t, c.tokenPath, "dummy")
	path := filepath.Join(c.StateDir(), "check.sock")
	sock, err := bindUnixSocket(path)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); serveUnixListener(ctx, c, sock) }()
	defer func() { cancel(); <-done }()
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	dec, enc := json.NewDecoder(conn), json.NewEncoder(conn)
	var msg ipcResponse
	if err := dec.Decode(&msg); err != nil {
		t.Fatal(err)
	}
	hello, _ := json.Marshal(helloParams{ProtocolVersion: 2, SchemaVersion: SnapshotSchemaVersion})
	if err := enc.Encode(ipcRequest{ID: "1", Method: "hello", Params: hello}); err != nil {
		t.Fatal(err)
	}
	if err := dec.Decode(&msg); err != nil || !msg.OK {
		t.Fatal("handshake failed", err)
	}
	raw, _ := json.Marshal(c.cfg)
	if err := enc.Encode(ipcRequest{ID: "2", Method: "checkup_state", Params: raw}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("no request")
	}
	conn.Close()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("closing the checkup left the state request running")
	}
}
