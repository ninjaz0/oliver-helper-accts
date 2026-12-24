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

func TestRevokedAfterMarkerBeforeState(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"设备未登录或已被吊销"}`))
	}))
	defer srv.Close()
	c, h := newTestCore(t)
	configureLife(t, c, srv.URL)
	h = resolveHome(h)
	path := filepath.Join(h, "auth.json")
	writeTestFile(t, path, personalLogin)
	applyTestGrant(t, c.daemon.Writer, "g", "lease")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := c.cleanup(c.daemon, false); err != nil || len(c.life.Conflicts) == 0 {
		t.Fatal("expected a conflict before the verdict", err)
	}
	c.settleRevoked(t.Context())
	if len(c.life.Conflicts) > 0 || c.life.Op != nil || c.life.PendingReturn != nil {
		t.Fatal("stuck after explicit revocation", c.life.Conflicts)
	}
	wantFile(t, path, personalLogin)
}

func TestRevokedDuplicateMarkersKeepBothOriginals(t *testing.T) {
	c, primary := newTestCore(t)
	primary = resolveHome(primary)
	other := resolveHome(t.TempDir())
	unmarked := resolveHome(t.TempDir())
	c.cfg.CodexHomes = []string{primary, other, unmarked}
	c.daemon.Writer.Homes = c.cfg.CodexHomes
	seedLease(t, c, primary)
	c.daemon.state = LocalState{Mode: "lease", GrantID: "g", AccountID: "a", Generation: 7, LastRTHash: hashToken("tracked-rt")}
	for _, name := range []string{"auth.json", "config.toml", managedMarkerFile} {
		writeTestFile(t, filepath.Join(other, name), readTestFile(t, filepath.Join(primary, name)))
	}
	const own = `{"OPENAI_API_KEY":"secondary"}`
	writeTestFile(t, filepath.Join(unmarked, "auth.json"), own)
	if _, err := c.daemon.Writer.stashOriginals(other, []byte(own), nil); err != nil {
		t.Fatal(err)
	}
	marker, err := ReadMarker(other)
	if err != nil {
		t.Fatal(err)
	}
	marker.OriginalAuthSHA = optionalSHA([]byte(own))
	if err := marker.write(other, phaseManaged); err != nil {
		t.Fatal(err)
	}
	if err := c.cleanup(c.daemon, true); err != nil || len(c.life.Conflicts) == 0 {
		t.Fatal("released duplicate before revocation", err)
	}
	c.queueReturn(c.daemon.state, "stop")
	c.life.PendingReturn.ReceiptStatus = "revoked"
	if err := c.cleanup(c.daemon, true); err != nil || len(c.life.Conflicts) != 0 || c.life.Op != nil {
		t.Fatal("cannot settle duplicate", err, c.life.Conflicts)
	}
	wantFile(t, filepath.Join(primary, "auth.json"), personalLogin)
	wantFile(t, filepath.Join(other, "auth.json"), own)
	wantFile(t, filepath.Join(unmarked, "auth.json"), own)
}
