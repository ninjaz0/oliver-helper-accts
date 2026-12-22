package main

import (
	"crypto/sha256"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInvalidMaintenanceNeverWrites(t *testing.T) {
	root := t.TempDir()
	for _, tc := range []struct {
		line string
		want int
	}{{"restore --help", 0}, {"renew -server bad://", 2}, {"restore -bad", 2}, {"run --help", 0}, {"enroll -code SECRET", 2}} {
		args := append([]string{"-state-dir", filepath.Join(root, "state"), "-codex-home-path", filepath.Join(root, "home")}, strings.Fields(tc.line)...)
		if got := runCLI(t.Context(), args, isolatedIO(io.Discard, io.Discard)); got != tc.want {
			t.Fatal(tc, got)
		}
		if f, e := os.ReadDir(root); e != nil || len(f) != 0 {
			t.Fatal(f, e)
		}
	}
}
func TestStatusRejectsDamagedState(t *testing.T) {
	for _, raw := range []string{"null", "{", `{"grantId":"incomplete"}`} {
		dir := t.TempDir()
		if e := os.WriteFile(filepath.Join(dir, "agent-state.json"), []byte(raw), 0600); e != nil {
			t.Fatal(e)
		}
		if rc := runCLI(t.Context(), []string{"status", "-state-dir", dir}, isolatedIO(io.Discard, io.Discard)); rc != 1 {
			t.Fatal(raw, rc)
		}
	}
}
func TestEnrollmentRefusesExistingBinding(t *testing.T) {
	dir := t.TempDir()
	if e := os.WriteFile(filepath.Join(dir, "ui-config.json"), []byte(`{"deviceId":"bound","serverUrl":"https://example.invalid"}`), 0600); e != nil {
		t.Fatal(e)
	}
	if rc := runCLI(t.Context(), []string{"enroll", "-state-dir", dir, "-server", "https://example.invalid", "-code", "fixture"}, isolatedIO(io.Discard, io.Discard)); rc != 1 {
		t.Fatal(rc)
	}
	if _, e := os.Stat(filepath.Join(dir, "device.pem")); !os.IsNotExist(e) {
		t.Fatal(e)
	}
}
func TestRenewLeavesLifecycleAndHomeAlone(t *testing.T) {
	dir, home := t.TempDir(), t.TempDir()
	path := filepath.Join(dir, "device.pem")
	if _, _, err := agent.LoadOrCreateIdentity(path, true); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Error("invalid request")
			return
		}
		b, _ := pem.Decode([]byte(body["newCertPem"]))
		if b == nil {
			t.Error("missing certificate")
			return
		}
		fmt.Fprintf(w, `{"ok":true,"fingerprint":"%x"}`, sha256.Sum256(b.Bytes))
	}))
	defer server.Close()
	life := filepath.Join(dir, "lifecycle.json")
	const original = `{"version":1,"intent":"auto","epoch":42}`
	if err := os.WriteFile(life, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	if rc := runCLI(t.Context(), []string{"renew", "-server", server.URL, "-insecure-local", "-state-dir", dir, "-codex-home-path", home}, isolatedIO(io.Discard, os.Stderr)); rc != 0 {
		t.Fatal(rc)
	}
	if b, e := os.ReadFile(life); e != nil || string(b) != original {
		t.Fatal(string(b), e)
	}
	if f, e := os.ReadDir(home); e != nil || len(f) != 0 {
		t.Fatal(f, e)
	}
}
