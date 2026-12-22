package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

type mockDesktopController struct {
	mu       sync.Mutex
	running  []agent.DesktopApp
	stopErr  error
	launchEr error
	events   []string // records "stop", "relaunch", or custom test markers
	stops    int
	launches int
}

func (m *mockDesktopController) StopRunning(bool) ([]agent.DesktopApp, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stops++
	m.events = append(m.events, "stop")
	if len(m.running) == 0 {
		return nil, m.stopErr
	}
	return append([]agent.DesktopApp(nil), m.running...), m.stopErr
}

func (m *mockDesktopController) Relaunch(apps []agent.DesktopApp) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.launches++
	m.events = append(m.events, "relaunch")
	return m.launchEr
}

func (m *mockDesktopController) counts() (stops, launches int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stops, m.launches
}

func (m *mockDesktopController) snapshotEvents() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.events...)
}

type fakeClock struct {
	mu       sync.Mutex
	t        time.Time
	observed chan struct{}
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{t: start.UTC()}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.observed != nil {
		close(c.observed)
		c.observed = nil
	}
	return c.t
}

// After disconnect only the watcher reads the clock. Wait for each step so
// a slow worker cannot merge ticks into a simulated sleep/wake jump.
func (c *fakeClock) advanceOffline(t *testing.T, daemon *agent.Daemon, step time.Duration) {
	t.Helper()
	observed := make(chan struct{})
	c.mu.Lock()
	c.t = c.t.Add(step)
	c.observed = observed
	c.mu.Unlock()
	select {
	case <-observed:
		_ = daemon.CurrentState() // serialize behind the entire watcher tick
	case <-time.After(5 * time.Second):
		t.Fatal("offline watcher did not observe the clock step")
	}
}

func watchDisconnect(d *agent.Daemon) func() bool {
	var disconnected atomic.Bool
	d.OnEvent = func(ev agent.DaemonEvent) {
		if ev.Kind == "connection" && ev.State == "reconnecting" {
			disconnected.Store(true)
		}
	}
	return disconnected.Load
}

func sharePush(grantID, accountID string, gen int64, accessTok string) hub.ServerMessage {
	return hub.ServerMessage{
		Type:             "token_push",
		GrantID:          grantID,
		AccountID:        accountID,
		Mode:             store.GrantShare,
		Status:           store.GrantStatusActive,
		Generation:       gen,
		Email:            accountID + "@example.com",
		PlanType:         "plus",
		ChatGPTAccountID: "cg-" + accountID,
		ChatGPTUserID:    "usr-" + accountID,
		IDToken:          identityToken("cg-"+accountID, "usr-"+accountID),
		AccessToken:      accessTok,
		RefreshToken:     "server-managed-refresh-token",
		ATExpiresAt:      time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339),
	}
}

