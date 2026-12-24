package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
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
				if ended {
					return c.confirm == nil && c.life.Op == nil
				}
				return c.confirm == nil && c.desk.phase == "waiting_cleanup"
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
			if kind == "edited" {
				// The person has signed in meanwhile. ChatGPT is not disturbed.
				if len(s.Lifecycle.Conflicts) > 0 || app.quits.Load() != 0 {
					t.Fatal("did not leave it to the person", s.Lifecycle.Conflicts, app.quits.Load())
				}
				wantFile(t, auth, before)
				wantAbsent(t, filepath.Join(h, managedMarkerFile))
				return
			}
			if kind == "conflict" {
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
	s := inspectionCore(c.stateDir, []string{h}).snapshot(nil)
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

type startingDesktop struct {
	controlledDesktop
	since time.Time
	looks atomic.Int32
}

func (a *startingDesktop) Starting() time.Duration {
	a.looks.Add(1)
	if !a.running.Load() {
		return 0
	}
	return stillStarting(a.since)
}

// ChatGPT stays open behind an error message if it has to quit while it is
// still starting. A change waits for that, and leaves it alone if the user
// decides otherwise in the meantime.
func TestStartingDesktopIsNotAskedToQuit(t *testing.T) {
	for _, kind := range []string{"starts", "stopped", "closed", "legacy"} {
		t.Run(kind, func(t *testing.T) {
			c, _ := newTestCore(t)
			c.life = emptyLife()
			c.runCtx, c.ready = t.Context(), true
			app := &startingDesktop{since: time.Now().Add(300*time.Millisecond - desktopStart)}
			app.running.Store(true)
			c.Desktop = NewDesktopManager(app)
			c.DesktopRunning = app.running.Load
			var asked time.Time
			app.onQuit = func() { asked = time.Now() }
			if kind == "legacy" {
				if err := c.Desktop.Run(true, func() error { return nil }); err != nil || app.quits.Load() != 1 || time.Since(app.since) < desktopStart {
					t.Fatal("did not wait:", err, app.quits.Load())
				}
				return
			}
			if kind != "starts" {
				app.since = time.Now()
				go func() {
					for app.looks.Load() < 2 {
						time.Sleep(time.Millisecond)
					}
					if kind == "closed" {
						app.running.Store(false)
						return
					}
					c.lifeMu.Lock()
					c.life.Epoch++
					c.lifeMu.Unlock()
				}()
			}
			begin := time.Now()
			c.lifeMu.Lock()
			finish, err := c.enterDesktopLocked(t.Context(), "personal", true)
			if err == nil {
				finish()
			}
			c.lifeMu.Unlock()
			switch kind {
			case "starts":
				if err != nil || app.quits.Load() != 1 || asked.Sub(app.since) < desktopStart {
					t.Fatal("asked too early:", err, app.quits.Load(), asked.Sub(app.since))
				}
			case "closed":
				if err != nil || app.opens.Load() != 0 {
					t.Fatal("the user closed it in the meantime:", err, app.opens.Load())
				}
			case "stopped":
				if !errors.Is(err, context.Canceled) || app.quits.Load() != 0 || len(c.desk.pending) != 0 || c.desk.phase != "" {
					t.Fatal("restarted an app for nothing:", err, app.quits.Load(), c.desk.phase)
				}
			}
			if kind != "starts" && time.Since(begin) > desktopStart/2 {
				t.Fatal("waited on after the change was over")
			}
		})
	}
	if stillStarting(time.Now().Add(time.Hour)) != 0 || stillStarting(time.Now().Add(-desktopStart)) != 0 {
		t.Fatal("waits for an app that has long been open")
	}
}

type partialExitDesktop struct {
	controlledDesktop
	returnExitedOnBusy bool
}

func (a *partialExitDesktop) StopRunning(interrupt bool) ([]DesktopApp, error) {
	a.quits.Add(1)
	if a.onQuit != nil {
		a.onQuit()
	}
	if a.refuse || a.cannotAsk && !interrupt {
		if a.returnExitedOnBusy {
			return []DesktopApp{{Path: "/Applications/ChatGPT.app", Name: "ChatGPT"}}, errDesktopBusy
		}
		return nil, errDesktopBusy
	}
	a.running.Store(false)
	return []DesktopApp{{Path: "/Applications/ChatGPT.app", Name: "ChatGPT"}}, nil
}

// Regression for Round 2 #3: when main ChatGPT exited but its embedded backend
// timed out, StopRunning returns (exitedApps, errDesktopBusy). The app must NOT
// be relaunched while cleanup is still waiting for the backend to exit; it may
// reopen only after the backend exits and cleanup finishes restoring auth.json.
func TestWaitingCleanupBlocksRelaunchUntilBackendExits(t *testing.T) {
	c, h := managedShare(t, "")
	app := &partialExitDesktop{returnExitedOnBusy: true}
	app.running.Store(true)
	app.refuse = true
	c.Desktop = NewDesktopManager(app)
	c.Desktop.Debounce = 20 * time.Millisecond
	c.DesktopRunning = app.running.Load
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c.runCtx, c.ready = ctx, true

	auth := filepath.Join(h, "auth.json")
	managed := readTestFile(t, auth)

	c.lifeMu.Lock()
	err := c.cleanup(c.daemon, true)
	phase := c.desk.phase
	pending := len(c.desk.pending)
	reopenZero := c.desk.reopenAt.IsZero()
	c.lifeMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if phase != "waiting_cleanup" || pending != 1 || !reopenZero {
		t.Fatalf("unexpected state after backend timeout: phase=%q pending=%d reopenZero=%v", phase, pending, reopenZero)
	}
	// Even if finishDesktop/reopenDesktop is called while waiting_cleanup,
	// ChatGPT must NOT be reopened with the old managed auth still on disk.
	_ = c.finishDesktop(ctx)
	c.reopenDesktop(ctx)
	if app.opens.Load() != 0 {
		t.Fatalf("reopened ChatGPT while waiting_cleanup: opens=%d", app.opens.Load())
	}
	wantFile(t, auth, managed)

	// Start desktopLoop and simulate the slow backend finally exiting.
	loopDone := make(chan struct{})
	go func() { c.desktopLoop(ctx); close(loopDone) }()
	time.Sleep(3 * 200 * time.Millisecond) // desktopLoop looks every 200ms
	if app.opens.Load() != 0 {
		t.Fatalf("desktopLoop reopened ChatGPT while backend was still running: opens=%d", app.opens.Load())
	}

	app.refuse = false
	app.running.Store(false)
	lifeWait(t, func() bool { return app.opens.Load() == 1 })
	cancel()
	<-loopDone
	wantFile(t, auth, personalLogin)
	if got := c.Snapshot().Lifecycle.DesktopPhase; got != "" {
		t.Fatalf("expected clean desktop phase after backend exit, got %q", got)
	}
}

// Regression for Round 2 #4: after a sleep/wake local confirmation timeout
// (grant still has an hour left on the server), rotation(), apply(), and a late
// heartbeat_ack must all return errConfirmExpired instead of folding into errVerdict.
func TestStreamV2PreservesConfirmExpiredAcrossChecks(t *testing.T) {
	setup := func(t *testing.T) (*Core, *v2Stream, hub.ServerMessage) {
		t.Helper()
		c, _ := managedShare(t, "")
		sent := time.Now().Add(-121 * time.Second)
		msg := hub.ServerMessage{
			Type: "token_push", Decision: "active", ReqID: "r", ConnID: 7,
			GrantID: "g", AccountID: "account", Mode: "share", Generation: 42, DeviceSeq: 1,
			AccessToken: "next", ChatGPTAccountID: "leased",
			ServerTime: sent.UTC().Format(time.RFC3339),
			EndsAt:     sent.Add(time.Hour).UTC().Format(time.RFC3339),
		}
		var err error
		c.confirm, err = confirmed(msg, sentAt{sent, sent})
		if err != nil {
			t.Fatal(err)
		}
		s := &v2Stream{core: c, d: c.daemon, epoch: c.life.Epoch, verified: msg}
		return c, s, msg
	}

	t.Run("rotation", func(t *testing.T) {
		_, s, _ := setup(t)
		if _, err := s.rotation(t.Context()); !errors.Is(err, errConfirmExpired) {
			t.Fatalf("rotation returned %v, want errConfirmExpired", err)
		}
	})

	t.Run("apply", func(t *testing.T) {
		_, s, msg := setup(t)
		if _, err := s.apply(t.Context(), msg); !errors.Is(err, errConfirmExpired) {
			t.Fatalf("apply returned %v, want errConfirmExpired", err)
		}
	})

	t.Run("heartbeat_ack", func(t *testing.T) {
		c, _ := managedShare(t, "")
		base := time.Now().UTC().Truncate(time.Second)
		var skewSec atomic.Int64
		c.Now = func() time.Time { return base.Add(time.Duration(skewSec.Load()) * time.Second) }
		c.NowMono, c.Steady = c.Now, c.Now
		msg := hub.ServerMessage{
			Type: "activated", Decision: "active", ReqID: "r", ConnID: 7,
			DeviceID: "dev", TenantID: "ten",
			GrantID: "g", AccountID: "account", Mode: "share", Generation: 42, DeviceSeq: 1,
			ServerTime: base.Format(time.RFC3339),
			EndsAt:     base.Add(time.Hour).Format(time.RFC3339),
		}
		var err error
		c.confirm, err = confirmed(msg, c.clock())
		if err != nil {
			t.Fatal(err)
		}
		c.daemon.HeartbeatSec = time.Second // one heartbeat, answered before the next
		c.daemon.HeartbeatTimeout = 5 * time.Second
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer conn.CloseNow()
			var m hub.AgentMessage
			if err := wsjson.Read(r.Context(), conn, &m); err != nil {
				return
			}
			// Simulate sleep/wake exceeding 120s local confirmation window before
			// the heartbeat_ack arrives, while EndsAt is still nearly an hour away.
			skewSec.Store(121)
			ackTime := base.Add(121 * time.Second)
			_ = wsjson.Write(r.Context(), conn, hub.ServerMessage{
				Type: "heartbeat_ack", Decision: "active", ReqID: m.ReqID, ConnID: msg.ConnID,
				DeviceID: "dev", TenantID: "ten", GrantID: msg.GrantID, AccountID: msg.AccountID,
				Mode: msg.Mode, Generation: msg.Generation, DeviceSeq: msg.DeviceSeq,
				ServerTime: ackTime.Format(time.RFC3339),
				EndsAt:     base.Add(time.Hour).Format(time.RFC3339),
			})
			for {
				if _, _, err := conn.Read(r.Context()); err != nil {
					return
				}
			}
		}))
		defer srv.Close()
		conn, _, err := websocket.Dial(t.Context(), srv.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.CloseNow()
		s := &v2Stream{core: c, d: c.daemon, epoch: c.life.Epoch, conn: conn, verified: msg}
		s.cfg.DeviceID, s.cfg.TenantID = "dev", "ten"
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if err := s.active(ctx); !errors.Is(err, errConfirmExpired) {
			t.Fatalf("active() on late heartbeat_ack returned %v, want errConfirmExpired", err)
		}
	})
}

