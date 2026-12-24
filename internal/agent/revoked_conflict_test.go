package agent

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRevokedConflictingLogin(t *testing.T) {
	for _, interrupt := range []bool{false, true} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/agent/v1/lease/return/receipt" {
				w.WriteHeader(503)
				return
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"error":"设备未登录或已被吊销"}`))
		}))
		t.Cleanup(s.Close)
		mine := string(personalAuthJSON(t, "lease@test", "ws", "other-at", "other-rt"))
		c, h := leaseTakenOver(t, s.URL, mine, true)
		app := desktopForTest(c)
		stop := startCore(t, c)
		if len(c.Snapshot().Lifecycle.Conflicts) != 1 {
			t.Fatal("missing initial conflict")
		}
		c.opMu.Lock()
		if interrupt {
			c.daemon.Writer.beforeWrite = func(path string) error {
				if filepath.Base(path) == managedMarkerFile {
					return errors.New("interrupted")
				}
				return nil
			}
		}
		c.settleRevoked(t.Context())
		c.opMu.Unlock()
		if app.quits.Load() != 0 {
			t.Fatal("closed the user's app")
		}
		if interrupt {
			_ = stop()
			c, _ = nextStart(t, c, h)
			c.opMu.Lock()
			c.settleRevoked(t.Context())
			c.opMu.Unlock()
		}
		if err := c.allowChange("login"); err != nil {
			t.Fatal(err)
		}
		wantFile(t, filepath.Join(h, "auth.json"), mine)
		wantAbsent(t, filepath.Join(h, managedMarkerFile))
		kept, _ := filepath.Glob(c.daemon.Writer.homeStashDir(h) + "-previous-*/originals/auth.json.bak")
		if len(kept) != 1 {
			t.Fatal("original missing")
		}
		wantFile(t, kept[0], personalLogin)
		if raw := readTestFile(t, c.daemon.keptParkPath()); !strings.Contains(raw, "queued-rt") || strings.Contains(raw, "other-rt") {
			t.Fatal("archived the wrong login")
		}
	}
}

func TestRevokedResumesWithoutAnotherAnswer(t *testing.T) {
	c, h := releaseFixture(t)
	c.cfg.DeviceID = "dev"
	c.queueReturn(c.daemon.state, "stop")
	c.life.PendingReturn.ReceiptStatus = "revoked"
	if err := c.saveLife(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(h, "auth.json")); err != nil {
		t.Fatal(err)
	}
	// The connection is gone after the verdict was journalled.
	c.cfg.ServerURL = ""
	c.settleRevoked(t.Context())
	if c.life.PendingReturn != nil || c.daemon.CurrentState().GrantID != "" {
		t.Fatal("asked again for a recorded revocation")
	}
	wantFile(t, filepath.Join(h, "auth.json"), personalLogin)
}