func TestHeartbeatAckTimeoutAndEmptyGrantWipe(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "codex")
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(personalAuth), 0600); err != nil {
		t.Fatal(err)
	}

	var connCount atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/v1/stream" {
			w.WriteHeader(404)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		n := connCount.Add(1)
		_ = wsjson.Write(r.Context(), c, hub.ServerMessage{Type: "welcome", DeviceID: "dev_hb"})
		if n == 1 {
			// Push Mode A share on conn #1, then go completely silent on heartbeats so 8s (mocked 120ms) timeout trips.
			_ = wsjson.Write(r.Context(), c, sharePush("grt_hb", "acc_hb", 1, "at-1"))
			for {
				var m hub.AgentMessage
				if err := wsjson.Read(r.Context(), c, &m); err != nil {
					return
				}
			}
		}
		// Conn #2: answer heartbeat with empty grantId -> agent must immediately wipe Mode A auth.json!
		for {
			var m hub.AgentMessage
			if err := wsjson.Read(r.Context(), c, &m); err != nil {
				return
			}
			if m.Type == "heartbeat" {
				_ = wsjson.Write(r.Context(), c, hub.ServerMessage{
					Type:       "heartbeat_ack",
					ServerTime: time.Now().UTC().Format(time.RFC3339),
				})
			}
		}
	}))
	defer ts.Close()

	mockDesk := &mockDesktopController{running: []agent.DesktopApp{{Name: "ChatGPT", Path: "/Applications/ChatGPT.app"}}}
	d := agent.NewDaemon(ts.URL, ts.Client(), dir, []string{home})
	d.Desktop = agent.NewDesktopManager(mockDesk)
	d.Desktop.Debounce = 0
	d.WatchPeriod = 20 * time.Millisecond
	d.HeartbeatSec = 40 * time.Millisecond
	d.HeartbeatTimeout = 120 * time.Millisecond
	d.PullCheckSec = time.Hour

	run := startDaemon(t, d)
	defer run.stop(t)

	// Wait for conn #1 timeout -> reconnect to conn #2 -> heartbeat_ack{grantId:""} clears Mode A & restores personal auth.
	eventually(t, func() bool {
		return connCount.Load() >= 2 &&
			d.CurrentState().GrantID == "" &&
			string(readFile(t, filepath.Join(home, "auth.json"))) == personalAuth
	})

	stops, launches := mockDesk.counts()
	if stops < 2 || launches < 2 {
		t.Fatalf("expected desktop restart on initial takeover and empty-grant wipe, got stops=%d launches=%d", stops, launches)
	}
}

func TestModeAOfflineTimeoutWipeAndReconnectRecovery(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "codex")
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(personalAuth), 0600); err != nil {
		t.Fatal(err)
	}

	var allowConnect atomic.Bool
	allowConnect.Store(true)
	var dropFirst atomic.Pointer[context.CancelFunc]
	var pushGen atomic.Int64
	pushGen.Store(1)
	push := func() hub.ServerMessage {
		gen := pushGen.Load()
		return sharePush("grt_a", "acc_a", gen, "at-gen-"+strconv.FormatInt(gen, 10))
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/v1/stream" || !allowConnect.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		cctx, ccancel := context.WithCancel(r.Context())
		defer ccancel()
		dropFirst.Store(&ccancel)

		_ = wsjson.Write(cctx, c, hub.ServerMessage{Type: "welcome", DeviceID: "dev_a"})
		_ = wsjson.Write(cctx, c, push())
		for {
			var m hub.AgentMessage
			if err := wsjson.Read(cctx, c, &m); err != nil {
				return
			}
			if m.Type == "heartbeat" {
				_ = wsjson.Write(cctx, c, hub.ServerMessage{
					Type:       "heartbeat_ack",
					GrantID:    "grt_a",
					AccountID:  "acc_a",
					Mode:       store.GrantShare,
					Status:     store.GrantStatusActive,
					Generation: pushGen.Load(),
					ServerTime: time.Now().UTC().Format(time.RFC3339),
				})
			} else if m.Type == "pull_request" {
				_ = wsjson.Write(cctx, c, push())
			}
		}
	}))
	defer ts.Close()

	clk := newFakeClock(time.Date(2026, 12, 20, 4, 0, 0, 0, time.UTC))
	mockDesk := &mockDesktopController{running: []agent.DesktopApp{{Name: "ChatGPT", Path: "/Applications/ChatGPT.app"}}}
	d := agent.NewDaemon(ts.URL, ts.Client(), dir, []string{home})
	d.Now = clk.Now
	disconnected := watchDisconnect(d)
	d.Desktop = agent.NewDesktopManager(mockDesk)
	d.Desktop.Debounce = 0
	d.WatchPeriod = 20 * time.Millisecond
	d.HeartbeatSec = 40 * time.Millisecond
	d.HeartbeatTimeout = 5 * time.Second
	d.OfflineWipeAfter = 2 * time.Minute
	d.WakeGracePeriod = 15 * time.Second
	d.PullCheckSec = 25 * time.Millisecond

	run := startDaemon(t, d)
	defer run.stop(t)

	// 1. Wait until Mode A auth.json is active on disk.
	eventually(t, func() bool {
		return d.CurrentState().GrantID == "grt_a" && strings.Contains(string(readFile(t, filepath.Join(home, "auth.json"))), "at-gen-1")
	})

	// 2. Cut connection and advance clock in small steps (avoiding sleep-jump) past 2 minutes.
	allowConnect.Store(false)
	if fn := dropFirst.Load(); fn != nil {
		(*fn)()
	}
	eventually(t, disconnected)
	for range 15 {
		clk.advanceOffline(t, d, 10*time.Second)
	}

	// 3. Verify offline wipe restored personal auth, marked OfflineWiped=true, and fallback does NOT rewrite auth.json.
	eventually(t, func() bool {
		return d.CurrentState().OfflineWiped && string(readFile(t, filepath.Join(home, "auth.json"))) == personalAuth
	})
	clk.advanceOffline(t, d, time.Second)
	if got := string(readFile(t, filepath.Join(home, "auth.json"))); got != personalAuth {
		t.Fatalf("fallback rewrote auth.json during offline wipe: %s", got)
	}

	// 4. Reconnect -> Mode A automatically recovers and clears OfflineWiped.
	pushGen.Store(2)
	allowConnect.Store(true)
	eventually(t, func() bool {
		st := d.CurrentState()
		return !st.OfflineWiped && st.GrantID == "grt_a" && strings.Contains(string(readFile(t, filepath.Join(home, "auth.json"))), "at-gen-2")
	})

	stops, launches := mockDesk.counts()
	if stops < 3 || launches < 3 {
		t.Fatalf("expected 3 desktop restarts (takeover, offline wipe, reconnect recovery), got stops=%d launches=%d", stops, launches)
	}
}