// stateServer answers the grant list request with whatever answer returns.
func stateServer(t *testing.T, c *Core, answer func(w http.ResponseWriter)) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/v1/state" {
			w.WriteHeader(404)
			return
		}
		answer(w)
	}))
	t.Cleanup(srv.Close)
	configureLife(t, c, srv.URL)
}

func listed(w http.ResponseWriter, server time.Time, grants ...store.DeviceGrantView) {
	_ = json.NewEncoder(w).Encode(map[string]any{"deviceId": "dev", "grants": append([]store.DeviceGrantView{}, grants...), "serverTime": server.UTC().Format(time.RFC3339Nano)})
}

// A list requested after the last confirmation knows when the grant ends now,
// whether it was read before or during the wait. It never moves the deadline
// for verifying usage.
func TestRenewalMovesTheDeadlineOfAWaitingCleanup(t *testing.T) {
	const none = time.Duration(0)
	type lists []time.Duration // the grant's term in each list, from now on
	due := func(d time.Duration) *time.Duration { return &d }
	for _, tc := range []struct {
		name      string
		mode      string
		confirmed time.Duration
		verify    *time.Duration // nil if the server does not tell
		before    lists          // accepted before the cleanup waits
		during    lists
		end       time.Duration
		skew      time.Duration
	}{
		{name: "not renewed", confirmed: time.Minute, verify: due(none), end: time.Minute},
		{name: "renewed", confirmed: time.Minute, verify: due(none), during: lists{time.Hour}, end: time.Hour},
		{name: "renewed before", confirmed: time.Minute, verify: due(none), before: lists{time.Hour}, end: time.Hour},
		{name: "renewed before, read again", confirmed: time.Minute, verify: due(none), before: lists{time.Hour}, during: lists{time.Hour, time.Hour}, end: time.Hour},
		{name: "renewed for good", confirmed: time.Minute, verify: due(none), during: lists{none}, end: none},
		{name: "shortened", confirmed: time.Hour, verify: due(none), during: lists{time.Minute}, end: time.Minute},
		{name: "server clock ahead", confirmed: time.Minute, verify: due(none), during: lists{time.Hour}, end: time.Hour, skew: 5 * time.Hour},
		{name: "server clock behind", confirmed: time.Minute, verify: due(none), during: lists{time.Hour}, end: time.Hour, skew: -5 * time.Hour},
		{name: "permanent, usage due", confirmed: time.Minute, verify: due(time.Minute), before: lists{none}, during: lists{none}, end: time.Minute},
		{name: "renewed, usage due", confirmed: time.Minute, verify: due(time.Minute), before: lists{time.Hour}, during: lists{9 * time.Hour}, end: time.Minute},
		{name: "ends before usage is due", confirmed: time.Hour, verify: due(time.Hour), during: lists{time.Minute}, end: time.Minute},
		{name: "term meets the usage deadline in between", confirmed: time.Minute, verify: due(time.Minute), before: lists{none}, during: lists{time.Minute, none}, end: time.Minute},
		{name: "term is the usage deadline", confirmed: time.Minute, verify: due(time.Minute), during: lists{none}, end: time.Minute},
		{name: "older server", confirmed: time.Minute, during: lists{time.Hour}, end: time.Minute},
		{name: "older server, lease", mode: "lease", confirmed: time.Minute, during: lists{time.Hour}, end: time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, h := managedShare(t, "")
			app := desktopForTest(c)
			app.cannotAsk = true
			managed := readTestFile(t, filepath.Join(h, "auth.json"))
			now := time.Now().Truncate(time.Second)
			c.Now = func() time.Time { return now }
			c.NowMono, c.Steady = c.Now, c.Now
			c.runCtx, c.ready = t.Context(), true
			server := now.Add(tc.skew)
			at := func(d time.Duration) string {
				if d == none {
					return ""
				}
				return server.Add(d).UTC().Format(time.RFC3339)
			}
			mode := cmp.Or(tc.mode, "share")
			sent := now.Add(-30 * time.Second)
			m := hub.ServerMessage{Decision: "active", ReqID: "r", ConnID: 1, GrantID: "g", Mode: mode,
				ServerTime: server.Add(-30 * time.Second).UTC().Format(time.RFC3339), EndsAt: at(tc.confirmed)}
			if tc.verify != nil {
				by := at(*tc.verify)
				m.VerifyBy = &by
			}
			var err error
			if c.confirm, err = confirmed(m, sentAt{sent, sent}); err != nil {
				t.Fatal(err)
			}
			var term time.Duration
			stateServer(t, c, func(w http.ResponseWriter) {
				listed(w, server, store.DeviceGrantView{ID: "g", Status: "active", EndsAt: at(term)})
			})
			read := func(terms lists) {
				for _, term = range terms {
					_, read, err := c.readCloudGrants(t.Context())
					if err != nil || c.escalateWaitingCleanup(t.Context(), read) {
						t.Fatal("active grant ended", err)
					}
				}
			}
			read(tc.before)
			// The confirmation lapses without contact, the app does not quit.
			c.lifeMu.Lock()
			prev := c.confirm
			if err := c.cleanup(c.daemon, false); err != nil || c.desk.phase != "waiting_cleanup" {
				t.Fatal(err, c.desk.phase)
			}
			c.desk.waitConfirm = prev
			c.lifeMu.Unlock()
			read(tc.during)
			c.lifeMu.Lock()
			defer c.lifeMu.Unlock()
			if c.confirm != nil || c.desk.phase != "waiting_cleanup" {
				t.Fatal("a list may only move the deadline", c.confirm, c.desk.phase)
			}
			ended := func(d time.Duration) bool {
				return c.deadlineLocked(c.desk.waitConfirm, sentAt{now.Add(d), now.Add(d)}).interrupt
			}
			if tc.end == none {
				if ended(1000 * time.Hour) {
					t.Fatal("ends although it was renewed for good")
				}
			} else if ended(tc.end-time.Second) || !ended(tc.end+time.Second) {
				t.Fatal("does not end after", tc.end)
			}
			wantFile(t, filepath.Join(h, "auth.json"), managed)
			if app.quits.Load() != 1 || !app.running.Load() {
				t.Fatal("interrupted a task")
			}
		})
	}
}

