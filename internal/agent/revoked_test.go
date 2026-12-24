package agent_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

// hostedComputer is a computer that hosts an account of a real server.
type hostedComputer struct {
	t              *testing.T
	db             *store.Store
	sched          *scheduler.Coordinator
	core           *agent.Core
	home, dir      string
	account, grant string
	status         atomic.Int32 // what every request gets instead of an answer
	personal       string
	url, ca        string // of the server
}

// Tests with a server of their own may run beside each other, but a Core takes
// the address of its server from the environment when it is made.
var hostedEnv sync.Mutex

// besideEachOther lets the subtests of t run in parallel with hostingBeside. The
// environment is as before once all of them have ended.
func besideEachOther(t *testing.T) {
	t.Helper()
	t.Setenv("OLIVER_ACCTS_SERVER_URL", "https://127.0.0.1:1")
	t.Setenv("OLIVER_ACCTS_CA", "")
	// All of them write under one lock, and would wait for each other there.
	t.Cleanup(agent.SaveWait(5 * time.Millisecond))
}

func (h *hostedComputer) check(err error) {
	h.t.Helper()
	if err != nil {
		h.t.Fatal(err)
	}
}

func (h *hostedComputer) call(method, body string) (any, error) {
	return h.core.Call(h.t.Context(), method, json.RawMessage(body))
}

func (h *hostedComputer) must(method, body string) any {
	h.t.Helper()
	v, err := h.call(method, body)
	if err != nil {
		h.t.Fatalf("%s: %v", method, err)
	}
	return v
}

func (h *hostedComputer) wait(what string, ok func(agent.LocalSnapshot) bool) {
	h.t.Helper()
	for until := time.Now().Add(20 * time.Second); !ok(h.core.Snapshot()); time.Sleep(15 * time.Millisecond) {
		if time.Now().After(until) {
			s := h.core.Snapshot()
			h.t.Fatalf("%s: %s %q, pending %+v, conflicts %v", what, s.ConnectionState, s.LastError, s.Lifecycle.PendingReturn, s.Lifecycle.Conflicts)
		}
		h.core.TriggerGrantsRefresh()
	}
}

func (h *hostedComputer) start() {
	h.t.Helper()
	hostedEnv.Lock()
	h.check(os.Setenv("OLIVER_ACCTS_SERVER_URL", h.url))
	h.check(os.Setenv("OLIVER_ACCTS_CA", h.ca))
	core, err := agent.NewCore(h.dir, []string{h.home})
	hostedEnv.Unlock()
	h.check(err)
	core.HostMode = "background"
	core.DesktopRunning = func() bool { return false }
	core.KeptReturnInterval = 20 * time.Millisecond
	h.core = core
	go func() { _ = core.Run(h.t.Context()) }()
	ctx, cancel := context.WithTimeout(h.t.Context(), 20*time.Second)
	defer cancel()
	h.check(core.WaitReady(ctx))
	h.t.Cleanup(func() { core.ShutdownLocal(context.Background()) })
}

func (h *hostedComputer) auth() string {
	raw, _ := os.ReadFile(filepath.Join(h.home, "auth.json"))
	return string(raw)
}

func hosting(t *testing.T, kind string) *hostedComputer {
	t.Helper()
	t.Setenv("OLIVER_ACCTS_SERVER_URL", "https://127.0.0.1:1")
	t.Setenv("OLIVER_ACCTS_CA", "")
	return hostingBeside(t, kind)
}