func TestModeBOfflineParkProtectsRotatedRTOnReconnectActiveAndReturn(t *testing.T) {
	for _, tc := range []struct {
		name      string
		returning bool
	}{
		{name: "reconnect_active_restores_rotated_rt", returning: false},
		{name: "reconnect_returning_uploads_from_park_without_restoring_disk", returning: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			home := filepath.Join(dir, "codex")
			if err := os.MkdirAll(home, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(personalAuth), 0600); err != nil {
				t.Fatal(err)
			}

			var allowConnect atomic.Bool
			allowConnect.Store(true)
			var connNum atomic.Int32
			var dropConn atomic.Pointer[context.CancelFunc]
			var uploadedRT atomic.Value
			var returnAcked atomic.Bool

			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/agent/v1/stream" || !allowConnect.Load() {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				c, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer c.CloseNow()
				cctx, ccancel := context.WithCancel(r.Context())
				defer ccancel()
				dropConn.Store(&ccancel)
				n := connNum.Add(1)
				_ = wsjson.Write(cctx, c, hub.ServerMessage{Type: "welcome", DeviceID: "dev_b"})

				if n == 1 {
					_ = wsjson.Write(cctx, c, leasePush())
					for {
						var m hub.AgentMessage
						if err := wsjson.Read(cctx, c, &m); err != nil {
							return
						}
						if m.Type == "heartbeat" {
							_ = wsjson.Write(cctx, c, hub.ServerMessage{
								Type: "heartbeat_ack", GrantID: "lease", AccountID: "acc", Mode: store.GrantLease,
								Status: store.GrantStatusActive, Generation: 7, ServerTime: time.Now().UTC().Format(time.RFC3339),
							})
						}
					}
				}

				// Reconnect (#2): either still active (grant_state) or returning (lease_return).
				if tc.returning {
					_ = wsjson.Write(cctx, c, hub.ServerMessage{
						Type: "lease_return", GrantID: "lease", AccountID: "acc", Mode: store.GrantLease,
						Status: store.GrantStatusReturning, Generation: 7,
					})
				} else {
					_ = wsjson.Write(cctx, c, hub.ServerMessage{
						Type: "grant_state", GrantID: "lease", AccountID: "acc", Mode: store.GrantLease,
						Status: store.GrantStatusActive, Generation: 7, RequestUpload: true,
					})
				}
				for {
					var m hub.AgentMessage
					if err := wsjson.Read(cctx, c, &m); err != nil {
						return
					}
					switch m.Type {
					case "heartbeat":
						st := store.GrantStatusActive
						if tc.returning {
							st = store.GrantStatusReturning
						}
						_ = wsjson.Write(cctx, c, hub.ServerMessage{
							Type: "heartbeat_ack", GrantID: "lease", AccountID: "acc", Mode: store.GrantLease,
							Status: st, Generation: 7, ServerTime: time.Now().UTC().Format(time.RFC3339),
						})
					case "rt_upload":
						uploadedRT.Store(m.RefreshToken)
						_ = wsjson.Write(cctx, c, hub.ServerMessage{
							Type: "upload_ack", OK: true, GrantID: m.GrantID, AccountID: m.AccountID, Generation: m.Generation,
						})
					case "return_upload":
						uploadedRT.Store(m.RefreshToken)
						_ = wsjson.Write(cctx, c, hub.ServerMessage{
							Type: "return_uploaded", OK: true, GrantID: m.GrantID, AccountID: m.AccountID, Generation: m.Generation,
						})
					case "return_ack":
						if m.Wiped {
							returnAcked.Store(true)
						}
					}
				}
			}))
			defer ts.Close()

			clk := newFakeClock(time.Date(2026, 12, 20, 4, 0, 0, 0, time.UTC))
			mockDesk := &mockDesktopController{running: []agent.DesktopApp{{Name: "Codex", Path: "/Applications/Codex.app"}}}
			d := agent.NewDaemon(ts.URL, ts.Client(), dir, []string{home})
			d.Now = clk.Now
			disconnected := watchDisconnect(d)
			d.Desktop = agent.NewDesktopManager(mockDesk)
			d.Desktop.Debounce = 0
			d.WatchPeriod = 20 * time.Millisecond
			d.HeartbeatSec = 40 * time.Millisecond
			d.HeartbeatTimeout = 5 * time.Second
			d.OfflineWipeAfter = 2 * time.Minute
			d.WakeGracePeriod = 15 * time.Second

			run := startDaemon(t, d)
			defer run.stop(t)

			eventually(t, func() bool {
				return d.CurrentState().GrantID == "lease" && strings.Contains(string(readFile(t, filepath.Join(home, "auth.json"))), "lease-rt")
			})

			// Disconnect and simulate Codex rotating RT locally while offline!
			allowConnect.Store(false)
			if fn := dropConn.Load(); fn != nil {
				(*fn)()
			}
			eventually(t, disconnected)

			writeAuth(t, d, "cg", "user", "rt-rotated-offline")

			// Advance clock past OfflineWipeAfter (in 10s steps so no sleep-jump grace).
			for range 15 {
				clk.advanceOffline(t, d, 10*time.Second)
			}

			// Verify offline-park.json exists with mode 0600 & contains rt-rotated-offline, while auth.json restored!
			parkPath := filepath.Join(dir, "offline-park.json")
			eventually(t, func() bool {
				return d.CurrentState().OfflineWiped && string(readFile(t, filepath.Join(home, "auth.json"))) == personalAuth
			})
			info, err := os.Stat(parkPath)
			if err != nil || !agent.PrivateFileForTest(parkPath, info) {
				t.Fatalf("offline-park.json missing or wrong perm: info=%v err=%v", info, err)
			}
			parkRaw := string(readFile(t, parkPath))
			if !strings.Contains(parkRaw, "rt-rotated-offline") {
				t.Fatalf("offline-park.json lost rotated RT: %s", parkRaw)
			}

			// Reconnect and verify active restoration OR two-phase return directly from park!
			allowConnect.Store(true)
			if tc.returning {
				eventually(t, func() bool { return returnAcked.Load() && d.CurrentState().GrantID == "" })
				if got, _ := uploadedRT.Load().(string); got != "rt-rotated-offline" {
					t.Fatalf("return_upload did not send parked rotated RT, got %q", got)
				}
				if got := string(readFile(t, filepath.Join(home, "auth.json"))); got != personalAuth {
					t.Fatalf("returning lease unexpectedly overwrote personal auth.json: %s", got)
				}
				requireAbsent(t, parkPath)
			} else {
				eventually(t, func() bool {
					return !d.CurrentState().OfflineWiped &&
						strings.Contains(string(readFile(t, filepath.Join(home, "auth.json"))), "rt-rotated-offline")
				})
				eventually(t, func() bool {
					got, _ := uploadedRT.Load().(string)
					return got == "rt-rotated-offline"
				})
				requireAbsent(t, parkPath)
			}
		})
	}
}

