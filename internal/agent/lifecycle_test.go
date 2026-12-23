package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func lifeWait(t *testing.T, fn func() bool) {
	t.Helper()
	// Slow machines need seconds for the many writes of one step.
	deadline := time.Now().Add(30 * time.Second)
	for !fn() {
		if time.Now().After(deadline) {
			t.Fatal("lifecycle condition not met")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
func saveFixture(t *testing.T, path string, data any) {
	t.Helper()
	b, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	if err = atomicWriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
}
func lifeCall(t *testing.T, c *Core, method, params string) any {
	t.Helper()
	v, err := c.Call(t.Context(), method, json.RawMessage(params))
	if err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	return v
}
func TestLifecycleColdRecovery(t *testing.T) {
	for _, phase := range []string{phasePreparing, phaseManaged, phaseRestoring, "restored", "removed"} {
		t.Run(phase, func(t *testing.T) {
			c, home := newTestCore(t)
			home = resolveHome(home)
			if phase == "removed" {
				home = resolveHome(t.TempDir())
			}
			w := NewCodexWriter([]string{home}, c.stateDir)
			auth := filepath.Join(home, "auth.json")
			writeTestFile(t, auth, personalLogin)
			applyTestGrant(t, w, "g", "share")
			m, _ := ReadMarker(home)
			switch phase {
			case phasePreparing:
				writeTestFile(t, auth, personalLogin)
				if err := m.write(home, phasePreparing); err != nil {
					t.Fatal(err)
				}
			case phaseRestoring, "restored":
				if err := m.write(home, phaseRestoring); err != nil {
					t.Fatal(err)
				}
				if phase == "restored" {
					writeTestFile(t, auth, personalLogin)
					if err := os.Remove(filepath.Join(w.homeStashDir(home), "auth.json.bak")); err != nil {
						t.Fatal(err)
					}
				}
			case "removed":
				l := emptyLife()
				l.Op = &LocalOp{"prior", "applying", "applying", map[string]HomeOpState{home: {GrantID: "g"}}}
				saveFixture(t, filepath.Join(c.stateDir, "lifecycle.json"), l)
			}
			startCore(t, c)
			wantFile(t, auth, personalLogin)
			wantAbsent(t, filepath.Join(home, managedMarkerFile))
			l, err := loadLifecycle(c.stateDir)
			if err != nil || l.Intent != "stopped" || l.Op != nil || len(l.Conflicts) > 0 || !l.Baselines[home].matches([]byte(personalLogin), nil) {
				t.Fatalf("invalid recovery: %v %+v", err, l)
			}
		})
	}
}
func TestLifecycleCorruptionAndSnapshot(t *testing.T) {
	for _, raw := range []string{"{", `{"version":2,"intent":"auto"}`, `null`} {
		c, h := newTestCore(t)
		writeTestFile(t, filepath.Join(h, "auth.json"), personalLogin)
		path := filepath.Join(c.stateDir, "lifecycle.json")
		writeTestFile(t, path, raw)
		if len(c.Snapshot().PersonalAccounts) != 0 {
			t.Fatal("snapshot adopted a login")
		}
		wantAbsent(t, c.personalStash.path)
		stop := startCore(t, c)
		if c.Snapshot().Lifecycle.Phase != "conflict" {
			t.Fatal("corruption ignored")
		}
		if _, err := c.Call(t.Context(), "connect", nil); err == nil {
			t.Fatal("connect allowed")
		}
		_ = stop()
		wantFile(t, path, raw)
		wantAbsent(t, c.personalStash.path)
	}
}
func TestLifecycleHomeLocks(t *testing.T) {
	c, h := newTestCore(t)
	stop := startCore(t, c)
	other, err := NewCore(t.TempDir(), []string{h})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err = other.Run(ctx); err == nil || !strings.Contains(err.Error(), "CODEX_HOME") {
		t.Fatalf("second writer admitted: %v", err)
	}
	_ = stop()
	startCore(t, other)
}
func seedLease(t *testing.T, c *Core, h string) CodexAuthFile {
	t.Helper()
	var doc CodexAuthFile
	if err := json.Unmarshal(personalAuthJSON(t, "lease@test", "ws", "tracked-at", "tracked-rt"), &doc); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(h, "auth.json"), personalLogin)
	if err := c.daemon.Writer.ApplyManagedAuth("g", "a", "lease", 7, doc.Tokens); err != nil {
		t.Fatal(err)
	}
	st := LocalState{Mode: "lease", Generation: 7, GrantID: "g", AccountID: "a", LastRTHash: hashToken("tracked-rt"), ChatGPTAccountID: "ws", ChatGPTUserID: "user-ws"}
	saveFixture(t, c.daemon.stateFilePath(), st)
	return doc
}
func TestLifecycleEvidence(t *testing.T) {
	for _, kind := range []string{"rotation", "missing-user", "new-login", "config", "malformed", "desktop", "park-failure"} {
		t.Run(kind, func(t *testing.T) {
			c, h := newTestCore(t)
			doc := seedLease(t, c, h)
			auth := filepath.Join(h, "auth.json")
			cfg := filepath.Join(h, "config.toml")
			switch kind {
			case "rotation":
				doc.Tokens.RefreshToken = "new-rt"
				saveFixture(t, auth, doc)
			case "new-login":
				doc.Tokens.RefreshToken = "new-rt"
				doc.Tokens.AccessToken = "other-at"
				saveFixture(t, auth, doc)
			case "missing-user":
				doc.Tokens.IDToken = ""
				saveFixture(t, auth, doc)
			case "config":
				writeTestFile(t, cfg, "model = 'mine'\n")
			case "malformed":
				writeTestFile(t, auth, "{")
			case "desktop":
				c.DesktopRunning = func() bool { return true }
			case "park-failure":
				if err := os.Mkdir(c.daemon.offlineParkPath(), 0700); err != nil {
					t.Fatal(err)
				}
			}
			before := readTestFile(t, auth)
			startCore(t, c)
			snap := c.Snapshot()
			if kind == "desktop" {
				if len(snap.Lifecycle.Conflicts) != 0 || snap.Lifecycle.DesktopPhase != "waiting_cleanup" {
					t.Fatal("occupied is not an ownership conflict", snap.Lifecycle)
				}
				wantFile(t, auth, before)
			} else if kind == "rotation" {
				wantFile(t, auth, personalLogin)
				if !strings.Contains(readTestFile(t, c.daemon.offlineParkPath()), "new-rt") || snap.Grant.Generation != 8 {
					t.Fatal("lost rotation")
				}
			} else {
				if snap.Lifecycle.Phase != "conflict" {
					t.Fatal("expected conflict")
				}
				wantFile(t, auth, before)
				wantAbsent(t, c.personalStash.path)
				if kind == "config" {
					wantFile(t, cfg, "model = 'mine'\n")
				}
			}
			b, _ := json.Marshal(snap.Lifecycle)
			for _, secret := range []string{"tracked-rt", "tracked-at", "new-rt", "expectedAuthSha", "configSha", fileSHA256([]byte(before))} {
				if bytes.Contains(b, []byte(secret)) {
					t.Fatal("lifecycle leaked private state")
				}
			}
		})
	}
}

func TestLifecycleDeadline(t *testing.T) {
	start := time.Unix(1000, 0)
	for _, tc := range []struct {
		name         string
		wall, mono   int
		ends         string
		valid, ended bool
	}{
		{"119", 119, 119, "", true, false}, {"120", 120, 120, "", false, false}, {"sleep", 3600, 1, "", false, false}, {"mono", 119, 120, "", false, false}, {"rollback", -1, 1, "", false, false},
		{"short", 4, 4, start.Add(4 * time.Second).Format(time.RFC3339), false, true}, {"offline", 120, 120, start.Add(time.Hour).Format(time.RFC3339), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, err := confirmed(hub.ServerMessage{Decision: "active", ReqID: "r", ConnID: 1, ServerTime: start.Format(time.RFC3339), EndsAt: tc.ends}, sentAt{start, start})
			if err != nil {
				t.Fatal(err)
			}
			now := sentAt{start.Add(time.Duration(tc.wall) * time.Second), start.Add(time.Duration(tc.mono) * time.Second)}
			if a.valid(now) != tc.valid || a.ended(now) != tc.ended {
				t.Fatal("deadline mismatch")
			}
		})
	}
}
func configureLife(t *testing.T, c *Core, server string) {
	c.cfg.ServerURL = server
	c.cfg.InsecureLocal = true
	c.cfg.DeviceID = "dev"
	c.cfg.TenantID = "ten"
	saveFixture(t, c.configPath(), c.cfg)
	writeTestFile(t, c.tokenPath, "fixture")
}
func TestLifecycleReturnOnly(t *testing.T) {
	for _, outcome := range []string{"returned", "lease_lost", "writeback"} {
		t.Run(outcome, func(t *testing.T) {
			c, h := newTestCore(t)
			seedLease(t, c, h)
			var online, confirmed atomic.Bool
			var streams atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "stream") {
					streams.Add(1)
				}
				if !online.Load() {
					w.WriteHeader(503)
					return
				}
				switch filepath.Base(r.URL.Path) {
				case "receipt":
					status := "unknown"
					if outcome == "lease_lost" || confirmed.Load() {
						status = outcome
					}
					json.NewEncoder(w).Encode(map[string]any{"grantId": "g", "deviceId": "dev", "status": status, "finalGeneration": 8})
				case "upload":
					var q hub.AgentMessage
					json.NewDecoder(r.Body).Decode(&q)
					if q.Reason != "stop" || q.RefreshToken != "tracked-rt" {
						t.Error("wrong upload")
					}
					if outcome == "writeback" {
						_ = os.WriteFile(filepath.Join(h, "auth.json"), []byte(`{"changed":true}`), 0600)
					}
					json.NewEncoder(w).Encode(map[string]any{"ok": true, "generation": 8})
				case "confirm":
					var q hub.AgentMessage
					json.NewDecoder(r.Body).Decode(&q)
					if q.Generation != 8 || !q.Wiped || q.Reason != "stop" {
						t.Error("wrong confirmation")
					}
					confirmed.Store(true)
					w.WriteHeader(502)
				}
			}))
			defer srv.Close()
			configureLife(t, c, srv.URL)
			stop := startCore(t, c)
			r := lifeCall(t, c, "stop_hosting", `{"opId":"stop1"}`).(StopResult)
			if !r.LocalCleaned || r.PendingReturn == nil || r.CloudReturned {
				t.Fatalf("bad offline stop %+v", r)
			}
			_ = stop()
			online.Store(true)
			startCore(t, c)
			if c.Snapshot().Lifecycle.Intent != "stopped" {
				t.Fatal("resumed")
			}
			r = lifeCall(t, c, "retry_pending_return", "").(StopResult)
			if streams.Load() != 0 || r.OpID != "stop1" || r.Snapshot.Lifecycle.Epoch != 1 {
				t.Fatal("wrong operation")
			}
			if outcome == "writeback" {
				if confirmed.Load() || r.LocalCleaned {
					t.Fatal("confirmed modified file")
				}
				return
			}
			if r.ReceiptStatus != outcome || r.CloudReturned != (outcome == "returned") {
				t.Fatalf("wrong receipt %s", r.ReceiptStatus)
			}
			wantFile(t, filepath.Join(h, "auth.json"), personalLogin)
		})
	}
}

