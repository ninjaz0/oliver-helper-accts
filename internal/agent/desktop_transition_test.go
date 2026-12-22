package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

type controlledDesktop struct {
	running      atomic.Bool
	quits, opens atomic.Int32
	onQuit       func()
	refuse       bool
	cannotAsk    bool // like ChatGPT for Windows, about running tasks
}

func (a *controlledDesktop) StopRunning(interrupt bool) ([]DesktopApp, error) {
	a.quits.Add(1)
	if a.onQuit != nil {
		a.onQuit()
	}
	if a.refuse || a.cannotAsk && !interrupt {
		return nil, errDesktopBusy
	}
	a.running.Store(false)
	return []DesktopApp{{Path: "/Applications/ChatGPT.app", Name: "ChatGPT"}}, nil
}
func (a *controlledDesktop) Relaunch(apps []DesktopApp) error {
	if len(apps) != 1 {
		return errors.New("unexpected desktop list")
	}
	a.opens.Add(1)
	a.running.Store(true)
	return nil
}
func desktopForTest(c *Core) *controlledDesktop {
	app := &controlledDesktop{}
	app.running.Store(true)
	c.Desktop = NewDesktopManager(app)
	c.DesktopRunning = app.running.Load
	return app
}

func TestDesktopTransitionPreservesDetectedComponents(t *testing.T) {
	c, home := newTestCore(t)
	app := desktopForTest(c)
	c.runCtx, c.ready = t.Context(), true
	c.life = emptyLife()
	appInfoCache.Lock()
	prev, expiry := appInfoCache.info.Load(), appInfoCache.expires
	appInfoCache.info.Store(&store.AppInfo{DesktopAppName: "ChatGPT", DesktopAppVersion: "26.1215", DesktopEmbeddedCLIVersion: "0.179", CodexCLIVersion: "0.180"})
	appInfoCache.expires = time.Now().Add(time.Hour)
	appInfoCache.Unlock()
	t.Cleanup(func() {
		appInfoCache.Lock()
		appInfoCache.info.Store(prev)
		appInfoCache.expires = expiry
		appInfoCache.Unlock()
	})
	before := c.Snapshot()
	// Even if the inventory has expired, a transition must not launch a CLI
	// or block behind an in-flight version probe.
	appInfoCache.Lock()
	appInfoCache.expires = time.Time{}
	appInfoCache.Unlock()
	events := make(chan LocalSnapshot, 2)
	defer c.Subscribe(func(event string, data any) {
		if event == "snapshot" {
			events <- data.(LocalSnapshot)
		}
	})()
	c.lifeMu.Lock()
	finish, err := c.enterDesktopLocked(t.Context(), "install", true)
	if err == nil {
		finish()
	}
	c.lifeMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	c.reopenDesktop(t.Context())
	for _, phase := range []string{"install", ""} {
		select {
		case s := <-events:
			if s.Lifecycle.DesktopPhase != phase || !s.DesktopRunning || !s.AppInfo.DesktopAppRunning ||
				!slices.Equal(s.AppInfo.CodexHomes, []string{resolveHome(home)}) {
				t.Errorf("phase %q: unexpected desktop state %+v, running=%v, phase=%q", phase, s.AppInfo, s.DesktopRunning, s.Lifecycle.DesktopPhase)
			}
			want := slices.Clone(before.View.Components)
			want[1].StateText = "运行中"
			if !slices.Equal(s.View.Components, want) {
				t.Errorf("phase %q: lost installed components: %+v", phase, s.View.Components)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("missing transition snapshot", phase)
		}
	}
	if app.quits.Load() != 1 || app.opens.Load() != 1 {
		t.Fatal("expected one simulated restart")
	}
	closed := c.desktopSnapshot(false)
	if got := closed.View.Components[1]; got.StateText != "已安装" || got.Version != "26.1215" {
		t.Errorf("stopped app lost its version or retained stale running state: %+v", got)
	}
	appInfoCache.Lock()
	refreshed := !appInfoCache.expires.IsZero()
	appInfoCache.Unlock()
	if refreshed {
		t.Fatal("transition ran a version probe")
	}
}

// Going offline or an expired grant must not cost the user a running task. The
// cleanup waits for a click, and only then restarts the app.
func TestBackgroundCleanupKeepsDesktopTasks(t *testing.T) {
	for _, method := range []string{"retry_desktop", "stop_hosting", "prepare_shutdown"} {
		t.Run(method, func(t *testing.T) {
			c, h := managedShare(t, "")
			app := desktopForTest(c)
			app.cannotAsk = true
			auth := filepath.Join(h, "auth.json")
			managed := readTestFile(t, auth)
			startCore(t, c)
			if s := c.Snapshot(); s.Lifecycle.DesktopPhase != "waiting_cleanup" || !app.running.Load() || app.quits.Load() != 1 {
				t.Fatalf("interrupted the app: %+v, quits=%d", s.Lifecycle, app.quits.Load())
			}
			wantFile(t, auth, managed)
			lifeCall(t, c, method, "")
			lifeWait(t, func() bool { return app.opens.Load() == 1 })
			if s := c.Snapshot(); s.Lifecycle.DesktopPhase != "" || app.quits.Load() != 2 {
				t.Fatalf("did not restart the app: %+v, quits=%d", s.Lifecycle, app.quits.Load())
			}
			wantFile(t, auth, personalLogin)
			if c.desk.asked.Load() {
				t.Fatal("later cleanups would count as the user's")
			}
		})
	}
}

// A login the server gave until a certain time is over then. One that could
// only not be confirmed for two minutes may well be valid still.
func TestLostContactKeepsDesktopTasks(t *testing.T) {
	for term, ended := range map[time.Duration]bool{time.Minute: true, time.Hour: false} {
		t.Run(term.String(), func(t *testing.T) {
			c, h := managedShare(t, "")
			app := desktopForTest(c)
			app.cannotAsk = true
			auth := filepath.Join(h, "auth.json")
			managed := readTestFile(t, auth)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c.runCtx, c.ready = ctx, true
			sent := time.Now().Add(-121 * time.Second)
			var err error
			c.confirm, err = confirmed(hub.ServerMessage{Decision: "active", ReqID: "r", ConnID: 1, GrantID: "g", Mode: "share",
				ServerTime: sent.Format(time.RFC3339), EndsAt: sent.Add(term).Format(time.RFC3339)}, sentAt{sent, sent})
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() { c.deadlineLoop(ctx); close(done) }()
			lifeWait(t, func() bool {
				c.lifeMu.Lock()
				defer c.lifeMu.Unlock()
				return c.confirm == nil && c.desk.phase != "cleanup"
			})
			cancel()
			<-done
			if ended {
				wantFile(t, auth, personalLogin)
			} else {
				wantFile(t, auth, managed)
			}
			if app.running.Load() == ended || (c.desk.phase == "waiting_cleanup") == ended {
				t.Fatalf("running=%v phase=%q", app.running.Load(), c.desk.phase)
			}
		})
	}
}

func TestRC1BusyMigrationRetainsOwnershipAndIntent(t *testing.T) {
	for _, kind := range []string{"clean", "edited", "conflict", "returned"} {
		t.Run(kind, func(t *testing.T) {
			c, h := managedShare(t, "")
			app := desktopForTest(c)
			c.life.Intent = "stopped"
			c.life.Conflicts[h] = HomeConflict{Path: h, Reason: busyLogin}
			c.life.Op = &LocalOp{"interrupted", "restoring", "restoring", map[string]HomeOpState{h: {"restoring", "g"}}}
			auth := filepath.Join(h, "auth.json")
			if kind == "conflict" {
				c.life.Conflicts[h] = HomeConflict{Path: h, Reason: changedLogin}
			}
			if kind == "edited" {
				writeTestFile(t, auth, personalLogin)
			}
			if kind == "returned" {
				c.life.TargetGrant = nil
				c.life.PendingReturn = &PendingReturn{GrantID: "g", AccountID: "account", Reason: "stop", ReceiptStatus: "returned"}
			}
			before := readTestFile(t, auth)
			saveFixture(t, c.daemon.stateFilePath(), c.daemon.state)
			saveFixture(t, filepath.Join(c.stateDir, "lifecycle.json"), c.life)
			startCore(t, c)
			s := c.Snapshot()
			if s.Lifecycle.Intent != "stopped" || s.ConnectionState == "online" {
				t.Fatal("automatic activation after stop")
			}
			if kind == "edited" || kind == "conflict" {
				if len(s.Lifecycle.Conflicts) == 0 || app.quits.Load() != 0 {
					t.Fatal("disturbed a real conflict")
				}
				wantFile(t, auth, before)
				return
			}
			lifeWait(t, func() bool { return app.opens.Load() == 1 })
			if len(s.Lifecycle.Conflicts) > 0 || app.quits.Load() != 1 || s.Lifecycle.PendingReturn != nil {
				t.Fatal("did not retire old busy record")
			}
			wantFile(t, auth, personalLogin)
			wantAbsent(t, filepath.Join(h, managedMarkerFile))
		})
	}
}
func TestDesktopInstallPreemptedOnQuit(t *testing.T) {
	for _, kind := range []string{"revoked", "stopped", "new-login", "expired", "reopened"} {
		t.Run(kind, func(t *testing.T) {
			c, h := newTestCore(t)
			c.life = emptyLife()
			c.life.Intent = "session"
			c.life.TargetGrant = &TargetGrant{GrantID: "g", Mode: "share"}
			h = resolveHome(h)
			c.life.Baselines[h] = baseline(nil, nil)
			c.runCtx = t.Context()
			app := desktopForTest(c)
			msg := hub.ServerMessage{Type: "token_push", Decision: "active", ReqID: "req", ConnID: 3, GrantID: "g", AccountID: "account", Mode: "share", Generation: 1, DeviceSeq: 1, AccessToken: "fixture", ServerTime: time.Now().UTC().Format(time.RFC3339)}
			c.confirm, _ = confirmed(msg, c.clock())
			stream := v2Stream{core: c, d: c.daemon, verified: msg}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			auth := filepath.Join(h, "auth.json")
			app.onQuit = func() {
				if !c.lifeMu.TryLock() {
					t.Fatal("lifecycle lock held during quit")
				}
				defer c.lifeMu.Unlock()
				if !codexWriteMu.TryLock() {
					t.Fatal("file lock held during quit")
				}
				codexWriteMu.Unlock()
				switch kind {
				case "revoked":
					cancel()
				case "stopped":
					c.life.Epoch++
					c.life.Intent = "stopped"
				case "expired":
					c.confirm.deadlineWall = time.Now().Add(-time.Second)
				case "new-login":
					writeTestFile(t, auth, personalLogin)
				case "reopened":
					c.DesktopRunning = func() bool { return true }
				}
			}
			if ack, err := stream.apply(ctx, msg); err == nil || ack.OK {
				t.Fatal("stale push installed")
			}
			if kind == "new-login" {
				wantFile(t, auth, personalLogin)
			} else {
				wantAbsent(t, auth)
			}
			if _, err := os.Stat(filepath.Join(h, managedMarkerFile)); !os.IsNotExist(err) {
				t.Fatal("published marker after cancellation")
			}
		})
	}
}

func TestPersonalRotationNeedsStableIdentityAndStore(t *testing.T) {
	c, h := newTestCore(t)
	c.life = emptyLife()
	original := personalAuthJSON(t, "me@example.com", "mine", "at", "rt")
	rotated := personalAuthJSON(t, "me@example.com", "mine", "at2", "rt2")
	c.life.Baselines[h] = baseline(original, nil)
	if !c.acceptsBaseline(h, rotated, []byte("model='other'"), LocalState{}) {
		t.Fatal("rejected personal refresh")
	}
	if c.acceptsBaseline(h, rotated, []byte("cli_auth_credentials_store='keyring'"), LocalState{}) {
		t.Fatal("storage changed")
	}
	if c.acceptsBaseline(h, personalAuthJSON(t, "me@example.com", "other", "at2", "rt2"), nil, LocalState{}) {
		t.Fatal("workspace changed")
	}
}

func TestIdleInspectionDoesNotPersistOrDisplayLegacyBusy(t *testing.T) {
	c, h := newTestCore(t)
	l := emptyLife()
	l.Conflicts[h] = HomeConflict{Path: h, Reason: busyLogin}
	file := filepath.Join(c.stateDir, "lifecycle.json")
	saveFixture(t, file, l)
	before := readTestFile(t, file)
	s := inspectionCore(c.stateDir, "", []string{h}).snapshot(nil)
	if len(s.Lifecycle.Conflicts) != 0 || s.Lifecycle.DesktopPhase != "" {
		t.Fatal("idle client blocked by old process flag")
	}
	wantFile(t, file, before)
}

func TestLegacyManagerNeverMutatesAfterRefusal(t *testing.T) {
	a := &controlledDesktop{refuse: true}
	ran := false
	if err := NewDesktopManager(a).Run(true, func() error { ran = true; return nil }); err == nil || ran {
		t.Fatal("mutated after failed quit")
	}
}

func TestRefusedFirstLeaseReverifiesExactGrant(t *testing.T) {
	c, h := newTestCore(t)
	a := desktopForTest(c)
	a.refuse = true
	var auth CodexAuthFile
	if json.Unmarshal(personalAuthJSON(t, "fixture@example.test", "ws", "at", "rt"), &auth) != nil {
		t.Fatal("fixture")
	}
	var allocations, resumes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/v2/stream" {
			w.WriteHeader(404)
			return
		}
		conn, e := websocket.Accept(w, r, nil)
		if e != nil {
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()
		for {
			var m hub.AgentMessage
			if wsjson.Read(ctx, conn, &m) != nil {
				return
			}
			resp := map[string]any{"type": "verify_result", "decision": "active", "reqId": m.ReqID, "grantId": "g", "accountId": "a", "deviceSeq": 3, "deviceId": "dev", "tenantId": "ten", "generation": 7, "serverTime": time.Now().UTC().Format(time.RFC3339), "endsAt": "", "mode": "lease"}
			switch m.Type {
			case "verify":
				if m.Intent == "resume" {
					if m.GrantID != "g" || m.Generation != 7 || m.DeviceSeq != 3 {
						t.Error("incorrect retry binding")
					}
					resumes.Add(1)
				}
			case "allocate":
				allocations.Add(1)
			case "activate":
				resp["type"] = "activated"
				resp["connId"] = 3
			case "ack":
				continue
			default:
				return
			}
			if e = wsjson.Write(ctx, conn, resp); e != nil {
				return
			}
			if m.Type == "activate" {
				push := hub.ServerMessage{Type: "token_push", GrantID: "g", AccountID: "a", Mode: "lease", Generation: 7, DeviceSeq: 3, AccessToken: auth.Tokens.AccessToken, RefreshToken: auth.Tokens.RefreshToken, IDToken: auth.Tokens.IDToken, ChatGPTAccountID: "ws", ChatGPTUserID: "user-ws"}
				if wsjson.Write(ctx, conn, push) != nil {
					return
				}
			}
		}
	}))
	defer srv.Close()
	configureLife(t, c, srv.URL)
	stop := startCore(t, c)
	defer stop()
	lifeCall(t, c, "set_hosting_intent", `{"intent":"session"}`)
	lifeCall(t, c, "connect", "")
	lifeWait(t, func() bool { return c.Snapshot().Lifecycle.DesktopPhase == "waiting_install" })
	wantAbsent(t, filepath.Join(h, "auth.json"))
	a.running.Store(false)
	lifeWait(t, func() bool { return c.Snapshot().ActiveAccount.Source == "cloud" })
	if allocations.Load() != 1 || resumes.Load() != 1 || a.opens.Load() != 0 || a.quits.Load() != 1 {
		t.Fatal("expected a single allocation and a fresh verification after manual exit")
	}
}

func TestReplacementWaitsOnlyOneDeliveryTimeout(t *testing.T) {
	c, _ := managedShare(t, "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		conn.Read(r.Context())
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	c.daemon.HeartbeatTimeout = 50 * time.Millisecond
	s := v2Stream{core: c, d: c.daemon, conn: conn, verified: hub.ServerMessage{GrantID: "next", Mode: "share"}}
	if err = s.active(ctx); !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatal("missing delivery retained displaced login", err)
	}
}