func TestSleepWakeAndStartupGraceBuffer(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "codex")
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(personalAuth), 0600); err != nil {
		t.Fatal(err)
	}

	// Pre-populate a managed Mode A grant whose LastContactAt is already 10 minutes old!
	w := agent.NewCodexWriter([]string{home}, dir)
	if err := w.ApplyManagedAuth("grt_wake", "acc_wake", store.GrantShare, 1, agent.CodexAuthTokens{
		IDToken: "id", AccessToken: "at-wake", RefreshToken: "server-managed-refresh-token", AccountID: "cg-wake",
	}); err != nil {
		t.Fatal(err)
	}
	startTime := time.Date(2026, 12, 20, 4, 30, 0, 0, time.UTC)
	stRaw, _ := json.Marshal(agent.LocalState{
		GrantID: "grt_wake", AccountID: "acc_wake", Mode: store.GrantShare, Generation: 1,
		LastContactAt: startTime.Add(-10 * time.Minute).Format(time.RFC3339),
	})
	if err := os.WriteFile(filepath.Join(dir, "agent-state.json"), stRaw, 0600); err != nil {
		t.Fatal(err)
	}

	// Offline server (returns 503).
	var dialHits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dialHits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer ts.Close()

	clk := newFakeClock(startTime)
	d := agent.NewDaemon(ts.URL, ts.Client(), dir, []string{home})
	d.Now = clk.Now
	d.WatchPeriod = 20 * time.Millisecond
	d.OfflineWipeAfter = 2 * time.Minute
	d.WakeGracePeriod = 15 * time.Second

	run := startDaemon(t, d)
	defer run.stop(t)

	// Wait until runOps has initialized at startTime (first dial happens after opCh starts).
	eventually(t, func() bool { return dialHits.Load() >= 1 })
	_ = d.CurrentState() // barrier ensuring runOps initial tick at startTime completed

	// Within the 15s startup reconnect grace buffer, auth.json must NOT be wiped yet!
	clk.advanceOffline(t, d, 10*time.Second)
	if d.CurrentState().OfflineWiped {
		t.Fatal("wiped prematurely inside startup 15s reconnect grace buffer")
	}

	// Simulate a 30-second host sleep/wake wall-clock jump (>15s) -> must refresh a fresh 15s wake buffer!
	clk.advanceOffline(t, d, 30*time.Second)
	if d.CurrentState().OfflineWiped {
		t.Fatal("wiped prematurely right after sleep/wake wall-clock jump")
	}

	// Advance past the 15s wake grace buffer in small steps -> now offline wipe must fire!
	clk.advanceOffline(t, d, 10*time.Second)
	clk.advanceOffline(t, d, 6*time.Second)
	eventually(t, func() bool {
		return d.CurrentState().OfflineWiped && string(readFile(t, filepath.Join(home, "auth.json"))) == personalAuth
	})
}