// The list and the stream use separate connections. The clock of the server
// tells which answer is newer, not the order of the requests.
func TestNewerTermByServerTime(t *testing.T) {
	base := time.Now().Truncate(time.Second)
	at := func(sec float64) time.Time { return base.Add(time.Duration(sec * float64(time.Second))) }
	for _, tc := range []struct {
		name           string
		sent, answered float64 // the list, the decision is sent at 15
		made           float64 // the decision, by the clock of the server
		end            float64
	}{
		{"asked before, made after", 14, 17, 15, 3600},
		{"asked after, made after", 16, 17, 15, 3600},
		{"asked after, made before", 16, 13, 15, 20}, // the server set its clock
		// The two crossed on their way, both made within the same second.
		{"same second, asked after, made before", 15.2, 15.4, 15.6, 20},
		{"same second, asked before, made after", 14.9, 15.8, 15.6, 3600},
		{"same moment, asked after", 15.2, 15.6, 15.6, 3600},
		{"same moment, asked before", 14.9, 15.6, 15.6, 20},
		// A server that only tells the second.
		{"same second, asked after", 15.2, 15.4, 15, 3600},
		{"same second, asked before", 14.9, 15.4, 15, 20},
	} {
		c, _ := managedShare(t, "")
		c.cloudGrants = []store.DeviceGrantView{{ID: "g", Status: "active", EndsAt: at(3600).UTC().Format(time.RFC3339)}}
		c.listServerTime, c.listSent = at(tc.answered), sentAt{at(tc.sent), at(tc.sent)}
		a, err := confirmed(hub.ServerMessage{ConnID: 1, ReqID: "r", GrantID: "g", Decision: "active", Mode: "lease",
			ServerTime: at(tc.made).UTC().Format(time.RFC3339Nano), EndsAt: at(20).UTC().Format(time.RFC3339)}, sentAt{at(15), at(15)})
		if err != nil {
			t.Fatal(err)
		}
		ended := func(sec float64) bool { return c.deadlineLocked(a, sentAt{at(sec), at(sec)}).interrupt }
		if ended(tc.end-4) || !ended(tc.end+4) {
			t.Error(tc.name, "does not end at", tc.end)
		}
	}
}

