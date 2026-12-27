package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func TestCheckupPreservesIPUse(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	e := newIPEnv(t)
	d := e.computer("one")
	e.src.score[ipUS] = 18
	e.rules(store.IPObserve, store.IPPause)
	e.run(6 * time.Minute)
	e.want(d, "score")
	e.goOn(d)
	e.run(2 * time.Minute)
	before, err := e.st.IPDevice(t.Context(), d.id)
	e.must(err)
	if before.Local != "installed" || e.uses() != 0 {
		t.Fatal("expected active observation", before.Local)
	}
	srv := httptest.NewServer(http.HandlerFunc(e.s.handleAgentState))
	defer srv.Close()
	dir := t.TempDir()
	cfg := agent.UIConfig{ServerURL: srv.URL, InsecureLocal: true, DeviceID: d.id, TenantID: d.tenant}
	raw, err := json.Marshal(cfg)
	e.must(err)
	e.must(os.WriteFile(filepath.Join(dir, "ui-config.json"), raw, 0600))
	e.must(os.WriteFile(filepath.Join(dir, "device-token"), []byte(d.token), 0600))
	e.must(os.WriteFile(filepath.Join(dir, "agent-state.json"), []byte(`{"grantId":"test","accountId":"test","mode":"share"}`), 0600))
	if result := agent.InspectCheckup(t.Context(), dir, cfg); result.Result != "ok" {
		t.Fatal(result.Result)
	}
	after, err := e.st.IPDevice(t.Context(), d.id)
	e.must(err)
	if after.Local != before.Local || after.WaivedAt != before.WaivedAt || e.uses() != 0 {
		t.Fatal("changed local state, waiver or use count", after.Local)
	}
	e.run(3 * time.Minute)
	if e.uses() != 0 {
		t.Fatal("counted use early")
	}
	e.run(5 * time.Second)
	if e.uses() != 1 {
		t.Fatal("interrupted the five-minute observation")
	}
}
