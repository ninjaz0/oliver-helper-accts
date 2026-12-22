package agent

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/ninjaz0/oliver-helper-accts/internal/egress"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// fakeGateway is a minimal agent gateway: password login, read-only state,
// logout and stop. Any other request (allocation, streams) is recorded.
type fakeGateway struct {
	*httptest.Server
	mu     sync.Mutex
	paths  []string
	states atomic.Int32
	grants []store.DeviceGrantView
	stream http.HandlerFunc
}

func newFakeGateway(t *testing.T, grants []store.DeviceGrantView, stream http.HandlerFunc) *fakeGateway {
	g := &fakeGateway{grants: grants, stream: stream}
	g.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == egress.SessionPath {
			w.WriteHeader(404) // like a server without it; egress_test.go covers the rest
			return
		}
		g.mu.Lock()
		g.paths = append(g.paths, r.Method+" "+r.URL.Path)
		g.mu.Unlock()
		switch r.Method + " " + r.URL.Path {
		case "POST /agent/v1/login":
			json.NewEncoder(w).Encode(map[string]any{"deviceId": "dev", "tenantId": "ten", "tenantName": "Nevas", "username": "oliver", "token": "tok"})
		case "GET /agent/v1/state":
			g.states.Add(1)
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
				w.WriteHeader(401)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"deviceId": "dev", "tenantName": "Nevas", "grants": append([]store.DeviceGrantView{}, g.grants...), "tenantAccessMode": "pool_free"})
		case "POST /agent/v1/logout", "POST /agent/v1/stop":
			json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case "GET /agent/v2/stream":
			if g.stream != nil {
				g.stream(w, r)
				return
			}
			w.WriteHeader(503)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(g.Close)
	return g
}

func (g *fakeGateway) seen(prefix string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, p := range g.paths {
		if strings.HasPrefix(p, prefix) {
			n++
		}
	}
	return n
}

func useGateway(t *testing.T, c *Core, url string) {
	t.Helper()
	c.cfg.ServerURL = url
	c.cfg.InsecureLocal = true
	saveFixture(t, c.configPath(), c.cfg)
}

func checkNotHosting(t *testing.T, step string, s LocalSnapshot) {
	t.Helper()
	v := s.View
	if !s.Enrolled || s.ConnectionState != "disconnected" || s.LastError != "" {
		t.Fatalf("%s: enrolled=%v state=%q err=%q", step, s.Enrolled, s.ConnectionState, s.LastError)
	}
	if v.StatusText != "未托管" || v.PillTone != "idle" {
		t.Fatalf("%s: status %q tone %q", step, v.StatusText, v.PillTone)
	}
	if len(v.PrimaryActions) != 1 || v.PrimaryActions[0].ID != "connect" || v.PrimaryActions[0].Label != "开启托管" {
		t.Fatalf("%s: actions %+v", step, v.PrimaryActions)
	}
	if v.Lifecycle.StopProgress != "" || v.Lifecycle.StopProgressText != "" {
		t.Fatalf("%s: stale stop card %q", step, v.Lifecycle.StopProgressText)
	}
	if ids := noticeIDs(v.Notices); slices.Contains(ids, "offline") || slices.Contains(ids, "last_error") {
		t.Fatalf("%s: notices %v", step, ids)
	}
	if len(s.CloudGrants) != 1 || len(v.SwitcherItems) != 1 {
		t.Fatalf("%s: cloud accounts %+v", step, s.CloudGrants)
	}
}

// The v0.2.1 report: after stop → logout → login the window still said
// 「未登录」, kept 「✓ 已停止托管」, offered 「同步」 and listed no accounts.
func TestLogoutLoginRestoresNotHostingState(t *testing.T) {
	c, _ := newTestCore(t)
	gw := newFakeGateway(t, []store.DeviceGrantView{{ID: "g1", AccountID: "a1", Email: "a@example.com", Kind: "share", Status: "standby"}}, nil)
	useGateway(t, c, gw.URL)
	startCore(t, c)
	login := `{"username":"oliver","password":"secret-password"}`

	checkNotHosting(t, "first login", lifeCall(t, c, "login", login).(LocalSnapshot))

	// The macOS/Windows shells stop hosting before logout.
	r := lifeCall(t, c, "stop_hosting", `{"opId":"stop-1"}`).(StopResult)
	if !r.LocalCleaned || !r.CloudReturned || r.Snapshot.View.Lifecycle.StopProgress != "done" {
		t.Fatalf("stop %+v", r)
	}
	out := lifeCall(t, c, "logout", "").(LocalSnapshot)
	if out.Enrolled || out.ConnectionState != "unenrolled" || out.View.StatusText != "未登录" || out.View.Lifecycle.StopProgress != "" {
		t.Fatalf("logout: %+v / %+v", out.View.StatusText, out.View.Lifecycle)
	}
	raw, err := os.ReadFile(filepath.Join(c.stateDir, "lifecycle.json"))
	if err != nil || strings.Contains(string(raw), "stop-1") || strings.Contains(string(raw), `"receipt"`) {
		t.Fatalf("stop receipt survived logout: %s %v", raw, err)
	}

	before := gw.states.Load()
	s := lifeCall(t, c, "login", login).(LocalSnapshot)
	checkNotHosting(t, "second login", s)
	if gw.states.Load() <= before {
		t.Fatal("login did not load the cloud account list")
	}
	if s.Lifecycle.Intent != "stopped" || c.Snapshot().View.StatusText != "未托管" {
		t.Fatal("login started hosting")
	}
	// Login and the read-only refresh never allocate or open a stream.
	if n := gw.seen("GET /agent/v2/stream") + gw.seen("POST /agent/v1/allocate"); n != 0 {
		t.Fatalf("login allocated: %v", gw.paths)
	}
}