func TestDecisionAtFirstMillisecond(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	c, _ := managedShare(t, "")
	c.listServerTime = base.Add(time.Millisecond)
	c.listSent = sentAt{base, base}
	m := hub.ServerMessage{ConnID: 1, ReqID: "r", Decision: "active", ServerTime: base.Format(time.RFC3339)}
	send := sentAt{base.Add(time.Millisecond), base.Add(time.Millisecond)}
	old, err := confirmed(m, send)
	if err != nil || c.listNewerLocked(old) {
		t.Fatal("legacy second", err)
	}
	m.ServerTime = base.Format("2006-01-02T15:04:05.000Z07:00")
	next, err := confirmed(m, send)
	if err != nil || !c.listNewerLocked(next) {
		t.Fatal("lost .000 precision", err)
	}
	old.supersede(next)
	if !c.listNewerLocked(old) {
		t.Fatal("lost precision after supersede")
	}
}

// An answer that arrives while the app is being asked to quit still counts.
func TestLateAnswerDuringCleanupBringsTheDeadlineForward(t *testing.T) {
	c, h := managedShare(t, "")
	app := desktopForTest(c)
	app.cannotAsk = true
	base := time.Now().Truncate(time.Second)
	var skew atomic.Int64
	c.Now = func() time.Time { return base.Add(time.Duration(skew.Load())) }
	c.NowMono, c.Steady = c.Now, c.Now
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c.runCtx, c.ready = ctx, true
	decision := func(sent, by time.Duration) hub.ServerMessage {
		until := base.Add(by).UTC().Format(time.RFC3339)
		return hub.ServerMessage{Decision: "active", ReqID: "r", ConnID: 1, GrantID: "g", Mode: "share", VerifyBy: &until,
			ServerTime: base.Add(sent).UTC().Format(time.RFC3339), EndsAt: until}
	}
	var err error
	if c.confirm, err = confirmed(decision(0, 360*time.Second), c.clock()); err != nil {
		t.Fatal(err)
	}
	app.onQuit = sync.OnceFunc(func() {
		c.lifeMu.Lock()
		defer c.lifeMu.Unlock()
		sent := base.Add(15 * time.Second)
		next, err := confirmed(decision(15*time.Second, 135*time.Second), sentAt{sent, sent})
		if a := cmp.Or(c.confirm, c.desk.waitConfirm); err != nil || a == nil {
			t.Error("no confirmation to update", err)
		} else {
			a.supersede(next)
		}
	})
	skew.Store(int64(121 * time.Second))
	c.AskFirst = 0
	loop := make(chan struct{})
	go func() { c.deadlineLoop(ctx); close(loop) }()
	lifeWait(t, func() bool {
		c.lifeMu.Lock()
		defer c.lifeMu.Unlock()
		return c.desk.phase == "waiting_cleanup"
	})
	if !app.running.Load() {
		t.Fatal("interrupted too early")
	}
	skew.Store(int64(136 * time.Second))
	lifeWait(t, func() bool { return !app.running.Load() })
	cancel()
	<-loop
	wantFile(t, filepath.Join(h, "auth.json"), personalLogin)
}

// The same through deadlineLoop, with the renewal read before the cleanup
// starts and while the app is being asked to quit.
func TestRenewalBeforeTheWaitSparesTheTask(t *testing.T) {
	for _, during := range []bool{false, true} {
		for _, renewed := range []bool{true, false} {
			t.Run(fmt.Sprintf("during=%v renewed=%v", during, renewed), func(t *testing.T) {
				c, h := managedShare(t, "")
				app := desktopForTest(c)
				app.cannotAsk = true
				auth := filepath.Join(h, "auth.json")
				managed := readTestFile(t, auth)
				var skew atomic.Int64
				base := time.Now().Truncate(time.Second)
				c.Now = func() time.Time { return base.Add(time.Duration(skew.Load())) }
				c.NowMono, c.Steady = c.Now, c.Now
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				c.runCtx, c.ready = ctx, true
				c.AskFirst = 0
				never := ""
				var err error
				c.confirm, err = confirmed(hub.ServerMessage{Decision: "active", ReqID: "r", ConnID: 1, GrantID: "g", Mode: "share", VerifyBy: &never,
					ServerTime: base.UTC().Format(time.RFC3339), EndsAt: base.Add(130 * time.Second).UTC().Format(time.RFC3339)}, c.clock())
				if err != nil {
					t.Fatal(err)
				}
				term := 130 * time.Second
				if renewed {
					term = time.Hour
				}
				stateServer(t, c, func(w http.ResponseWriter) {
					listed(w, c.Now(), store.DeviceGrantView{ID: "g", Status: "active", EndsAt: base.Add(term).UTC().Format(time.RFC3339)})
				})
				read := func() {
					if _, _, err := c.readCloudGrants(ctx); err != nil {
						t.Error(err)
					}
				}
				if during {
					app.onQuit = sync.OnceFunc(read)
				} else {
					skew.Store(int64(60 * time.Second))
					read()
				}
				skew.Store(int64(121 * time.Second))
				loop := make(chan struct{})
				go func() { c.deadlineLoop(ctx); close(loop) }()
				waiting := func() bool {
					c.lifeMu.Lock()
					defer c.lifeMu.Unlock()
					return c.desk.phase == "waiting_cleanup" && c.desk.waitConfirm != nil
				}
				lifeWait(t, waiting)
				skew.Store(int64(131 * time.Second))
				if renewed {
					time.Sleep(350 * time.Millisecond) // deadlineLoop looks every 100ms
					if !waiting() || !app.running.Load() {
						t.Fatal("interrupted a task of a renewed grant")
					}
					wantFile(t, auth, managed)
				} else {
					lifeWait(t, func() bool { return !app.running.Load() })
				}
				cancel()
				<-loop
				if !renewed {
					wantFile(t, auth, personalLogin)
				}
			})
		}
	}
}