func hostingBeside(t *testing.T, kind string) *hostedComputer {
	t.Helper()
	h := &hostedComputer{t: t, home: t.TempDir(), dir: t.TempDir(), personal: `{"OPENAI_API_KEY":"mine"}`}
	key := make([]byte, 32)
	rand.Read(key)
	v, err := vault.New(key)
	h.check(err)
	path := filepath.Join(t.TempDir(), "gateway.db")
	h.db, err = store.Open(path, v)
	h.check(err)
	t.Cleanup(func() { h.db.Close() })
	oa := oauth.NewClient()
	t.Cleanup(oa.CloseIdleConnections)
	hb := hub.New()
	h.sched = scheduler.New(h.db, oa, hb, scheduler.DefaultConfig())
	srv := server.New(h.db, oa, h.sched, hb, server.Config{AdminKey: "admin-fixture-12345678901234567"})
	inner := srv.Handler()
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s := h.status.Load(); s != 0 {
			w.WriteHeader(int(s))
			return
		}
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Wait)
	t.Cleanup(ts.Close)
	t.Cleanup(srv.Shutdown)
	h.url, h.ca = ts.URL, writeCertPEM(t, ts)
	for _, name := range []string{"one", "two"} {
		addUser(t, path, name, "password-fixture-1", store.UserKindPool)
	}
	h.check(os.WriteFile(filepath.Join(h.home, "auth.json"), []byte(h.personal), 0600))
	h.start()
	h.must("login", `{"username":"one","password":"password-fixture-1"}`)
	device := h.core.Snapshot().Config.DeviceID
	h.must("set_hosting_intent", `{"intent":"auto"}`)
	exp := time.Now().Add(time.Hour).Unix()
	tok := makeFullJWT("local@example.test", "test-workspace", "test-user", exp)
	bundle := vault.TokenBundle{AccessToken: tok, IDToken: tok, RefreshToken: "leased-rt", ChatGPTAccountID: "test-workspace"}
	h.account, _, _, err = h.db.UpsertAccount(store.AccountUpsertInput{Email: "local@example.test", DispatchMode: kind, ChatGPTAccountID: "test-workspace", ChatGPTUserID: "test-user", ATExpiresAt: exp, Bundle: bundle})
	h.check(err)
	var g store.Grant
	if kind == store.GrantLease {
		g, _, err = h.db.CreateLeaseGrant(h.account, device, "", 600, 1, bundle, exp, "platform")
	} else {
		g, _, err = h.db.CreateShareGrant(h.account, device, "", 60, "platform")
	}
	h.check(err)
	h.grant = g.ID
	h.must("connect", `{"grantId":"`+g.ID+`"}`)
	h.wait("not hosted", func(s agent.LocalSnapshot) bool {
		return s.ActiveAccount.Source == "cloud" && s.ConnectionState == "online"
	})
	return h
}

// left brings the computer to one of the ways to go when its server is away.
func (h *hostedComputer) left(when string) (login string) {
	h.t.Helper()
	switch when {
	case "return pending":
		h.status.Store(http.StatusServiceUnavailable)
		h.must("stop_hosting", `{}`)
	case "signed in over it":
		h.status.Store(http.StatusServiceUnavailable)
		h.personal = `{"OPENAI_API_KEY":"new"}`
		h.check(os.WriteFile(filepath.Join(h.home, "auth.json"), []byte(h.personal), 0600))
		h.wait("nobody noticed", func(s agent.LocalSnapshot) bool {
			_, _ = h.call("resolve_conflict", `{"action":"recheck"}`)
			return len(s.Lifecycle.Conflicts) == 0 && s.ActiveAccount.Source != "cloud"
		})
	}
	return h.personal
}

func (h *hostedComputer) pending() bool { return h.core.Snapshot().Lifecycle.PendingReturn != nil }

func (h *hostedComputer) revoke() {
	h.t.Helper()
	_, err := h.db.RevokeDevice(h.core.Snapshot().Config.DeviceID, "", "", "platform")
	h.check(err)
	h.status.Store(0)
}