func TestRunEnrolledStoppedLoadsCloudAccounts(t *testing.T) {
	c, _ := newTestCore(t)
	gw := newFakeGateway(t, []store.DeviceGrantView{{ID: "g1", AccountID: "a1", Kind: "share", Status: "standby"}}, nil)
	configureLife(t, c, gw.URL)
	if c.connectionState != "unenrolled" {
		t.Fatalf("fixture: %q", c.connectionState)
	}
	startCore(t, c)
	lifeWait(t, func() bool { return len(c.Snapshot().CloudGrants) == 1 })
	s := c.Snapshot()
	if s.ConnectionState != "disconnected" || s.View.StatusText != "未托管" || s.Lifecycle.Intent != "stopped" {
		t.Fatalf("state %q status %q intent %q", s.ConnectionState, s.View.StatusText, s.Lifecycle.Intent)
	}
	if gw.seen("GET /agent/v2/stream") != 0 {
		t.Fatal("opening the UI started hosting")
	}
}

// pool_free (or nothing assignable): 「开启托管」 without a chosen account must
// end with a clear message and a refreshed list, not a generic verdict.
func TestInteractiveStartWithoutAssignableAccount(t *testing.T) {
	c, _ := newTestCore(t)
	var allocates, dials atomic.Int32
	var bearer atomic.Bool
	stream := func(w http.ResponseWriter, r *http.Request) {
		dials.Add(1)
		bearer.Store(r.Header.Get("Authorization") == "Bearer fixture")
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()
		for {
			var q hub.AgentMessage
			if wsjson.Read(ctx, conn, &q) != nil {
				return
			}
			if q.Type == "allocate" {
				allocates.Add(1)
			}
			if q.Type != "verify" && q.Type != "allocate" || q.Type == "verify" && q.Intent != "interactive" {
				t.Errorf("unexpected %+v", q)
				return
			}
			wsjson.Write(ctx, conn, map[string]any{"type": "verify_result", "decision": "none", "reqId": q.ReqID, "deviceId": "dev", "tenantId": "ten",
				"deviceSeq": 1, "generation": 0, "endsAt": "", "serverTime": time.Now().UTC().Format(time.RFC3339)})
		}
	}
	gw := newFakeGateway(t, nil, stream)
	configureLife(t, c, gw.URL)
	startCore(t, c)
	lifeWait(t, func() bool { return gw.states.Load() >= 1 })
	lifeCall(t, c, "set_hosting_intent", `{"intent":"session"}`)
	before := gw.states.Load()
	lifeCall(t, c, "connect", "")
	lifeWait(t, func() bool { return c.Snapshot().LastError != "" })
	s := c.Snapshot()
	if s.LastError != errNoGrant.Error() || s.ConnectionState != "disconnected" {
		t.Fatalf("error %q state %q", s.LastError, s.ConnectionState)
	}
	if s.View.StatusText != "未托管" || len(s.View.Notices) == 0 || s.View.Notices[0].ID != "last_error" || s.View.Notices[0].Text != errNoGrant.Error() {
		t.Fatalf("view %q %+v", s.View.StatusText, s.View.Notices)
	}
	lifeWait(t, func() bool { return gw.states.Load() > before })
	time.Sleep(300 * time.Millisecond)
	if allocates.Load() != 1 || dials.Load() != 1 {
		t.Fatalf("retried without a choice: allocates=%d dials=%d", allocates.Load(), dials.Load())
	}
	if !bearer.Load() {
		t.Fatal("stream dial without device token")
	}
	if _, err := os.Stat(filepath.Join(c.cfg.CodexHomes[0], "auth.json")); !os.IsNotExist(err) {
		t.Fatal("wrote a login without an account")
	}
}