func TestDesktopRestartRulesAndSameAccountRefreshNoRestart(t *testing.T) {
	mockDesk := &mockDesktopController{running: []agent.DesktopApp{{Name: "ChatGPT", Path: "/Applications/ChatGPT.app"}}}
	g := newGateway(t, "", "", time.Hour)
	g.d.Desktop = agent.NewDesktopManager(mockDesk)
	g.d.Desktop.Debounce = 0

	// 1. Initial Mode A push -> MUST restart (1 stop, 1 relaunch).
	g.push(sharePush("grt_1", "acc_1", 1, "at-v1"))
	stops, launches := mockDesk.counts()
	if stops != 1 || launches != 1 {
		t.Fatalf("expected 1 restart on initial takeover, got stops=%d launches=%d", stops, launches)
	}

	// 2. Periodic Mode A AT refresh for SAME GrantID & AccountID (Gen #2 and #3) -> MUST NOT restart!
	g.push(sharePush("grt_1", "acc_1", 2, "at-v2"))
	g.push(sharePush("grt_1", "acc_1", 3, "at-v3"))
	stops, launches = mockDesk.counts()
	if stops != 1 || launches != 1 {
		t.Fatalf("same-account AT refresh must NOT restart desktop app, got stops=%d launches=%d", stops, launches)
	}
	if !strings.Contains(string(readFile(t, g.auth)), "at-v3") {
		t.Fatal("auth.json was not updated with refreshed AT")
	}

	// 3. Switch to DIFFERENT cloud grant -> MUST restart!
	g.push(sharePush("grt_2", "acc_2", 1, "at-other"))
	stops, launches = mockDesk.counts()
	if stops != 2 || launches != 2 {
		t.Fatalf("switching grant must restart desktop app, got stops=%d launches=%d", stops, launches)
	}

	// 4. PrepareShutdown on Mode A -> clears auth.json and restarts immediately!
	if err := g.d.PrepareShutdown(); err != nil {
		t.Fatalf("PrepareShutdown failed: %v", err)
	}
	stops, launches = mockDesk.counts()
	if stops != 3 || launches != 3 {
		t.Fatalf("PrepareShutdown must restart desktop app immediately, got stops=%d launches=%d", stops, launches)
	}
	if !g.d.CurrentState().OfflineWiped || string(readFile(t, g.auth)) != personalAuth {
		t.Fatal("PrepareShutdown did not clear auth.json and mark OfflineWiped")
	}
}

