package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/ninjaz0/oliver-helper-accts/internal/agentusage"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
)

func usageStream(t *testing.T, mode string, broken bool) (*v2Stream, hub.ServerMessage) {
	t.Helper()
	c, _ := newTestCore(t)
	c.DesktopRunning = func() bool { return false }
	second := resolveHome(t.TempDir())
	if broken {
		writeTestFile(t, filepath.Join(second, "config.toml"), "cli_auth_credentials_store =\n")
	}
	c.cfg.CodexHomes = append(c.cfg.CodexHomes, second)
	saveFixture(t, c.configPath(), c.cfg)
	if err := c.initializeLocal(nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.locks.release)
	c.life.Intent = "auto"
	c.initUsageLocked()
	t.Cleanup(c.usage.Stop)
	v := hub.ServerMessage{Type: "activated", ReqID: "initial", ConnID: 8, Decision: "active", GrantID: "g", Mode: mode, AccountID: "a",
		DeviceID: "dev", TenantID: "ten", DeviceSeq: 2, Generation: 3, ServerTime: c.Now().Format(time.RFC3339)}
	var err error
	c.confirm, err = confirmed(v, c.clock())
	if err != nil {
		t.Fatal(err)
	}
	s := &v2Stream{core: c, d: c.daemon, cfg: c.cfg, verified: v, epoch: c.life.Epoch}
	m := v
	m.Type, m.AccessToken, m.RefreshToken = "token_push", "access", "refresh"
	m.IDToken = fakeJWT(`{"https://api.openai.com/auth":{"chatgpt_account_id":"ws","chatgpt_user_id":"user-ws"}}`)
	m.ChatGPTAccountID, m.ChatGPTUserID = "ws", "user-ws"
	return s, m
}

func TestUsageInvalidConfigPreflight(t *testing.T) {
	s, m := usageStream(t, "share", true)
	if _, err := s.apply(t.Context(), m); err == nil {
		t.Fatal("expected second home to fail")
	}
	for _, home := range s.core.cfg.CodexHomes {
		wantAbsent(t, filepath.Join(home, "auth.json"))
		wantAbsent(t, filepath.Join(home, managedMarkerFile))
	}
	if s.core.life.Op != nil || s.core.usageEvidence.Active {
		t.Fatal("invalid config must fail before starting takeover")
	}
}

func TestUsagePartialApplyRollback(t *testing.T) {
	s, m := usageStream(t, "share", false)
	c := s.core
	before := c.usageRev.Load()
	if err := s.checkHomes(); err != nil {
		t.Fatal(err)
	}
	// Simulate a second home changing after preflight. Drive the same journal
	// and writer used by apply without a racy concurrent filesystem mutation.
	if err := c.beginOp("applying", m.GrantID, s.d.Writer.Homes); err != nil {
		t.Fatal(err)
	}
	second := c.cfg.CodexHomes[1]
	// Invalid TOML now fails preflight. A valid, changed store setting
	// still trips the recorded baseline at the per-home commit boundary.
	cfg := filepath.Join(second, "config.toml")
	writeTestFile(t, cfg, "cli_auth_credentials_store = 'keyring'\n")
	s.d.Writer.expected = c.life.Baselines
	_, err := s.d.applyPush(m)
	s.d.Writer.expected = nil
	if err == nil {
		t.Fatal("expected second home to fail")
	}
	if err := os.Remove(cfg); err != nil {
		t.Fatal(err)
	}
	first := c.cfg.CodexHomes[0]
	if marker, err := ReadMarker(first); err != nil || marker.Phase != phaseManaged {
		t.Fatal("first home was never installed", err)
	}
	if c.life.Op == nil || c.usageEvidence.Active || c.usageRev.Load() != before+1 {
		t.Fatal("partial activation", c.usageEvidence)
	}
	if err := c.cleanup(s.d, false); err != nil {
		t.Fatal(err)
	}
	wantAbsent(t, filepath.Join(first, "auth.json"))
	if c.usageEvidence.Active || c.life.Op != nil {
		t.Fatal("rollback incomplete")
	}
}