func TestStartRechecksDisplayedGrantWithoutChoosingAnother(t *testing.T) {
	for _, tc := range []struct {
		name   string
		grants []store.DeviceGrantView
	}{
		{"revoked", nil},
		{"replaced", []store.DeviceGrantView{{ID: "new", Kind: "share", Status: "standby"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, home := newTestCore(t)
			gw := newFakeGateway(t, tc.grants, nil)
			configureLife(t, c, gw.URL)
			startCore(t, c)
			lifeCall(t, c, "set_hosting_intent", `{"intent":"session"}`)
			_, err := c.Call(t.Context(), "connect", json.RawMessage(`{"grantId":"old"}`))
			if err == nil || err.Error() != "目标云端账号不可用或已失效" {
				t.Fatal("stale start accepted", err)
			}
			s := c.Snapshot()
			if !slices.Equal(s.CloudGrants, tc.grants) || s.ConnectionState != "disconnected" || gw.seen("GET /agent/v2/stream") != 0 {
				t.Fatal("stale start did not resync safely", s.CloudGrants, s.ConnectionState)
			}
			if _, err := os.Stat(filepath.Join(home, "auth.json")); !os.IsNotExist(err) {
				t.Fatal("stale start changed the login")
			}
		})
	}
}

// Clicking this device's own active exclusive account in the cloud list is a
// valid choice; leases in any other state stay rejected.
func TestSwitchAccountAcceptsOwnActiveLease(t *testing.T) {
	c, _ := newTestCore(t)
	gw := newFakeGateway(t, []store.DeviceGrantView{
		{ID: "mine", AccountID: "a1", Kind: "lease", Status: "active"},
		{ID: "leaving", AccountID: "a2", Kind: "lease", Status: "returning"},
	}, nil)
	configureLife(t, c, gw.URL)
	startCore(t, c)
	lifeCall(t, c, "set_hosting_intent", `{"intent":"session"}`)
	if _, err := c.Call(t.Context(), "switch_account", json.RawMessage(`{"source":"cloud","id":"leaving"}`)); err == nil || err.Error() != "目标云端账号不可用或已失效" {
		t.Fatalf("returning lease accepted: %v", err)
	}
	if _, err := c.Call(t.Context(), "switch_account", json.RawMessage(`{"source":"cloud","id":"mine"}`)); err != nil {
		t.Fatalf("own active lease rejected: %v", err)
	}
	lifeWait(t, func() bool { return gw.seen("GET /agent/v2/stream") > 0 })
}

func TestSwitchRejectedPublishesUpdatedCloudList(t *testing.T) {
	c, _ := newTestCore(t)
	gw := newFakeGateway(t, []store.DeviceGrantView{{ID: "new", Kind: "share", Status: "standby"}}, nil)
	configureLife(t, c, gw.URL)
	c.cloudGrants = []store.DeviceGrantView{{ID: "old", Kind: "share", Status: "active"}}
	c.daemon.state = LocalState{GrantID: "old", Mode: "share", OfflineWiped: true}
	updates := make(chan LocalSnapshot, 1)
	defer c.Subscribe(func(event string, data any) {
		if event == "snapshot" {
			updates <- data.(LocalSnapshot)
		}
	})()
	if _, err := c.switchAccount(t.Context(), json.RawMessage(`{"source":"cloud","id":"old"}`)); err == nil || err.Error() != "目标云端账号不可用或已失效" {
		t.Fatal("missing grant accepted", err)
	}
	select {
	case s := <-updates:
		if len(s.View.SwitcherItems) != 1 || s.View.SwitcherItems[0].TargetID != "new" || s.Grant.GrantID != "old" || !s.OfflineWiped {
			t.Fatal("incorrect selectable grants or discarded local recovery record", s.View.SwitcherItems)
		}
	case <-time.After(time.Second):
		t.Fatal("failed switch did not update the UI")
	}
	if gw.seen("") != 1 || gw.states.Load() != 1 {
		t.Fatal("failed switch should only query the device list")
	}
}

func TestRetiredGrantCannotReappearFromOlderRefresh(t *testing.T) {
	c, _ := newTestCore(t)
	started, release := make(chan struct{}), make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write([]byte(`{"deviceId":"dev","grants":[{"id":"old","kind":"share","status":"active"}]}`))
	}))
	defer ts.Close()
	configureLife(t, c, ts.URL)
	c.cloudGrants = []store.DeviceGrantView{{ID: "old", Kind: "share", Status: "active"}, {ID: "keep", Kind: "share", Status: "standby"}}
	done := make(chan error, 1)
	go func() {
		_, err := c.refreshCloudGrants(t.Context())
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("list request never started")
	}
	c.retireCloudGrant(t.Context(), c.daemon, "old")
	c.retireCloudGrant(t.Context(), &Daemon{}, "keep")
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	s := c.Snapshot()
	if len(s.CloudGrants) != 1 || s.CloudGrants[0].ID != "keep" || len(s.View.SwitcherItems) != 1 || s.View.SwitcherItems[0].TargetID != "keep" {
		t.Fatal("stale refresh or old stream changed the current grants", s.CloudGrants)
	}
}