// Only an accepted answer about the current login can end a deferred cleanup.
func TestWaitingCleanupNeedsAnAcceptedAnswer(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		prepare func(c *Core) // while the request is under way
		login   bool
		ends    bool
		later   func(c *Core) // after it was accepted, before it is acted on
		body    string
	}{
		{name: "no list", status: 200, login: true, body: `{}`},
		{name: "null list", status: 200, login: true, body: `{"deviceId":"dev","grants":null}`},
		{name: "refusal replaced by a list", status: 401, login: true, later: func(c *Core) {
			c.stateRefreshSeq++
			c.appliedStateRefreshSeq = c.stateRefreshSeq
			c.cloudGrants = []store.DeviceGrantView{{ID: "g", Status: "active"}}
		}},
		{name: "list replaced by a refusal", status: 200, login: true, later: func(c *Core) { c.supersedeGrantReadsLocked() }},
		{name: "login changed afterwards", status: 200, login: true, later: func(c *Core) { c.identityGen++ }},
		{name: "signed out"},
		{name: "server down", status: 503, login: true},
		{name: "overtaken", status: 200, login: true, prepare: func(c *Core) { c.supersedeGrantReadsLocked(); c.stateRefreshSeq++; c.appliedStateRefreshSeq++ }},
		{name: "other login", status: 200, login: true, prepare: func(c *Core) { c.identityGen++ }},
		{name: "other login refused", status: 401, login: true, prepare: func(c *Core) { c.identityGen++ }},
		{name: "refused", status: 401, login: true, ends: true, body: `{"error":"设备未登录或已被吊销"}`},
		{name: "refused by a proxy", status: 401, login: true, body: `{"error":"unauthorized"}`},
		{name: "forbidden by a proxy", status: 403, login: true},
		{name: "gone", status: 200, login: true, ends: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, h := newTestCore(t)
			h = resolveHome(h)
			seedLease(t, c, h)
			c.daemon.state = LocalState{GrantID: "g", AccountID: "a", Mode: "lease", Generation: 7,
				LastRTHash: hashToken("tracked-rt"), ChatGPTAccountID: "ws", ChatGPTUserID: "user-ws"}
			c.life.Intent = "session"
			c.life.TargetGrant = &TargetGrant{GrantID: "g", Mode: "lease"}
			c.life.Baselines[h] = baseline([]byte(personalLogin), nil)
			app := desktopForTest(c)
			app.refuse = true
			auth := filepath.Join(h, "auth.json")
			managed := readTestFile(t, auth)
			stateServer(t, c, func(w http.ResponseWriter) {
				if tc.prepare != nil {
					c.mu.Lock()
					tc.prepare(c)
					c.mu.Unlock()
				}
				if tc.status != 200 {
					w.Header().Set("Content-Type", "application/json; charset=utf-8")
					w.Header().Set("Cache-Control", "no-store")
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
					return
				}
				if tc.body != "" {
					_, _ = w.Write([]byte(tc.body))
					return
				}
				listed(w, time.Now())
			})
			c.runCtx, c.ready = t.Context(), true
			c.desk.phase = "waiting_cleanup"
			if !tc.login {
				if err := os.Remove(c.tokenPath); err != nil {
					t.Fatal(err)
				}
			}
			_, read, _ := c.readCloudGrants(t.Context())
			if tc.later != nil {
				c.mu.Lock()
				tc.later(c)
				c.mu.Unlock()
			}
			if c.escalateWaitingCleanup(t.Context(), read) != tc.ends || (app.quits.Load() != 0) != tc.ends || (c.life.TargetGrant == nil) != tc.ends {
				t.Fatalf("read=%+v quits=%d target=%v", read, app.quits.Load(), c.life.TargetGrant)
			}
			// Credentials that no longer work cannot return a lease either.
			if queued := c.life.PendingReturn != nil; queued != (tc.ends && tc.status == 200) {
				t.Fatal("return queued:", queued)
			}
			wantFile(t, auth, managed)
		})
	}
}

// An app that was closed for a login which then never comes is opened again.
func TestDeniedInstallReopensTheApp(t *testing.T) {
	for _, way := range []string{"denied", "stopped"} {
		t.Run(way, func(t *testing.T) {
			c, _ := newTestCore(t)
			app := desktopForTest(c)
			app.running.Store(false)
			c.Desktop.Debounce = 20 * time.Millisecond
			gw := newFakeGateway(t, nil, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(403) })
			configureLife(t, c, gw.URL)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c.runCtx, c.ready = ctx, true
			c.life.Intent = "session"
			c.life.TargetGrant = &TargetGrant{ServerURL: gw.URL, TenantID: "ten", DeviceID: "dev", GrantID: "g", Mode: "share"}
			c.desk.phase = "waiting_install"
			c.desk.pending = []DesktopApp{{Path: "/Applications/ChatGPT.app", Name: "ChatGPT"}}
			c.lifeMu.Lock()
			c.scheduleReopenLocked(0)
			waits := c.desk.reopenAt.IsZero()
			c.lifeMu.Unlock()
			if !waits {
				t.Fatal("scheduled a reopen while waiting")
			}
			if way == "denied" {
				c.resumeDesktop(ctx)
				lifeWait(t, func() bool { return gw.seen("GET /agent/v2/stream") == 1 })
			} else {
				lifeCall(t, c, "stop_hosting", `{}`)
			}
			loop := make(chan struct{})
			go func() { c.desktopLoop(ctx); close(loop) }()
			lifeWait(t, func() bool { return app.opens.Load() == 1 })
			cancel()
			<-loop
			if got := c.Snapshot().Lifecycle.DesktopPhase; got != "" {
				t.Fatal("still shown as", got)
			}
		})
	}
}