func TestUsageCommitHeartbeatFreeze(t *testing.T) {
	s, m := usageStream(t, "share", false)
	c := s.core
	if ack, err := s.apply(t.Context(), m); err != nil || !ack.OK {
		t.Fatal(ack, err)
	}
	e := c.usageEvidence
	if !e.Active || e.RunID == "" || e.ChatGPTUserID != "user-ws" || e.TenantID != "ten" || e.GrantID != "g" ||
		!slices.Equal(e.Homes, c.cfg.CodexHomes) || len(e.Homes) != 2 || c.life.Op != nil {
		t.Fatal(e)
	}
	if life, err := loadLifecycle(c.stateDir); err != nil || life.Op != nil {
		t.Fatal(life, err)
	}
	for _, home := range e.Homes {
		if !usageOwnershipProbe(home, e).Owned {
			t.Fatal("missing ownership")
		}
	}
	// Use the real frame validator. grants_updated is a barrier after the ACK.
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	s.d.HeartbeatSec = 50 * time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		var q hub.AgentMessage
		if wsjson.Read(ctx, conn, &q) != nil || q.Type != "heartbeat" {
			return
		}
		reply := map[string]any{"type": "heartbeat_ack", "connId": 8, "reqId": q.ReqID, "grantId": "g", "mode": "share", "deviceSeq": 2, "accountId": "a", "deviceId": "dev", "tenantId": "ten", "generation": 3, "decision": "active", "serverTime": time.Now().Format(time.RFC3339), "endsAt": ""}
		if wsjson.Write(ctx, conn, reply) != nil {
			return
		}
		_ = wsjson.Write(ctx, conn, hub.ServerMessage{Type: "grants_updated"})
		<-ctx.Done()
	}))
	defer srv.Close()
	conn, _, err := websocket.Dial(ctx, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	s.conn = conn
	done := make(chan error, 1)
	go func() { done <- s.active(ctx) }()
wait:
	for {
		select {
		case msg := <-c.eventCh:
			if msg.ev.Kind == "grants_updated" {
				break wait
			}
		case err := <-done:
			t.Fatal(err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	cancel()
	<-done
	next := c.usageEvidence
	if !next.Active || next.Revision != e.Revision || next.StartedAt != e.StartedAt ||
		!next.DeadlineWall.After(e.DeadlineWall) || !next.DeadlineMono.After(e.DeadlineMono) {
		t.Fatal(e, next)
	}
	if err := c.cleanup(s.d, false); err != nil {
		t.Fatal(err)
	}
	s.extendUsage()
	if c.usageEvidence.Active || c.usageEvidence.Revision <= e.Revision {
		t.Fatal(c.usageEvidence)
	}
}

func TestUsageInstalledLeaseAndProbe(t *testing.T) {
	s, m := usageStream(t, "lease", false)
	c := s.core
	if _, err := s.apply(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	c.freezeUsage()
	m.Type = "grant_state"
	if _, err := s.apply(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	e := c.usageEvidence
	if !e.Active || len(e.Homes) != 1 {
		t.Fatal(e)
	}
	h := e.Homes[0]
	if !usageOwnershipProbe(h, e).Owned {
		t.Fatal("unrecognized lease")
	}
	reads := 0
	torn := probeWithMarker(h, e, func(path string) (*ManagedMarker, error) {
		m, err := ReadMarker(path)
		reads++
		if err == nil && reads == 2 {
			m.Generation++
		}
		return m, err
	})
	if reads != 2 || torn.Owned || torn.NonManagedIdentity {
		t.Fatal("torn marker", reads, torn)
	}
	wrong := e
	wrong.ChatGPTUserID = "other"
	if p := usageOwnershipProbe(h, wrong); p.Owned || p.NonManagedIdentity {
		t.Fatal(p)
	}
	marker, err := ReadMarker(h)
	if err != nil {
		t.Fatal(err)
	}
	if err := marker.write(h, phasePreparing); err != nil {
		t.Fatal(err)
	}
	if usageOwnershipProbe(h, e).Owned {
		t.Fatal("accepted preparing marker")
	}
	if err := marker.write(h, phaseManaged); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(h, "auth.json"), "{")
	if p := usageOwnershipProbe(h, e); p.Owned || p.NonManagedIdentity {
		t.Fatal(p)
	}
	writeTestFile(t, filepath.Join(h, "auth.json"), string(personalAuthJSON(t, "private@test", "private", "other", "private-rt")))
	if p := usageOwnershipProbe(h, e); p.Owned || !p.NonManagedIdentity {
		t.Fatal(p)
	}
	if err := os.Remove(filepath.Join(h, managedMarkerFile)); err != nil {
		t.Fatal(err)
	}
	if p := usageOwnershipProbe(h, agentusage.Evidence{}); p.Owned || !p.NonManagedIdentity {
		t.Fatal(p)
	}
}

func TestUsageRotatedLeaseBeforeMarkerUpdate(t *testing.T) {
	s, m := usageStream(t, "lease", false)
	if _, err := s.apply(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	ev := s.core.usageEvidence
	h := ev.Homes[0]
	marker, err := ReadMarker(h)
	if err != nil {
		t.Fatal(err)
	}
	raw := personalAuthJSON(t, "managed@test", ev.ChatGPTAccountID, "new-access", "new-refresh")
	if marker.ownsAuth(raw) || !marker.matchesLease(raw) {
		t.Fatal("expected rotated lease")
	}
	writeTestFile(t, filepath.Join(h, "auth.json"), string(raw))
	if got := usageOwnershipProbe(h, ev); !got.Owned || got.NonManagedIdentity {
		t.Fatal(got)
	}
	unsupported := *marker
	unsupported.Version = 2
	if got := probeWithMarker(h, ev, func(string) (*ManagedMarker, error) { return &unsupported, nil }); got.Owned || got.NonManagedIdentity {
		t.Fatal("unsupported marker", got)
	}
	if got := usageOwnershipProbe(h, agentusage.Evidence{}); got.Owned || got.NonManagedIdentity {
		t.Fatal(got)
	}
	if err := os.Remove(filepath.Join(h, managedMarkerFile)); err != nil {
		t.Fatal(err)
	}
	if got := usageOwnershipProbe(h, ev); got.Owned || got.NonManagedIdentity {
		t.Fatal(got)
	}
}

func TestUsageShutdownDoesNotWaitForStalledWorker(t *testing.T) {
	usual := usageWait
	usageWait = 100 * time.Millisecond
	defer func() { usageWait = usual }()
	c, _ := newTestCore(t)
	c.DesktopRunning = func() bool { return false }
	block, entered := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- c.run(ctx, func() error {
			c.usage.Stop()
			c.usage = agentusage.New(agentusage.Config{StateDir: c.stateDir, HTTPProvider: func() agentusage.HTTPClientSnapshot {
				close(entered)
				<-block
				return agentusage.HTTPClientSnapshot{}
			}})
			deadline := time.Now().Add(time.Minute)
			c.usage.PublishEvidence(agentusage.Evidence{
				Active: true, ServerURL: "https://unit.invalid", TenantID: "tenant", DeviceID: "device",
				GrantID: "grant", AccountID: "acct", ChatGPTAccountID: "cg", ChatGPTUserID: "user",
				DeadlineWall: deadline, DeadlineMono: deadline,
			})
			return nil
		})
	}()
	defer func() {
		close(block)
		if c.usage != nil {
			select {
			case <-c.usage.Done():
			case <-time.After(2 * time.Second):
				t.Error("worker not stopped")
			}
		}
	}()
	if err := c.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("worker never started")
	}
	stop, stopCancel := context.WithTimeout(ctx, 2*time.Second)
	defer stopCancel()
	if err := c.ShutdownLocal(stop); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.usage.Done():
		t.Fatal("worker should still be blocked")
	default:
	}
}

// A worker that only needs a moment has written everything when the Core has
// ended: the directory may be removed or used by the next program then.
func TestUsageWorkerEndsWithTheCore(t *testing.T) {
	c, _ := newTestCore(t)
	c.DesktopRunning = func() bool { return false }
	entered, gate := make(chan struct{}), make(chan struct{})
	open := sync.OnceFunc(func() { close(gate) })
	defer open()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- c.run(ctx, func() error {
			c.usage.Stop()
			c.usage = agentusage.New(agentusage.Config{StateDir: c.stateDir, HTTPProvider: func() agentusage.HTTPClientSnapshot {
				select {
				case <-entered:
				default:
					close(entered)
				}
				<-gate
				return agentusage.HTTPClientSnapshot{}
			}})
			deadline := time.Now().Add(time.Minute)
			c.usage.PublishEvidence(agentusage.Evidence{
				Active: true, ServerURL: "https://unit.invalid", TenantID: "tenant", DeviceID: "device",
				GrantID: "grant", AccountID: "acct", ChatGPTAccountID: "cg", ChatGPTUserID: "user",
				DeadlineWall: deadline, DeadlineMono: deadline,
			})
			return nil
		})
	}()
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("worker never started")
	}
	cancel()
	time.AfterFunc(300*time.Millisecond, open)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.usage.Done():
	default:
		t.Fatal("the core ended before the worker")
	}
}