func TestDesktopManagerDebounceAndFailureEvent(t *testing.T) {
	mockDesk := &mockDesktopController{running: []agent.DesktopApp{{Name: "ChatGPT", Path: "/Applications/ChatGPT.app"}}}
	mgr := agent.NewDesktopManager(mockDesk)
	mgr.Debounce = 60 * time.Millisecond

	var notified atomic.Int32
	mgr.SetOnRestart(func(apps []agent.DesktopApp, err error) {
		if err == nil && len(apps) == 1 {
			notified.Add(1)
		}
	})

	// Two rapid mutations within debounce window must coalesce into 1 relaunch!
	_ = mgr.Run(false, func() error {
		mockDesk.mu.Lock()
		mockDesk.events = append(mockDesk.events, "write-1")
		mockDesk.mu.Unlock()
		return nil
	})
	_ = mgr.Run(false, func() error {
		mockDesk.mu.Lock()
		mockDesk.events = append(mockDesk.events, "write-2")
		mockDesk.mu.Unlock()
		return nil
	})
	eventually(t, func() bool { return notified.Load() == 1 })
	_, launches := mockDesk.counts()
	if launches != 1 {
		t.Fatalf("expected debounced single relaunch, got %d", launches)
	}
	evs := mockDesk.snapshotEvents()
	// Verify stop preceded write-1, and relaunch came strictly AFTER write-2.
	if len(evs) < 4 || evs[0] != "stop" || evs[len(evs)-1] != "relaunch" {
		t.Fatalf("unexpected stop/write/relaunch ordering: %v", evs)
	}

	// Failure callback fires when Relaunch returns an error.
	mockDesk.launchEr = errors.New("open failed")
	var gotErr atomic.Bool
	mgr.SetOnRestart(func(_ []agent.DesktopApp, err error) {
		if err != nil {
			gotErr.Store(true)
		}
	})
	_ = mgr.Run(true, func() error { return nil })
	if !gotErr.Load() {
		t.Fatal("expected failure callback on relaunch error")
	}
}