func TestLifecycleV2(t *testing.T) {
	for _, kind := range []string{"old", "missing-end", "changed", "active", "sync"} {
		t.Run(kind, func(t *testing.T) {
			c, h := newTestCore(t)
			h2 := resolveHome(t.TempDir())
			c.cfg.CodexHomes = append(c.cfg.CodexHomes, h2)
			var activated, synced atomic.Bool
			var seconds atomic.Int64
			now := time.Unix(1000, 0)
			c.Now = func() time.Time { return now.Add(time.Duration(seconds.Load()) * time.Second) }
			c.NowMono = c.Now
			gate := make(chan struct{})
			defer close(gate)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/agent/v1/stream" {
					t.Error("asked for the old protocol")
				}
				if kind == "old" || r.URL.Path != "/agent/v2/stream" {
					w.WriteHeader(404)
					return
				}
				// Stay offline after the expiry: a reconnect would rightly
				// reinstall the login before the test inspects the files.
				if seconds.Load() >= 120 {
					w.WriteHeader(503)
					return
				}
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
					mode, gen := "share", 7
					if kind == "sync" {
						mode = "lease"
						if synced.Load() {
							gen = 8
						}
					}
					if q.Type == "sync_upload" {
						if q.RefreshToken != "rotated" {
							t.Error("wrong restricted upload")
						}
						synced.Store(true)
						wsjson.Write(ctx, conn, hub.ServerMessage{Type: "upload_ack", ReqID: q.ReqID, OK: true, Generation: 8, GrantID: "g", AccountID: "a"})
						continue
					}
					reply := map[string]any{"type": "verify_result", "decision": "active", "reqId": q.ReqID, "grantId": "g", "mode": mode, "accountId": "a", "deviceSeq": 3, "deviceId": "dev", "tenantId": "ten", "generation": gen, "serverTime": now.Format(time.RFC3339), "endsAt": ""}
					if kind == "missing-end" {
						delete(reply, "endsAt")
					}
					if q.Type == "verify" {
						if q.Intent != "resume" {
							t.Error("unexpected interactive")
						}
						if kind == "changed" {
							_ = os.WriteFile(filepath.Join(h2, "auth.json"), []byte(personalLogin), 0600)
						}
						wsjson.Write(ctx, conn, reply)
						continue
					}
					if q.Type != "activate" {
						return
					}
					activated.Store(true)
					reply["type"] = "activated"
					reply["connId"] = 3
					wsjson.Write(ctx, conn, reply)
					push := hub.ServerMessage{Type: "token_push", GrantID: "g", Mode: mode, AccountID: "a", Generation: int64(gen), DeviceSeq: 3, AccessToken: "cloud"}
					if mode == "lease" {
						push.Type = "grant_state"
					}
					wsjson.Write(ctx, conn, push)
					wsjson.Write(ctx, conn, hub.ServerMessage{Type: "ping"})
				}
			}))
			defer srv.Close()
			configureLife(t, c, srv.URL)
			mode := "share"
			if kind == "sync" {
				mode = "lease"
				doc := seedLease(t, c, h)
				doc.Tokens.RefreshToken = "rotated"
				saveFixture(t, filepath.Join(h, "auth.json"), doc)
			}
			l := emptyLife()
			l.Intent = "auto"
			l.TargetGrant = &TargetGrant{srv.URL, "ten", "dev", "g", mode}
			saveFixture(t, filepath.Join(c.stateDir, "lifecycle.json"), l)
			unsub := c.Subscribe(func(string, any) { <-gate })
			defer unsub()
			startCore(t, c)
			switch kind {
			case "old":
				lifeWait(t, func() bool { return c.Snapshot().Lifecycle.ServerUpgradeRequired })
			case "missing-end":
				lifeWait(t, func() bool { return c.Snapshot().LastError != "" })
			case "changed":
				lifeWait(t, func() bool { return c.Snapshot().Lifecycle.Phase == "conflict" })
			default:
				lifeWait(t, func() bool { return c.Snapshot().ActiveAccount.Source == "cloud" })
				if kind == "sync" && !synced.Load() {
					t.Fatal("activated without sync")
				}
				seconds.Store(119)
				time.Sleep(150 * time.Millisecond)
				if c.Snapshot().Lifecycle.Phase != "active" {
					t.Fatal("early expiry")
				}
				seconds.Store(120)
				lifeWait(t, func() bool { return c.Snapshot().Grant.OfflineWiped })
				if mode == "lease" {
					wantFile(t, filepath.Join(h, "auth.json"), personalLogin)
				} else {
					wantAbsent(t, filepath.Join(h, "auth.json"))
				}
				return
			}
			if activated.Load() {
				t.Fatal("unsafe activation")
			}
			wantAbsent(t, filepath.Join(h, "auth.json"))
		})
	}
}