func TestInspectCloudWithoutHosting(t *testing.T) {
	c, home := newTestCore(t)
	gw := newFakeGateway(t, []store.DeviceGrantView{{ID: "g", Email: "u@example.test", Kind: "share", Status: "standby"}}, nil)
	configureLife(t, c, gw.URL)
	before, err := os.ReadFile(c.configPath())
	if err != nil {
		t.Fatal(err)
	}
	local := InspectLocal(c.stateDir, "", []string{home})
	if !local.Enrolled || gw.states.Load() != 0 {
		t.Fatal("offline inspection accessed network or lost enrollment")
	}
	s := InspectCloud(t.Context(), c.stateDir, "", []string{home})
	if !s.Enrolled || len(s.CloudGrants) != 1 || s.CloudGrants[0].ID != "g" || s.View.StatusText != "未托管" || s.CloudListHint != "" {
		t.Fatalf("cold inspection: %q %q grants=%d", s.View.StatusText, s.CloudListHint, len(s.CloudGrants))
	}
	after, err := os.ReadFile(c.configPath())
	if err != nil || string(after) != string(before) || gw.seen("") != 1 || gw.states.Load() != 1 {
		t.Fatal("inspection changed state or started a stream", err)
	}
	wantAbsent(t, filepath.Join(home, "auth.json"))
	wantAbsent(t, filepath.Join(c.stateDir, "lifecycle.json"))
}

func TestInspectCloudWithoutDeviceID(t *testing.T) {
	c, home := newTestCore(t)
	gw := newFakeGateway(t, nil, nil)
	configureLife(t, c, gw.URL)
	c.cfg.DeviceID = ""
	if err := c.saveConfigLocked(); err != nil {
		t.Fatal(err)
	}
	s := InspectCloud(t.Context(), c.stateDir, "", []string{home})
	if !strings.Contains(s.CloudListHint, "重新登录") || gw.states.Load() != 0 {
		t.Fatal("missing device ID must prompt re-login before accessing state", s.CloudListHint)
	}
}

func TestIdleRevocationClearsAccountsOnAuthenticationFailure(t *testing.T) {
	c, _ := newTestCore(t)
	var status atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if code := status.Load(); code != 0 {
			w.WriteHeader(int(code))
			return
		}
		w.Write([]byte(`{"grants":[{"id":"gr1","accountLabel":"cloud-alice"}],"deviceId":"dev","canRequestSwap":true}`))
	}))
	defer srv.Close()
	configureLife(t, c, srv.URL)
	if _, err := c.refreshCloudGrants(t.Context()); err != nil || len(c.cloudGrants) != 1 {
		t.Fatal("initial grants", err, c.cloudGrants)
	}
	status.Store(http.StatusServiceUnavailable)
	if _, err := c.refreshCloudGrants(t.Context()); err == nil || len(c.cloudGrants) != 1 {
		t.Fatal("transient outage removed the cached account")
	}
	for _, code := range []int32{http.StatusUnauthorized, http.StatusForbidden} {
		status.Store(code)
		if changed, err := c.refreshCloudGrants(t.Context()); !changed || err == nil || len(c.cloudGrants) != 0 || c.connectionState != "login_required" || c.swapState.CanRequestSwap {
			t.Fatal("stale device after revocation", c.cloudGrants, c.connectionState, err)
		}
		snap := InspectCloud(t.Context(), c.stateDir, "", c.cfg.CodexHomes)
		if snap.ConnectionState != "login_required" || len(snap.View.PrimaryActions) != 1 || snap.View.PrimaryActions[0].ID != "login" {
			t.Fatal("inspection should offer re-login", snap.ConnectionState, snap.View.PrimaryActions)
		}
		status.Store(0)
		if changed, err := c.refreshCloudGrants(t.Context()); !changed || err != nil || c.connectionState != "disconnected" || len(c.cloudGrants) != 1 {
			t.Fatal("valid response did not recover", c.connectionState, err)
		}
	}
}
