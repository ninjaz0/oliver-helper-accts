package agent

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func revokedGatewayForWait(t *testing.T, c *Core) {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"设备未登录或已被吊销"}`))
	}))
	t.Cleanup(ts.Close)
	configureLife(t, c, ts.URL)
}

// After the pause, installation is waiting for ChatGPT, with the person's
// own login already restored. The computer is removed while they keep working.
func TestRevokedWaitingAfterPauseAllowsLogin(t *testing.T) {
	c, h := managedShare(t, "")
	revokedGatewayForWait(t, c)
	if err := c.cleanup(c.daemon, false); err != nil {
		t.Fatal(err)
	}
	c.runCtx, c.ready = t.Context(), true
	app := desktopForTest(c)
	app.refuse = true
	c.desk.phase = "waiting_install"
	c.pauseOver = true
	c.connectionState = "disconnected"
	if _, _, err := c.readCloudGrants(t.Context()); err != errStateUnauthorized {
		t.Fatal(err)
	}
	c.opMu.Lock()
	defer c.opMu.Unlock()
	c.settleRevoked(t.Context())
	if err := c.allowChange("login"); err != nil {
		t.Fatal("revoked computer still waits to install", err)
	}
	if s := c.snapshot(nil); s.View.StatusText != "已失效" || s.Lifecycle.DesktopPhase != "" || s.PauseOver || s.Pause != nil {
		t.Fatal(s.View.StatusText, s.Lifecycle.DesktopPhase)
	}
	if app.quits.Load() != 0 {
		t.Fatal("interrupted a personal session")
	}
	wantFile(t, filepath.Join(h, "auth.json"), personalLogin)
}

// The person signed in while a pause was waiting for ChatGPT to close. The
// login now belongs to them, so revocation no longer needs to quit the app.
func TestRevokedDuringCleanupWithANewPersonalLogin(t *testing.T) {
	c, h := managedShare(t, "")
	revokedGatewayForWait(t, c)
	c.runCtx, c.ready = t.Context(), true
	app := desktopForTest(c)
	app.refuse = true
	c.lifeMu.Lock()
	err := c.cleanupFor(c.daemon, true, false)
	c.lifeMu.Unlock()
	if err != nil || c.desk.phase != "waiting_cleanup" {
		t.Fatal("not waiting for cleanup", err)
	}
	const own = `{"OPENAI_API_KEY":"changed during wait"}`
	path := filepath.Join(h, "auth.json")
	writeTestFile(t, path, own)
	c.opMu.Lock()
	defer c.opMu.Unlock()
	c.settleRevoked(t.Context())
	wantFile(t, path, own)
	if err := c.allowChange("login"); err != nil {
		t.Fatal("completed cleanup still blocks login", err)
	}
	if app.quits.Load() != 1 {
		t.Fatal("interrupted a personal session")
	}
}