// Whatever leaves an app closed without arranging the reopen, the loop does.
func TestDesktopLoopArrangesAForgottenReopen(t *testing.T) {
	c, _ := newTestCore(t)
	desktopForTest(c)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c.runCtx, c.ready = ctx, true
	c.desk.pending = []DesktopApp{{Path: "/Applications/ChatGPT.app"}}
	loop := make(chan struct{})
	go func() { c.desktopLoop(ctx); close(loop) }()
	lifeWait(t, func() bool {
		c.lifeMu.Lock()
		defer c.lifeMu.Unlock()
		return !c.desk.reopenAt.IsZero()
	})
	cancel()
	<-loop
	if wait := time.Until(c.desk.reopenAt); wait <= 0 || wait > desktopReopenGrace {
		t.Fatal("reopens in", wait)
	}
	// And once that time has come, it is opened.
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	c.runCtx, c.desk.reopenAt = ctx, time.Now()
	loop = make(chan struct{})
	go func() { c.desktopLoop(ctx); close(loop) }()
	lifeWait(t, func() bool { return c.Desktop.ctrl.(*controlledDesktop).opens.Load() == 1 })
	cancel()
	<-loop
}

// Neither running out of time nor asking again may report that all is done
// while the app is still closed.
func TestUnfinishedReopenIsNotReportedAsDone(t *testing.T) {
	setup := func(t *testing.T) (*Core, *lingeringDesktop) {
		c, _ := newTestCore(t)
		configureLife(t, c, newFakeGateway(t, nil, nil).URL)
		app := &lingeringDesktop{}
		app.lingers.Store(true)
		c.Desktop = NewDesktopManager(app)
		c.DesktopRunning = app.running.Load
		c.runCtx, c.ready = t.Context(), true
		c.life.Intent = "session"
		c.desk.pending = []DesktopApp{{Path: "/Applications/ChatGPT.app", Name: "ChatGPT"}}
		return c, app
	}
	t.Run("timeout", func(t *testing.T) {
		c, app := setup(t)
		c.desk.phase = "waiting_install"
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := c.finishDesktop(ctx); !errors.Is(err, context.Canceled) || len(c.desk.pending) != 1 {
			t.Fatal(err, c.desk.pending)
		}
		app.lingers.Store(false)
		if err := c.finishDesktop(t.Context()); err != nil || app.opens.Load() != 1 {
			t.Fatal(err, app.opens.Load())
		}
	})
	t.Run("same stop", func(t *testing.T) {
		c, app := setup(t)
		stop := func() (StopResult, error) {
			c.opMu.Lock()
			defer c.opMu.Unlock()
			return c.stopHosting(t.Context(), "op", "stop", false)
		}
		for range 2 {
			if _, err := stop(); !errors.Is(err, errDesktopBusy) || app.opens.Load() != 0 {
				t.Fatal("reported as stopped:", err)
			}
		}
		app.lingers.Store(false)
		for range 2 {
			if r, err := stop(); err != nil || !r.LocalCleaned || r.OpID != "op" || app.opens.Load() != 1 {
				t.Fatal(err, r.LocalCleaned, r.OpID, app.opens.Load())
			}
		}
	})
}

// Moving a session to the background can get stuck on opening the app again.
// Trying again keeps the account, unless something else was chosen since.
func TestRetriedPromotionKeepsTheTarget(t *testing.T) {
	for _, other := range []bool{false, true} {
		c, _ := managedShare(t, "")
		app := &lingeringDesktop{}
		app.running.Store(true)
		app.lingers.Store(true)
		c.Desktop = NewDesktopManager(app)
		c.DesktopRunning = app.running.Load
		c.runCtx, c.ready = t.Context(), true
		c.HostMode = "session"
		c.parent.Store(true)
		var err error
		if c.confirm, err = confirmed(hub.ServerMessage{Decision: "active", ReqID: "r", ConnID: 1, GrantID: "g", Mode: "share",
			ServerTime: time.Now().UTC().Format(time.RFC3339)}, c.clock()); err != nil {
			t.Fatal(err)
		}
		promote := func() error {
			c.opMu.Lock()
			defer c.opMu.Unlock()
			_, err := c.lifecycleCall(t.Context(), "set_hosting_intent", json.RawMessage(`{"intent":"auto"}`))
			return err
		}
		if err := promote(); !errors.Is(err, errDesktopBusy) || c.life.TargetGrant == nil {
			t.Fatal(err, c.life.TargetGrant)
		}
		if other {
			c.life.Epoch++ // like every other choice
		}
		app.lingers.Store(false)
		if err := promote(); err != nil || (c.life.TargetGrant == nil) != other {
			t.Fatal(other, err, c.life.TargetGrant)
		}
	}
}

// The system refuses to start the background service, and the person tries again.
// That is another session, and what the first one handed over is only on disk.
func TestRetriedBackgroundKeepsTheTarget(t *testing.T) {
	for _, device := range []string{"dev", "another"} {
		c, home := newTestCore(t)
		configureLife(t, c, "https://example.test")
		l := emptyLife()
		l.Intent = "auto"
		l.TargetGrant = &TargetGrant{"https://example.test", "ten", device, "g", "share"}
		saveFixture(t, filepath.Join(c.stateDir, "lifecycle.json"), l)
		for range 3 {
			next, err := NewCore(c.stateDir, []string{home})
			if err != nil {
				t.Fatal(err)
			}
			next.HostMode = "session"
			next.parent.Store(true)
			stop := startCore(t, next)
			if _, err := next.Call(t.Context(), "set_hosting_intent", json.RawMessage(`{"intent":"auto"}`)); err != nil {
				t.Fatal(err)
			}
			stop()
		}
		kept, err := loadLifecycle(c.stateDir)
		if err != nil || kept.Intent != "auto" || (kept.TargetGrant != nil) != (device == "dev") {
			t.Fatalf("%s: %+v %v", device, kept.TargetGrant, err)
		}
		// Only then the background goes on with the account.
		service, err := NewCore(c.stateDir, []string{home})
		if err != nil {
			t.Fatal(err)
		}
		service.HostMode, service.life = "background", kept
		if service.canResume(service.cfg) != (device == "dev") {
			t.Fatal(device, "resumes wrongly")
		}
	}
}

