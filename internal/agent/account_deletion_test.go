package agent_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/scheduler"
	"github.com/ninjaz0/oliver-helper-accts/internal/server"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// Exercise the released Core against a disposable local gateway. All state,
// including the simulated desktop's home, is private to this test.
func TestTerminalLeaseDesktopCleanup(t *testing.T) {
	for _, scenario := range []string{"delete", "restart", "force", "lost", "timeout", "missed-notice"} {
		t.Run(scenario, func(t *testing.T) {
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			v, err := vault.New(make([]byte, 32))
			check(err)
			db, err := store.Open(filepath.Join(t.TempDir(), "test.db"), v)
			check(err)
			defer db.Close()
			var offset atomic.Int64
			db.SetClock(func() time.Time { return time.Now().Add(time.Duration(offset.Load())) })
			deny := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("unexpected upstream request %s", r.URL.Path)
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			defer deny.Close()
			oa := oauth.NewClient()
			oa.AuthBaseURL, oa.ChatGPTBaseURL = deny.URL, deny.URL
			defer oa.CloseIdleConnections()
			h := hub.New()
			coord := scheduler.New(db, oa, h, scheduler.DefaultConfig())
			srv := server.New(db, oa, coord, h, server.Config{AdminKey: "admin-fixture-12345678901234567"})
			ts := httptest.NewTLSServer(srv.Handler())
			defer func() { srv.Shutdown(); ts.Close(); srv.Wait() }()
			_, err = db.CreateTenant(store.TenantInput{Name: "Cleanup", Username: "local", Password: "password-fixture", MaxDevices: 1, Mode: &store.TenantModeConfig{AccessMode: store.AccessPoolFree}}, "platform")
			check(err)
			t.Setenv("OLIVER_ACCTS_SERVER_URL", ts.URL)
			t.Setenv("OLIVER_ACCTS_CA", writeCertPEM(t, ts))
			home, dir := t.TempDir(), t.TempDir()
			var core *agent.Core
			start := func() {
				t.Helper()
				core, err = agent.NewCore(dir, "", []string{home})
				check(err)
				core.HostMode = "background"
				core.DesktopRunning = func() bool { return false }
				go func(c *agent.Core) { _ = c.Run(t.Context()) }(core)
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				check(core.WaitReady(ctx))
			}
			call := func(method, body string) any {
				t.Helper()
				result, err := core.Call(t.Context(), method, json.RawMessage(body))
				check(err)
				return result
			}
			wait := func(what string, ok func(agent.LocalSnapshot) bool) {
				t.Helper()
				deadline := time.Now().Add(8 * time.Second)
				if scenario == "missed-notice" && what == "cleanup acknowledgement" {
					deadline = time.Now().Add(25 * time.Second)
				}
				for time.Now().Before(deadline) {
					if ok(core.Snapshot()) {
						return
					}
					time.Sleep(15 * time.Millisecond)
				}
				s := core.Snapshot()
				t.Fatalf("%s: state %s, pending=%v", what, s.ConnectionState, s.Lifecycle.PendingReturn != nil)
			}
			start()
			defer func() { _ = core.ShutdownLocal(t.Context()) }()
			session := call("login", `{"username":"local","password":"password-fixture"}`).(agent.LocalSnapshot)
			device := session.Config.DeviceID
			call("set_hosting_intent", `{"intent":"auto"}`)
			exp := time.Now().Add(time.Hour).Unix()
			tok := makeFullJWT("local@example.test", "test-workspace", "test-user", exp)
			bundle := vault.TokenBundle{AccessToken: tok, IDToken: tok, RefreshToken: "synthetic-local", ChatGPTAccountID: "test-workspace"}
			id, _, _, err := db.UpsertAccount(store.AccountUpsertInput{Email: "local@example.test", DispatchMode: store.GrantLease, ChatGPTAccountID: "test-workspace", ChatGPTUserID: "test-user", ATExpiresAt: exp, Bundle: bundle})
			check(err)
			g, _, err := db.CreateLeaseGrant(id, device, "", 600, 1, bundle, exp, "platform")
			check(err)
			call("connect", `{"grantId":"`+g.ID+`"}`)
			wait("existing local lease", func(s agent.LocalSnapshot) bool {
				active, err := db.GetActiveGrantForDevice(device)
				return err == nil && active != nil && active.LastAckGeneration > 0 && s.ActiveAccount.Source == "cloud" && h.IsOnline(device)
			})
			offline := scenario == "restart" || scenario == "timeout"
			if offline {
				check(core.ShutdownLocal(t.Context()))
			}
			post := cleanupAdmin(t, ts)
			switch scenario {
			case "missed-notice":
				// Simulate a crash after commit, before any hub notification.
				p, err := db.PreviewAccountDeletion(id)
				check(err)
				no := false
				_, err = db.ConfirmAccountDeletion(id, "platform", store.DeletionInput{ImpactVersion: p.ImpactVersion, RevokeUpstream: &no})
				check(err)
			case "force":
				post("/api/grants/"+g.ID+"/release", `{"force":true}`)
			case "lost":
				post("/api/accounts/"+id+"/mark-lost", `{}`)
			case "timeout":
				offset.Store(int64(3 * time.Hour))
				check(coord.ExpireGrants())
			default:
				p, err := db.PreviewAccountDeletion(id)
				check(err)
				post("/api/accounts/"+id+"/deletion", `{"impactVersion":"`+p.ImpactVersion+`","revokeUpstream":false}`)
				if offline {
					offset.Store(int64(45 * 24 * time.Hour))
					check(coord.ExpireGrants())
				}
			}
			if active, err := db.GetActiveGrantForDevice(device); err != nil || active != nil {
				t.Fatal("closed lease still occupies a device slot", err)
			}
			if offline {
				offset.Store(0)
				start()
			}
			wait("cleanup acknowledgement", func(s agent.LocalSnapshot) bool {
				receipt, err := db.LeaseReturnReceipt(device, g.ID, 0)
				return err == nil && receipt.Status == "returned" && s.Lifecycle.PendingReturn == nil && s.ConnectionState == "disconnected"
			})
			for _, path := range []string{filepath.Join(home, "auth.json"), filepath.Join(dir, "offline-park.json")} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatal("managed data still present", filepath.Base(path), err)
				}
			}
			call("logout", "")
		})
	}
}

func cleanupAdmin(t *testing.T, ts *httptest.Server) func(string, string) {
	t.Helper()
	client := ts.Client()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client.Jar = jar
	post := func(path, body string) {
		t.Helper()
		resp, err := client.Post(ts.URL+path, "application/json", bytes.NewBufferString(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s: %d", path, resp.StatusCode)
		}
	}
	post("/api/auth/login", `{"key":"admin-fixture-12345678901234567"}`)
	return post
}