func TestUsagePreferencesAndDiagnostics(t *testing.T) {
	c, _ := newTestCore(t)
	c.DesktopRunning = func() bool { return false }
	startCore(t, c)
	snap := c.Snapshot()
	if snap.SchemaVersion != 2 || snap.Usage == nil || snap.Config.UsageLegacyEstimation || len(snap.Config.UsageDedicatedHomes) != 0 {
		t.Fatal("bad defaults")
	}
	home := snap.Config.CodexHomes[0]
	update := func(paths []string, legacy bool) error {
		raw, err := json.Marshal(map[string]any{"usageDedicatedHomes": paths, "usageLegacyEstimation": legacy})
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.Call(t.Context(), "update_preferences", raw)
		return err
	}
	if err := update([]string{home}, true); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{t.TempDir(), home + "/.", "", "."} {
		if err := update([]string{bad}, false); err == nil {
			t.Fatal("accepted invalid home", bad)
		}
	}
	snap = c.Snapshot()
	if !snap.Config.UsageLegacyEstimation || !slices.Equal(snap.Config.UsageDedicatedHomes, []string{home}) {
		t.Fatal("invalid update changed preferences")
	}
	snap.Config.UsageDedicatedHomes[0] = "mutated"
	if c.Snapshot().Config.UsageDedicatedHomes[0] != home {
		t.Fatal("mutable config alias")
	}
	secrets := []string{home, filepath.Join(home, "sessions", "private.jsonl"), strings.Repeat("ab", 32), "private prompt", "person@example.invalid", "resp_private_id", "thread_private_id"}
	c.mu.Lock()
	c.lastError = strings.Join(secrets, " ")
	c.logs = append(c.logs, LocalLogEntry{Kind: "login", Detail: c.lastError})
	c.mu.Unlock()
	value, err := c.Call(t.Context(), "export_diagnostics", nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(value)
	if err != nil || !strings.Contains(string(raw), `"usage":{`) {
		t.Fatal(err, string(raw))
	}
	for _, secret := range secrets {
		if strings.Contains(string(raw), secret) {
			t.Fatal("sensitive data in diagnostics")
		}
	}
	if err := update([]string{}, false); err != nil {
		t.Fatal(err)
	}
	cfg := c.Snapshot().Config
	if cfg.UsageLegacyEstimation || len(cfg.UsageDedicatedHomes) > 0 {
		t.Fatal("failed to clear opt-in")
	}
}

func TestUsageHTTPProvider(t *testing.T) {
	c, _ := newTestCore(t)
	configureLife(t, c, "https://example.invalid")
	a, b := c.usageHTTPProvider(), c.usageHTTPProvider()
	if !a.OK || !b.OK || a.Client == b.Client || a.Client.Transport == b.Client.Transport || a.DeviceID != "dev" || a.TenantID != "ten" {
		t.Fatal("shared or invalid client")
	}
	for _, state := range []string{"revoked", "cert_expired", "login_required"} {
		c.connectionState = state
		if c.usageHTTPProvider().OK {
			t.Fatal(state)
		}
	}
	c.connectionState = "disconnected"
	c.unconfirmedServer = true
	if c.usageHTTPProvider().OK {
		t.Fatal("unconfirmed server")
	}
	c.unconfirmedServer = false
	c.cfg.ServerURL = "http://example.invalid"
	if c.usageHTTPProvider().OK {
		t.Fatal("insecure URL")
	}
	c.cfg.ServerURL = "https://example.invalid"
	if err := os.Remove(c.tokenPath); err != nil {
		t.Fatal(err)
	}
	if c.usageHTTPProvider().OK {
		t.Fatal("unenrolled")
	}
}

func TestUsageStaleProcess(t *testing.T) {
	start := time.Date(2026, 12, 21, 11, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		ps           string
		stale, known bool
	}{
		{"Mon Dec 21 10:00:00 2026 /Applications/Codex.app/Contents/MacOS/Codex", true, true},
		{"Mon Dec 21 10:59:59 2026 ChatGPT", true, true},
		{"Mon Dec 21 11:00:01 2026 codex", false, true},
		{"Mon Dec 21 10:59:59 2026 other", false, true},
		{"", true, false}, {"unknown codex", true, false},
	} {
		if stale, known := staleFromPS(tc.ps, start); stale != tc.stale || known != tc.known {
			t.Fatal(tc, stale, known)
		}
	}
}

func TestUsageRefreshKeepsOnlyVerifiedContinuity(t *testing.T) {
	for _, mode := range []string{"share", "lease"} {
		t.Run(mode, func(t *testing.T) {
			s, m := usageStream(t, mode, false)
			c := s.core
			if _, err := s.apply(t.Context(), m); err != nil {
				t.Fatal(err)
			}
			initial := c.usageEvidence
			c.pauseUsage(initial.GrantID)
			if c.usageEvidence.Active || !c.usageEvidence.OpInProgress {
				t.Fatal("expected a suspended observation")
			}
			if mode == "lease" {
				m.Type = "grant_state"
			}
			if _, err := s.apply(t.Context(), m); err != nil {
				t.Fatal(err)
			}
			next := c.usageEvidence
			if !next.Active || next.Revision != initial.Revision+1 || next.DeadlineSteady.IsZero() {
				t.Fatal("unexpected interruption", next.Revision)
			}
			writeTestFile(t, filepath.Join(next.Homes[0], "auth.json"), "{}")
			c.pauseUsage(next.GrantID)
			if c.usageEvidence.OpInProgress || c.usageEvidence.Active || c.usageEvidence.Revision <= next.Revision {
				t.Fatal("unverified refresh")
			}
		})
	}
}