type lingeringDesktop struct {
	controlledDesktop
	lingers atomic.Bool
}

func (a *lingeringDesktop) Relaunch(apps []DesktopApp) error {
	if a.lingers.Load() {
		return errDesktopBusy
	}
	return a.controlledDesktop.Relaunch(apps)
}

// Leaving gives up an installation that waits for the app to quit. The app is
// opened again first, and leaving has to wait while part of it still runs.
func TestLeavingReopensTheAppOfAWaitingInstall(t *testing.T) {
	for _, phase := range []string{"waiting_install", "waiting_personal", "open_failed"} {
		t.Run(phase, func(t *testing.T) {
			c, _ := newTestCore(t)
			app := &lingeringDesktop{}
			app.lingers.Store(true)
			c.Desktop = NewDesktopManager(app)
			c.DesktopRunning = app.running.Load
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c.runCtx, c.ready = ctx, true
			c.desk.phase = phase
			c.desk.pending = []DesktopApp{{Path: "/Applications/ChatGPT.app", Name: "ChatGPT"}}
			leave := func() error {
				c.opMu.Lock()
				defer c.opMu.Unlock()
				return cmp.Or(c.prepareShutdownLocked(true), c.finishDesktop(ctx))
			}
			if err := leave(); !errors.Is(err, errDesktopBusy) || len(c.desk.pending) != 1 || app.opens.Load() != 0 {
				t.Fatal("left although the app could not be opened yet:", err, c.desk.pending, app.opens.Load())
			}
			app.lingers.Store(false)
			if err := leave(); err != nil || len(c.desk.pending) != 0 || app.opens.Load() != 1 {
				t.Fatal("app stays closed:", err, c.desk.pending, app.opens.Load())
			}
		})
	}
	// Without a second attempt the loop opens it as soon as that is possible.
	c, _ := newTestCore(t)
	app := &lingeringDesktop{}
	app.lingers.Store(true)
	c.Desktop = NewDesktopManager(app)
	c.DesktopRunning = app.running.Load
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c.runCtx, c.ready = ctx, true
	c.desk.phase = "waiting_install"
	c.desk.pending = []DesktopApp{{Path: "/Applications/ChatGPT.app"}}
	if err := c.finishDesktop(ctx); !errors.Is(err, errDesktopBusy) {
		t.Fatal(err)
	}
	loop := make(chan struct{})
	go func() { c.desktopLoop(ctx); close(loop) }()
	app.lingers.Store(false)
	lifeWait(t, func() bool { return app.opens.Load() == 1 })
	cancel()
	<-loop
}

