package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/egress"
)

// The test binary runs as accts-agent itself.
func TestMain(m *testing.M) {
	if os.Getenv("ACCTS_TEST_AGENT") != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

// startObserver runs "accts-agent observe-egress" and returns how to end it
// the way the desktop shell does.
func startObserver(t *testing.T, dir string) (stop func()) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "observe-egress", "-state-dir", dir)
	cmd.Env = append(os.Environ(), "ACCTS_TEST_AGENT=1", "CODEX_HOME="+t.TempDir())
	cmd.Stderr = t.Output()
	hold, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		hold.Close()
		kill := time.AfterFunc(10*time.Second, func() { _ = cmd.Process.Kill() })
		defer kill.Stop()
		if err := cmd.Wait(); err != nil {
			t.Fatal("the observer did not end by itself:", err)
		}
	}
}

func TestObserveEgressWithoutLogin(t *testing.T) {
	dir := t.TempDir()
	stop := startObserver(t, dir)
	time.Sleep(300 * time.Millisecond)
	stop()
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatal("wrote something without a login", files, err)
	}
}

func TestObserveEgressUntilTheShellEnds(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	var origin string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		body, _ := io.ReadAll(r.Body)
		seen = append(seen, r.URL.Path+" "+r.Header.Get("Authorization")+" "+string(body))
		switch r.URL.Path {
		case egress.SessionPath:
			_ = json.NewEncoder(w).Encode(egress.SessionResponse{Enabled: true, Session: "s1", RenewAfterMs: 480000,
				Entries: []egress.Entry{{Family: egress.V4, Origin: origin, Ticket: "ticket"}}})
		case egress.ObservePath:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()
	origin = srv.URL

	dir := t.TempDir()
	cfg, _ := json.Marshal(agent.UIConfig{ServerURL: srv.URL, InsecureLocal: true, DeviceID: "dev", Username: "demo"})
	for name, data := range map[string][]byte{"ui-config.json": cfg, "device-token": []byte("secret")} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	stop := startObserver(t, dir)
	want := []string{egress.SessionPath + " Bearer secret {}", egress.ObservePath + ` Bearer ticket {"round_seq":1}`}
	for until := time.Now().Add(4 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		mu.Lock()
		got := slices.Clone(seen)
		mu.Unlock()
		if slices.Equal(got, want) {
			break
		}
		if time.Now().After(until) {
			t.Fatalf("requests %q", got)
		}
	}
	stop()
	mu.Lock()
	defer mu.Unlock()
	if got := seen[len(want):]; !slices.Equal(got, []string{egress.EndPath + ` Bearer secret {"session":"s1"}`}) {
		t.Fatalf("after the shell: %q", got)
	}
}
