package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

func TestEnrollmentRetryAndJSON(t *testing.T) {
	for _, status := range []int{400, 500} {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.WriteHeader(status)
				return
			}
			io.WriteString(w, `{"tenantId":"tenant","deviceId":"device"}`)
		}))
		defer server.Close()
		dir, home := t.TempDir(), t.TempDir()
		for i, code := range []string{"invalid-secret", "valid-secret"} {
			var out bytes.Buffer
			rc := runCLI(t.Context(), []string{"enroll", "-state-dir", dir, "-codex-home-path", home, "-code", code, "-json", "-insecure-local", "-server", server.URL}, isolatedIO(&out, io.Discard))
			var obj map[string]any
			if json.Unmarshal(out.Bytes(), &obj) != nil || strings.Contains(out.String(), code) {
				t.Fatal("invalid or sensitive output")
			}
			for _, key := range []string{"action", "ok", "message", "errorCode", "localCleaned", "cloudConfirmed", "pending"} {
				if _, ok := obj[key]; !ok {
					t.Fatal(key)
				}
			}
			ok := status == 400 && i == 1
			if (rc == 0) != ok || obj["ok"] != ok || obj["cloudConfirmed"] != ok || (obj["errorCode"] == "") != ok {
				t.Fatal(status, i, rc, obj)
			}
		}
		if status == 500 && calls.Load() != 1 {
			t.Fatal("retried ambiguous result")
		}
	}
}
func TestRunReportsUntrustedGateway(t *testing.T) {
	dir := t.TempDir()
	if _, _, e := agent.LoadOrCreateIdentity(filepath.Join(dir, "device.pem"), true); e != nil {
		t.Fatal(e)
	}
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var diag bytes.Buffer
	rc := runCLI(ctx, []string{"run", "-server", srv.URL, "-state-dir", dir, "-codex-home-path", t.TempDir()}, isolatedIO(io.Discard, &diag))
	if rc == 0 || ctx.Err() != nil || !strings.Contains(diag.String(), "-ca") {
		t.Fatal(rc, diag.String())
	}
	log := agent.ProcessLog(dir, "agent").Tail(4096)
	if !strings.Contains(log, "ERROR") || !strings.Contains(log, "证书验证失败") {
		t.Fatal(log)
	}
}

type interruptInput struct{ start, stop chan struct{} }

func (r interruptInput) Read([]byte) (int, error) { close(r.start); <-r.stop; return 0, io.EOF }
func TestUpdateReadCancelled(t *testing.T) {
	r := interruptInput{make(chan struct{}), make(chan struct{})}
	defer close(r.stop)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := isolatedIO(io.Discard, io.Discard)
	s.in = r
	done := make(chan int, 1)
	dir := t.TempDir()
	go func() { done <- runCLI(ctx, []string{"check-update", "-state-dir", dir}, s) }()
	<-r.start
	cancel()
	select {
	case rc := <-done:
		if rc != 1 {
			t.Fatal(rc)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stdin blocked cancellation")
	}
}
func TestStatusAndReturnJSON(t *testing.T) {
	dir, home := t.TempDir(), t.TempDir()
	status := func(raw string, want int) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "agent-state.json"), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if rc := runCLI(t.Context(), []string{"status", "-state-dir", dir, "-codex-home-path", home}, isolatedIO(&out, io.Discard)); rc != want {
			t.Fatal(rc, raw)
		}
		return out.String()
	}
	status(`{"pendingWipeAck":{}}`, 1)
	status(`{"grantId":"g","mode":"lease","accountId":"a","generation":-1}`, 1)
	if !strings.Contains(status(`{"pendingWipeAck":{"type":"wipe_ack","grantId":"g","accountId":"a","generation":1,"restoredBackup":true}}`, 0), `"restoredBackup": true`) {
		t.Fatal("missing receipt")
	}
	var out bytes.Buffer
	rc := runCLI(t.Context(), []string{"return", "-json", "-state-dir", dir, "-codex-home-path", home}, isolatedIO(&out, io.Discard))
	if rc == 0 || !json.Valid(out.Bytes()) || !strings.Contains(out.String(), `"ok": false`) {
		t.Fatal(rc, out.String())
	}
	for _, args := range [][]string{{"return", "-json", "-unknown"}, {"return", "-unknown", "-json"}} {
		out.Reset()
		if rc := runCLI(t.Context(), args, isolatedIO(&out, io.Discard)); rc != 2 || !json.Valid(out.Bytes()) {
			t.Fatal(args, rc, out.String())
		}
	}
}