// streamCase runs active against a server that sends what script returns.
func streamCase(t *testing.T, c *Core, v hub.ServerMessage, script func(ctx context.Context, conn *websocket.Conn)) error {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		script(r.Context(), conn)
		for {
			if _, _, err := conn.Read(r.Context()); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	conn, _, err := websocket.Dial(t.Context(), srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	s := &v2Stream{core: c, d: c.daemon, epoch: c.life.Epoch, conn: conn, verified: v}
	s.cfg.DeviceID, s.cfg.TenantID = "dev", "ten"
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	return s.active(ctx)
}

// An answer that comes after its own deadline ends the login right away. One
// that is only late confirms nothing, but still brings the deadline forward.
func TestLateHeartbeatAnswerKeepsItsDeadline(t *testing.T) {
	for _, tc := range []struct {
		name       string
		ends, late time.Duration
		want       error
		ended      bool
	}{
		{"over", time.Second, 2 * time.Second, errConfirmExpired, true},
		{"over and late", time.Second, 9 * time.Second, errConfirmExpired, true},
		{"late", 30 * time.Second, 9 * time.Second, context.DeadlineExceeded, false},
		{"after the confirmation lapsed", 180 * time.Second, 125 * time.Second, errConfirmExpired, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := managedShare(t, "")
			base := time.Now().UTC().Truncate(time.Second)
			var skew atomic.Int64
			c.Now = func() time.Time { return base.Add(time.Duration(skew.Load())) }
			c.NowMono, c.Steady = c.Now, c.Now
			v := hub.ServerMessage{Type: "activated", Decision: "active", ReqID: "r", ConnID: 7, DeviceID: "dev", TenantID: "ten",
				GrantID: "g", AccountID: "account", Mode: "share", Generation: 42, DeviceSeq: 1,
				ServerTime: base.Format(time.RFC3339), EndsAt: base.Add(time.Hour).Format(time.RFC3339)}
			var err error
			if c.confirm, err = confirmed(v, c.clock()); err != nil {
				t.Fatal(err)
			}
			c.daemon.HeartbeatSec = time.Second // one heartbeat, answered before the next
			c.daemon.HeartbeatTimeout = 8 * time.Second
			err = streamCase(t, c, v, func(ctx context.Context, conn *websocket.Conn) {
				var m hub.AgentMessage
				if wsjson.Read(ctx, conn, &m) != nil {
					return
				}
				skew.Store(int64(tc.late))
				ack := v
				ack.Type, ack.ReqID, ack.EndsAt = "heartbeat_ack", m.ReqID, base.Add(tc.ends).Format(time.RFC3339)
				_ = wsjson.Write(ctx, conn, ack)
			})
			if !errors.Is(err, tc.want) || c.confirm.ended(c.clock()) != tc.ended {
				t.Fatal(err, "ended:", c.confirm.ended(c.clock()))
			}
			if !c.confirm.serverEndsAt.Equal(base.Add(tc.ends)) || c.confirm.deadlineWall.After(base.Add(tc.ends)) {
				t.Fatal("kept the older deadline", c.confirm.serverEndsAt, c.confirm.deadlineWall)
			}
		})
	}
}

// The local limit also ends a change of account and an installation under way
// without being taken for the server's verdict.
func TestActiveStreamKeepsConfirmExpired(t *testing.T) {
	for _, kind := range []string{"grant_changed", "token_push"} {
		t.Run(kind, func(t *testing.T) {
			c, _ := managedShare(t, "")
			sent := time.Now().Add(-121 * time.Second)
			v := hub.ServerMessage{Type: "activated", Decision: "active", ReqID: "r", ConnID: 7, DeviceID: "dev", TenantID: "ten",
				GrantID: "g", AccountID: "account", Mode: "share", Generation: 42, DeviceSeq: 1,
				ServerTime: sent.UTC().Format(time.RFC3339), EndsAt: sent.Add(time.Hour).UTC().Format(time.RFC3339)}
			var err error
			if c.confirm, err = confirmed(v, sentAt{sent, sent}); err != nil {
				t.Fatal(err)
			}
			c.daemon.HeartbeatSec, c.daemon.WatchPeriod = time.Minute, time.Minute
			err = streamCase(t, c, v, func(ctx context.Context, conn *websocket.Conn) {
				m := v
				m.Type, m.AccessToken, m.ChatGPTAccountID = kind, "next", "leased"
				if kind == "grant_changed" {
					m.PreviousGrantID, m.GrantID, m.AccountID, m.DeviceSeq = "g", "next", "other", 2
				}
				_ = wsjson.Write(ctx, conn, m)
				var q hub.AgentMessage
				if kind != "grant_changed" || wsjson.Read(ctx, conn, &q) != nil {
					return
				}
				if q.Type != "verify" {
					t.Error("unexpected", q.Type)
				}
				m.Type, m.ReqID, m.PreviousGrantID = "verify_result", q.ReqID, ""
				m.ServerTime = time.Now().UTC().Format(time.RFC3339)
				_ = wsjson.Write(ctx, conn, m)
			})
			if !errors.Is(err, errConfirmExpired) {
				t.Fatal(err)
			}
		})
	}
}

// Regression for Round 2 #6: an installed Mode B lease deleted while offline in
// waiting_cleanup disappears from the open grants list; escalateWaitingCleanup
// must still queue and complete the two-phase late return for the exact grant.
func TestEscalateWaitingCleanupReturnsDeletedModeBLease(t *testing.T) {
	for _, refuseFirst := range []bool{false, true} {
		name := "immediate"
		if refuseFirst {
			name = "refused_then_manual_exit"
		}
		t.Run(name, func(t *testing.T) {
			c, h := newTestCore(t)
			h = resolveHome(h)
			seedLease(t, c, h)
			c.daemon.state = LocalState{
				GrantID: "g", AccountID: "a", Mode: "lease",
				Generation: 7, LastRTHash: hashToken("tracked-rt"),
				ChatGPTAccountID: "ws", ChatGPTUserID: "user-ws",
			}
			c.life.Intent = "session"
			c.life.TargetGrant = &TargetGrant{GrantID: "g", Mode: "lease"}
			c.life.Baselines[h] = baseline([]byte(personalLogin), nil)

			var uploads, confirms atomic.Int32
			checkReturn := func(r *http.Request, wiped bool) {
				var in map[string]any
				if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
					t.Error(r.URL.Path, err)
				}
				gen, _ := in["finalGeneration"].(float64)
				if gen == 0 {
					gen, _ = in["generation"].(float64)
				}
				if in["grantId"] != "g" || gen != 7 || in["accountId"] != "a" || wiped && in["wiped"] != true {
					t.Errorf("%s for another login: grant=%v account=%v generation=%v wiped=%v", r.URL.Path, in["grantId"], in["accountId"], gen, in["wiped"])
				}
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/agent/v1/lease/return/receipt":
					status := "returning"
					var gen int64
					if confirms.Load() > 0 {
						status = "returned"
						gen = 7
					}
					_ = json.NewEncoder(w).Encode(store.ReturnReceipt{
						DeviceID: "dev", GrantID: "g", Status: status, FinalGeneration: gen,
					})
				case "/agent/v1/lease/return/upload":
					uploads.Add(1)
					checkReturn(r, false)
					_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "generation": 7})
				case "/agent/v1/lease/return/confirm":
					confirms.Add(1)
					checkReturn(r, true)
					_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
				case "/agent/v1/state":
					_ = json.NewEncoder(w).Encode(map[string]any{"deviceId": "dev", "grants": []any{}, "serverTime": time.Now().UTC().Format(time.RFC3339)})
				default:
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"ok":true}`))
				}
			}))
			defer srv.Close()
			configureLife(t, c, srv.URL)
			c.cfg.DeviceID = "dev"
			c.runCtx, c.ready = t.Context(), true

			app := desktopForTest(c)
			app.refuse = refuseFirst
			c.lifeMu.Lock()
			c.desk.phase = "waiting_cleanup"
			c.lifeMu.Unlock()
			c.mu.Lock()
			c.cloudGrants = nil // deleted account's grant absent from open grants list
			c.mu.Unlock()

			if !c.escalateWaitingCleanup(t.Context(), grantRead{grantsListed, c.identityGen, c.appliedStateRefreshSeq, true}) {
				t.Fatal("expected escalation for missing deleted lease")
			}
			auth := filepath.Join(h, "auth.json")
			if refuseFirst {
				if uploads.Load() != 0 || confirms.Load() != 0 {
					t.Fatal("uploaded return before desktop quit")
				}
				c.lifeMu.Lock()
				hasPending := c.life.PendingReturn != nil && c.life.PendingReturn.GrantID == "g"
				phase := c.desk.phase
				c.lifeMu.Unlock()
				if !hasPending || phase != "waiting_cleanup" {
					t.Fatalf("expected queued PendingReturn during waiting_cleanup, pending=%v phase=%q", hasPending, phase)
				}
				app.refuse = false
				app.running.Store(false)
				c.resumeDesktop(t.Context())
			}
			wantFile(t, auth, personalLogin)
			if uploads.Load() != 1 || confirms.Load() != 1 {
				t.Fatalf("expected 1 upload + 1 confirm for deleted lease return, got uploads=%d confirms=%d", uploads.Load(), confirms.Load())
			}
			c.lifeMu.Lock()
			pr := c.life.PendingReturn
			c.lifeMu.Unlock()
			if pr != nil {
				t.Fatalf("PendingReturn not cleared after late return receipt: %+v", pr)
			}
		})
	}
}