func TestSignInAfterRevocation(t *testing.T) {
	besideEachOther(t)
	for _, kind := range []string{store.GrantShare, store.GrantLease} {
		for _, when := range []string{"while hosted", "return pending", "signed in over it"} {
			for _, then := range []string{"one", "two", "logout", "logout_if_match", "restart"} {
				t.Run(kind+"/"+when+"/"+then, func(t *testing.T) {
					t.Parallel()
					h := hostingBeside(t, kind)
					mine := h.left(when)
					if pending := kind == store.GrantLease || when == "return pending"; when != "while hosted" && h.pending() != pending {
						t.Fatal("pending", h.pending())
					}
					if then == "restart" {
						h.core.ShutdownLocal(context.Background())
					}
					h.revoke()
					user := "one"
					switch then {
					case "restart":
						h.start()
					case "two":
						user = then
					case "logout":
						h.must(then, "")
					case "logout_if_match":
						h.wait("cannot sign out", func(s agent.LocalSnapshot) bool {
							_, err := h.call(then, `{"expectedVersion":"`+s.Version+`"}`)
							return err == nil
						})
					}
					if when == "return pending" && then != "logout" {
						h.wait("nobody noticed without a click", func(s agent.LocalSnapshot) bool { return !h.pending() })
					}
					h.must("login", `{"username":"`+user+`","password":"password-fixture-1"}`)
					if h.pending() || h.auth() != mine {
						t.Fatal(h.pending(), h.auth())
					}
					kept, err := os.ReadFile(filepath.Join(h.dir, "offline-park.revoked.json"))
					if lease := kind == store.GrantLease && when != "signed in over it"; lease != strings.Contains(string(kept), "leased-rt") {
						t.Fatal("last token", err)
					}
					if _, err := os.Stat(filepath.Join(h.dir, "offline-park.json")); !os.IsNotExist(err) {
						t.Fatal("still takes the lease for its own", err)
					}

					// It hosts again, and gives the own login back again.
					bundle := vault.TokenBundle{AccessToken: makeFullJWT("next@example.test", "next-workspace", "next-user", time.Now().Add(time.Hour).Unix()), RefreshToken: "next-rt", ChatGPTAccountID: "next-workspace"}
					next, _, _, err := h.db.UpsertAccount(store.AccountUpsertInput{Email: "next@example.test", ChatGPTAccountID: "next-workspace", ChatGPTUserID: "next-user", ATExpiresAt: time.Now().Add(time.Hour).Unix(), Bundle: bundle})
					h.check(err)
					g, _, err := h.db.CreateShareGrant(next, h.core.Snapshot().Config.DeviceID, "", 60, "platform")
					h.check(err)
					h.must("set_hosting_intent", `{"intent":"auto"}`)
					h.must("connect", `{"grantId":"`+g.ID+`"}`)
					h.wait("not hosted again", func(s agent.LocalSnapshot) bool { return s.ActiveAccount.Source == "cloud" && s.Grant.GrantID == g.ID })
					h.must("stop_hosting", `{}`)
					if h.auth() != mine {
						t.Fatal("own login", h.auth())
					}
				})
			}
		}
	}
}

// Anything else than the clear answer of the server changes nothing.
func TestUnclearAnswerIsNoRevocation(t *testing.T) {
	h := hosting(t, store.GrantLease)
	h.left("return pending")
	for _, status := range []int32{400, 401, 403, 404, 407, 409, 426, 500, 502, 503, 504} {
		h.status.Store(status) // from something in between, without the words of the server
		_, err := h.call("login", `{"username":"one","password":"password-fixture-1"}`)
		if _, park := os.Stat(filepath.Join(h.dir, "offline-park.json")); err == nil || park != nil || !h.pending() || h.auth() != h.personal {
			t.Fatal(status, err, park, h.pending())
		}
	}
	h.status.Store(0)
	h.must("retry_pending_return", "")
	if h.pending() {
		t.Fatal("not returned")
	}
}

// The program ends at any write while it settles that, and starts again.
func TestRevocationEveryInterruption(t *testing.T) {
	last := false
	for n := 0; !last; n++ {
		h := hosting(t, store.GrantLease)
		h.left("return pending")
		h.core.ShutdownLocal(context.Background())
		h.start()
		var writes atomic.Int32
		agent.RefusesWrites(h.core, func(string) error {
			if int(writes.Add(1)) > n {
				return errors.New("ended")
			}
			return nil
		})
		h.revoke()
		_, _ = h.call("login", `{"username":"one","password":"password-fixture-1"}`)
		last = int(writes.Load()) <= n
		if last {
			if n < 3 {
				t.Fatal("nothing was interrupted", n)
			}
			break
		}
		h.core.ShutdownLocal(context.Background())
		h.start()
		h.must("login", `{"username":"one","password":"password-fixture-1"}`)
		kept, _ := os.ReadFile(filepath.Join(h.dir, "offline-park.revoked.json"))
		if h.pending() || h.auth() != h.personal || !strings.Contains(string(kept), "leased-rt") {
			t.Fatal(n, h.pending(), h.auth(), len(kept))
		}
	}
}

func TestDisabledTenantKeepsPendingReturn(t *testing.T) {
	h := hosting(t, store.GrantLease)
	h.left("return pending")
	h.check(h.db.UpdateTenant(h.core.Snapshot().Config.TenantID, store.TenantInput{Name: "one", Username: "one", Status: "disabled", MaxDevices: 3, Mode: &store.TenantModeConfig{AccessMode: store.AccessPoolFree}}, "platform"))
	h.status.Store(0)
	_, _ = h.call("login", `{"username":"one","password":"password-fixture-1"}`)
	if _, err := os.Stat(filepath.Join(h.dir, "offline-park.json")); err != nil || !h.pending() || h.auth() != h.personal {
		t.Fatal("disabled user mistaken for a revoked device")
	}
}