func TestLifecycleBackgroundIgnoresLegacyShutdown(t *testing.T) {
	c, _ := newTestCore(t)
	c.HostMode = "background"
	startCore(t, c)
	lifeCall(t, c, "set_hosting_intent", `{"intent":"auto"}`)
	s := lifeCall(t, c, "prepare_shutdown", "").(LocalSnapshot)
	if !c.Ready() || s.Lifecycle.Intent != "auto" {
		t.Fatal("legacy shutdown stopped agent")
	}
	if err := c.ShutdownLocal(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := c.ShutdownLocal(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// Exercise the real frame matcher, including a delayed reply from another
// connection and a shortened grant on an otherwise healthy socket.
func TestLifecycleHeartbeat(t *testing.T) {
	for _, kind := range []string{"ping", "stale", "matching", "shortened", "expired"} {
		t.Run(kind, func(t *testing.T) {
			c, _ := newTestCore(t)
			var elapsed atomic.Int64
			base := time.Unix(10_000, 0)
			c.Now = func() time.Time { return base.Add(time.Duration(elapsed.Load()) * time.Second) }
			c.NowMono = c.Now
			d := c.daemon
			d.HeartbeatSec = 25 * time.Millisecond
			c.life.Intent = "auto"
			v := hub.ServerMessage{Type: "activated", ReqID: "initial", ConnID: 8, Decision: "active", GrantID: "g", Mode: "share", AccountID: "a", DeviceID: "dev", TenantID: "ten", DeviceSeq: 2, Generation: 3, ServerTime: base.Format(time.RFC3339)}
			c.confirm, _ = confirmed(v, c.clock())
			elapsed.Store(60)
			processed := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer conn.CloseNow()
				var req hub.AgentMessage
				if wsjson.Read(r.Context(), conn, &req) != nil || req.Type != "heartbeat" {
					return
				}
				msg := map[string]any{"type": "heartbeat_ack", "connId": 8, "reqId": req.ReqID, "grantId": "g", "mode": "share", "deviceSeq": 2, "accountId": "a", "deviceId": "dev", "tenantId": "ten", "generation": 3, "decision": "active", "serverTime": c.Now().Format(time.RFC3339), "endsAt": ""}
				switch kind {
				case "ping":
					msg["type"] = "ping"
				case "stale":
					msg["connId"] = 7
				case "expired":
					msg["endsAt"] = msg["serverTime"]
				case "shortened":
					msg["endsAt"] = c.Now().Add(5 * time.Second).Format(time.RFC3339)
				}
				wsjson.Write(r.Context(), conn, msg)
				wsjson.Write(r.Context(), conn, hub.ServerMessage{Type: "grants_updated"})
				<-processed
			}))
			defer srv.Close()
			defer close(processed)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			conn, _, err := websocket.Dial(ctx, srv.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.CloseNow()
			s := v2Stream{core: c, d: d, conn: conn, verified: v}
			done := make(chan error, 1)
			go func() { done <- s.active(ctx) }()
			if kind == "expired" {
				if err := <-done; err != errVerdict {
					t.Fatalf("expired grant: %v", err)
				}
				return
			}
			select {
			case <-ctx.Done():
				t.Fatal("heartbeat timeout")
			case <-c.eventCh:
			}
			cancel()
			<-done
			deadline := 120
			if kind == "matching" {
				deadline = 180
			} else if kind == "shortened" {
				deadline = 65
			}
			if got := c.confirm.deadlineWall.Sub(base); got != time.Duration(deadline)*time.Second {
				t.Fatalf("deadline %v", got)
			}
		})
	}
}

func TestLifecyclePendingNewerThanMarker(t *testing.T) {
	c, h := newTestCore(t)
	doc := seedLease(t, c, h)
	p := hub.AgentMessage{Type: "rt_upload", GrantID: "g", AccountID: "a", Generation: 8, ChatGPTUserID: "user-ws", ChatGPTAccountID: "ws", IDToken: doc.Tokens.IDToken, AccessToken: "newer-at", RefreshToken: "newer-rt"}
	saveFixture(t, c.daemon.pendingPath(), p)
	startCore(t, c)
	wantFile(t, filepath.Join(h, "auth.json"), personalLogin)
	if !strings.Contains(readTestFile(t, c.daemon.offlineParkPath()), "newer-rt") {
		t.Fatal("parked older credentials over pending upload")
	}
}

func TestVoluntaryReturnRequiresLocalCleanup(t *testing.T) {
	c, home := newTestCore(t)
	var stopped atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/agent/v1/stop" {
			stopped.Store(true)
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	configureLife(t, c, srv.URL)
	startCore(t, c)
	writeTestFile(t, filepath.Join(home, managedMarkerFile), "unknown")
	if _, err := c.Call(t.Context(), "voluntary_return", nil); err == nil || !stopped.Load() || len(c.Snapshot().Lifecycle.Conflicts) == 0 {
		t.Fatalf("cloud acknowledgement must not mask a local conflict: %v", err)
	}
}

// The one rule for every place that meets an auth.json without a marker.
func TestIsLocalLogin(t *testing.T) {
	c, _ := newTestCore(t)
	st := LocalState{LastRTHash: hashToken("leased")}
	token := func(rt string) string { return `{"tokens":{"access_token":"at","refresh_token":"` + rt + `"}}` }
	c.personalStash.stateDir = c.stateDir
	saveFixture(t, filepath.Join(c.stateDir, "pending-upload.json"), hub.AgentMessage{Type: "rt_upload", RefreshToken: "queued"})
	for _, tc := range []struct {
		auth  string
		local bool
		added bool // also as a new directory, which has no state to compare with
	}{
		{personalLogin, true, true},
		{`{"auth_mode":"apikey","OPENAI_API_KEY":"sk-test"}`, true, true},
		{`{"tokens":null}`, true, true},
		{`{}`, true, true},
		{token(vault.PlaceholderRefreshToken), false, false},
		{token(" " + vault.PlaceholderRefreshToken + `\n`), false, false},
		{token("leased"), false, true},
		{token(" leased "), false, true},
		{token("queued"), false, false},
		{`{"tokens":`, false, false},
		{``, false, false},
	} {
		if c.isLocalLogin([]byte(tc.auth), st) != tc.local {
			t.Errorf("%q: want %v", tc.auth, tc.local)
		}
		home := t.TempDir()
		writeTestFile(t, filepath.Join(home, "auth.json"), tc.auth)
		if err := c.lockNewHomes([]string{home}); (err == nil) != tc.added {
			t.Errorf("adding a directory with %q: %v", tc.auth, err)
		}
	}
	if !c.isLocalLogin(nil, st) {
		t.Error("no file at all")
	}
	c.locks.release()
}

// halfDone is a computer where hosting stopped at some step, after which there
// is no auth.json. The original is in the backup.
func halfDone(t *testing.T, phase string, known bool) (c *Core, w *CodexWriter, home, auth string) {
	t.Helper()
	c, home = newTestCore(t)
	home = resolveHome(home)
	w = NewCodexWriter([]string{home}, c.stateDir)
	auth = filepath.Join(home, "auth.json")
	writeTestFile(t, auth, personalLogin)
	applyTestGrant(t, w, "g", "share")
	m, err := ReadMarker(home)
	if err == nil {
		err = errors.Join(m.write(home, phase), os.Remove(auth))
	}
	if err != nil {
		t.Fatal(err)
	}
	if known {
		l := emptyLife()
		l.Conflicts[home] = HomeConflict{Path: home, Reason: changedLogin}
		saveFixture(t, filepath.Join(c.stateDir, "lifecycle.json"), l)
	}
	return c, w, home, auth
}

func TestLostLoginGoesBack(t *testing.T) {
	const mine = `{"tokens":{"account_id":"other","refresh_token":"signed in just now"}}`
	for _, known := range []bool{false, true} {
		c, w, home, auth := halfDone(t, phaseRestoring, known)
		startCore(t, c)
		wantFile(t, auth, personalLogin)
		wantAbsent(t, filepath.Join(home, managedMarkerFile))
		if n := len(c.Snapshot().Lifecycle.Conflicts); n != 0 {
			t.Fatal(known, n)
		}

		// The person is faster.
		c, w, home, auth = halfDone(t, phaseRestoring, known)
		c.beforeWrite = func(p string) error {
			if p == auth {
				writeTestFile(t, auth, mine)
			}
			return nil
		}
		startCore(t, c)
		wantFile(t, auth, mine)
		wantFile(t, filepath.Join(w.homeStashDir(home), "auth.json.bak"), personalLogin)
		c.lifeMu.Lock()
		c.beforeWrite, c.daemon.Writer.beforeWrite = nil, nil
		c.lifeMu.Unlock()
		lifeCall(t, c, "resolve_conflict", `{"action":"recheck"}`)
		wantFile(t, auth, mine)
		if n := len(c.Snapshot().Lifecycle.Conflicts); n != 0 {
			t.Fatal(known, n)
		}
	}
	// The last check and the write are two steps.
	path := filepath.Join(t.TempDir(), "auth.json")
	writeTestFile(t, path, mine)
	if err := atomicCreateFile(path, []byte(personalLogin)); err == nil {
		t.Fatal("wrote over a login")
	}
	wantFile(t, path, mine)
}

// Without auth.json nobody can tell a sign-out from a lost file. It stays like
// that until the person signs in, and then every way out works.
func TestPersonSignsInAfterAConflict(t *testing.T) {
	const mine = `{"tokens":{"account_id":"other","refresh_token":"new"}}`
	for _, phase := range []string{phasePreparing, phaseManaged} {
		for _, login := range []string{mine, personalLogin, `{"OPENAI_API_KEY":"mine"}`} {
			for _, way := range []string{"restart", "recheck", "keep_local"} {
				c, w, home, auth := halfDone(t, phase, false)
				backup := filepath.Join(w.homeStashDir(home), "auth.json.bak")
				stop := startCore(t, c)
				again := func() {
					t.Helper()
					if way != "restart" {
						lifeCall(t, c, "resolve_conflict", `{"action":"`+way+`"}`)
						return
					}
					_ = stop()
					next, err := NewCore(c.stateDir, []string{home})
					if err != nil {
						t.Fatal(err)
					}
					c, stop = next, startCore(t, next)
				}
				again()
				if n := len(c.Snapshot().Lifecycle.Conflicts); n != 1 {
					t.Fatal(phase, way, "took a side", n)
				}
				wantAbsent(t, auth)
				wantFile(t, backup, personalLogin)

				writeTestFile(t, auth, login)
				again()
				s := c.Snapshot().Lifecycle
				if len(s.Conflicts) != 0 || s.Intent != "stopped" {
					t.Fatal(phase, way, s)
				}
				wantFile(t, auth, login)
				wantAbsent(t, filepath.Join(home, managedMarkerFile))
				kept, _ := filepath.Glob(w.homeStashDir(home) + "-previous-*/originals/auth.json.bak")
				if login != personalLogin && (len(kept) != 1 || readTestFile(t, kept[0]) != personalLogin) {
					t.Fatal(phase, way, "lost the backup", kept)
				}
			}
		}
	}
}
