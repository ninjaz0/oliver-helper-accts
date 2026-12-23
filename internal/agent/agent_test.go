package agent_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/scheduler"
	"github.com/ninjaz0/oliver-helper-accts/internal/server"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/testutil/lease"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func fakeJWT(email string, exp int64) string {
	h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`))
	b, _ := json.Marshal(map[string]any{
		"email": email,
		"exp":   exp,
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "cg-100",
			"chatgpt_user_id":    "usr-100",
			"chatgpt_plan_type":  "plus",
		},
	})
	return h + "." + base64.RawURLEncoding.EncodeToString(b) + ".sig"
}

func TestCodexWriterStashConfigAndRestore(t *testing.T) {
	codexHome := filepath.Join(t.TempDir(), ".codex")
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(codexHome, 0700); err != nil {
		t.Fatal(err)
	}

	origAuth := `{"auth_mode":"chatgpt","tokens":{"access_token":"personal-at","refresh_token":"personal-rt"}}`
	origCfg := "model = \"gpt-5\"\n[profiles.work]\ncli_auth_credentials_store = \"keyring\"\n"
	os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(origAuth), 0600)
	os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte(origCfg), 0600)

	w := agent.NewCodexWriter([]string{codexHome}, stateDir)

	// Apply Mode A managed auth -> must force placeholder RT & top-level cli_auth_credentials_store = "file"
	if err := w.ApplyManagedAuth("grt_1", "acc_1", "share", 1, agent.CodexAuthTokens{
		IDToken:      "id-1",
		AccessToken:  "managed-at-1",
		RefreshToken: "SHOULD_BE_SCRUBBED",
		AccountID:    "cg-100",
	}); err != nil {
		t.Fatal(err)
	}

	// Verify auth.json content & 0600 mode
	authPath := filepath.Join(codexHome, "auth.json")
	info, err := os.Stat(authPath)
	if err != nil || !agent.PrivateFileForTest(authPath, info) {
		t.Fatalf("expected private auth.json, got err=%v info=%v", err, info)
	}
	live, _, err := w.ReadPrimaryAuth()
	if err != nil {
		t.Fatal(err)
	}
	if live.Tokens.RefreshToken != vault.PlaceholderRefreshToken || live.Tokens.AccessToken != "managed-at-1" {
		t.Fatalf("Mode A auth.json wrong: %+v", live)
	}

	// Verify top-level config.toml setting before [profiles.work]
	cfgRaw, _ := os.ReadFile(filepath.Join(codexHome, "config.toml"))
	cfgStr := string(cfgRaw)
	topIdx := strings.Index(cfgStr, `cli_auth_credentials_store = "file"`)
	secIdx := strings.Index(cfgStr, `[profiles.work]`)
	if topIdx < 0 || secIdx < 0 || topIdx > secIdx {
		t.Fatalf("expected top-level cli_auth_credentials_store = \"file\" before [profiles.work], got:\n%s", cfgStr)
	}

	// Wipe and restore -> personal auth.json & config.toml must return intact!
	restored, err := w.WipeAndRestore()
	if err != nil || !restored {
		t.Fatalf("WipeAndRestore failed: restored=%v err=%v", restored, err)
	}
	gotAuth, _ := os.ReadFile(filepath.Join(codexHome, "auth.json"))
	gotCfg, _ := os.ReadFile(filepath.Join(codexHome, "config.toml"))
	if string(gotAuth) != origAuth || string(gotCfg) != origCfg {
		t.Fatalf("stash restore mismatch!\nauth=%q\ncfg=%q", string(gotAuth), string(gotCfg))
	}
}

func TestEndToEndDaemonModeAAndModeBWatcher(t *testing.T) {
	now := time.Now().UTC()
	var seq atomic.Int32
	fakeOAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := seq.Add(1)
		json.NewEncoder(w).Encode(map[string]any{
			"access_token":  fakeJWT("pro@example.com", now.Add(6*time.Hour).Unix()),
			"refresh_token": "rt-server-" + string(rune('0'+n)),
			"id_token":      fakeJWT("pro@example.com", now.Add(6*time.Hour).Unix()),
			"expires_in":    21600,
		})
	}))
	defer fakeOAuth.Close()

	key := make([]byte, 32)
	rand.Read(key)
	v, _ := vault.New(key)
	st, err := store.Open(filepath.Join(t.TempDir(), "e2e.db"), v)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	oa := oauth.NewClient()
	oa.AuthBaseURL = fakeOAuth.URL
	oa.ChatGPTBaseURL = fakeOAuth.URL
	h := hub.New()
	coord := scheduler.New(st, oa, h, scheduler.DefaultConfig())
	srv := server.New(st, oa, coord, h, server.Config{AdminKey: "admin-key-12345678901234567890"})

	agentTS := httptest.NewUnstartedServer(srv.AgentHandler())
	agentTS.TLS = server.AgentTLSConfig()
	agentTS.StartTLS()
	defer agentTS.Close()

	tenID, _ := st.CreateTenant(store.TenantInput{Username: store.NewID("u"), Password: "password-123456", Name: "E2E租户", MaxDevices: 5, MaxSharedGrants: 5, MaxLeases: 2}, "platform")
	accID, _, _, _ := st.UpsertAccount(store.AccountUpsertInput{
		Label: "E2E号", Email: "pro@example.com", ChatGPTAccountID: "cg-100", PlanType: "plus",
		ATExpiresAt: now.Add(4 * time.Hour).Unix(),
		Bundle:      vault.TokenBundle{AccessToken: fakeJWT("pro@example.com", now.Add(4*time.Hour).Unix()), RefreshToken: "rt-seed", IDToken: fakeJWT("pro@example.com", now.Add(4*time.Hour).Unix()), ChatGPTAccountID: "cg-100"},
		Actor:       "platform",
	})
	code, _, _ := st.CreateEnrollmentCode(tenID, "", "platform")

	stateDir := filepath.Join(t.TempDir(), "agent-state")
	codexHome := filepath.Join(t.TempDir(), ".codex")
	os.MkdirAll(codexHome, 0700)
	personalAuth := `{"auth_mode":"chatgpt","tokens":{"access_token":"my-own-at","refresh_token":"my-own-rt"}}`
	os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(personalAuth), 0600)

	cert, _, err := agent.LoadOrCreateIdentity(filepath.Join(stateDir, "device.pem"), true)
	if err != nil {
		t.Fatal(err)
	}
	tlsCfg := agentTS.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	tlsCfg.Certificates = []tls.Certificate{cert}
	tlsCfg.MinVersion = tls.VersionTLS13
	hc := &http.Client{Transport: &http.Transport{TLSClientConfig: tlsCfg}}

	devID, _, err := agent.Enroll(context.Background(), agentTS.URL, hc, code, "E2E-Mac", []string{codexHome})
	if err != nil {
		t.Fatal(err)
	}

	d := agent.NewDaemon(agentTS.URL, hc, stateDir, []string{codexHome})
	d.WatchPeriod = 80 * time.Millisecond
	d.HeartbeatSec = 500 * time.Millisecond
	d.PullCheckSec = 500 * time.Millisecond

	runCtx, stopDaemon := context.WithCancel(context.Background())
	daemonDone := make(chan error, 1)
	go func() { daemonDone <- d.Run(runCtx) }()
	defer func() {
		stopDaemon()
		<-daemonDone
	}()

	waitFor := func(desc string, cond func() bool) {
		t.Helper()
		dl := time.Now().Add(4 * time.Second)
		for time.Now().Before(dl) {
			if cond() {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for: %s", desc)
	}

	waitFor("device online", func() bool { return h.IsOnline(devID) })

	// 1. Mode A Share -> daemon writes auth.json with placeholder RT
	gA, _, _, err := coord.IssueGrant(context.Background(), accID, devID, store.GrantShare, "", 60, "platform")
	if err != nil {
		t.Fatal(err)
	}
	waitFor("Mode A auth.json written", func() bool {
		live, _, err := d.Writer.ReadPrimaryAuth()
		return err == nil && live.Tokens.RefreshToken == vault.PlaceholderRefreshToken
	})

	// Release Mode A -> server wipes -> daemon restores personal auth.json
	_, _, _ = st.ReleaseGrant(gA.ID, "", false, "platform")
	h.Send(devID, hub.ServerMessage{Type: "wipe", GrantID: gA.ID, AccountID: accID, Reason: "test wipe"})
	waitFor("personal auth.json restored after Mode A wipe", func() bool {
		b, err := os.ReadFile(filepath.Join(codexHome, "auth.json"))
		return err == nil && string(b) == personalAuth
	})
	// The released account is reconfigured for Mode B before it can be leased.
	if err := st.UpdateAccountMetaWithMode(accID, "E2E号", "", store.GrantLease, 1, nil, "platform"); err != nil {
		t.Fatal(err)
	}

	// 2. Mode B Lease -> daemon receives real RT -> simulate Codex self-rotating RT on disk -> server receives backup!
	gB := lease.Issue(t, st, coord, accID, devID, 60)
	waitFor("Mode B real RT written to disk", func() bool {
		live, _, err := d.Writer.ReadPrimaryAuth()
		return err == nil && live.Tokens.RefreshToken == "rt-server-1"
	})

	// Simulate Codex rotating auth.json locally on the leased device!
	rotatedDoc := agent.CodexAuthFile{
		AuthMode: "chatgpt",
		Tokens: agent.CodexAuthTokens{
			IDToken:      fakeJWT("pro@example.com", now.Add(8*time.Hour).Unix()),
			AccessToken:  fakeJWT("pro@example.com", now.Add(8*time.Hour).Unix()),
			RefreshToken: "rt-codex-self-rotated-999",
			AccountID:    "cg-100",
		},
		LastRefresh: time.Now().UTC().Format(time.RFC3339),
	}
	rotBytes, _ := json.MarshalIndent(rotatedDoc, "", "  ")
	os.WriteFile(filepath.Join(codexHome, "auth.json"), rotBytes, 0600)

	waitFor("server vault updated with Codex rotated RT", func() bool {
		_, tok, err := st.GetAccountTokens(accID)
		return err == nil && tok.RefreshToken == "rt-codex-self-rotated-999"
	})

	// The v1.1 two-phase exchange is exercised against a scripted gateway below.
	if got := d.CurrentState(); got.GrantID != gB.ID || got.Mode != store.GrantLease {
		t.Fatalf("unexpected local lease after RT backup: %+v", got)
	}
}

const personalAuth = `{"auth_mode":"chatgpt","tokens":{"account_id":"personal","access_token":"private-at","refresh_token":"private-rt"}}`

func identityToken(account, user string) string {
	body, _ := json.Marshal(map[string]any{
		"exp":                         time.Now().Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]string{"chatgpt_account_id": account, "chatgpt_user_id": user},
	})
	return "header." + base64.RawURLEncoding.EncodeToString(body) + ".sig"
}

func leasePush() hub.ServerMessage {
	jwt := identityToken("cg", "user")
	return hub.ServerMessage{
		Type: "token_push", Mode: store.GrantLease, GrantID: "lease", AccountID: "acc", Generation: 7,
		IDToken: jwt, AccessToken: jwt, RefreshToken: "lease-rt",
	}
}

func grantMessage(kind string) hub.ServerMessage {
	return hub.ServerMessage{Type: kind, Mode: store.GrantLease, GrantID: "lease", AccountID: "acc", Generation: 7}
}

func authFixture(t *testing.T, account, user, rt string) []byte {
	t.Helper()
	jwt := identityToken(account, user)
	raw, err := json.Marshal(agent.CodexAuthFile{
		AuthMode: "chatgpt",
		Tokens:   agent.CodexAuthTokens{IDToken: jwt, AccessToken: jwt, AccountID: account, RefreshToken: rt},
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func writeAuth(t *testing.T, d *agent.Daemon, account, user, rt string) {
	t.Helper()
	if err := d.ReplaceLoginForTest(authFixture(t, account, user, rt), false); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func requireAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s to be absent, got %v", path, err)
	}
}

func eventually(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for agent")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type daemonRun struct {
	cancel context.CancelFunc
	done   chan struct{}
	err    error
}

func startDaemon(t *testing.T, d *agent.Daemon) *daemonRun {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	run := &daemonRun{cancel: cancel, done: make(chan struct{})}
	go func() {
		run.err = d.Run(ctx)
		close(run.done)
	}()
	t.Cleanup(func() { run.stop(t) })
	return run
}

func (run *daemonRun) wait(t *testing.T) error {
	t.Helper()
	select {
	case <-run.done:
		return run.err
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not terminate")
		return nil
	}
}

func (run *daemonRun) stop(t *testing.T) {
	t.Helper()
	run.cancel()
	run.wait(t)
}

type gateway struct {
	t                        *testing.T
	d                        *agent.Daemon
	conn                     *websocket.Conn
	run                      *daemonRun
	home, dir, auth, pending string
}

func newGateway(t *testing.T, home, dir string, watch time.Duration, opts ...func(*agent.Daemon)) *gateway {
	t.Helper()
	if home == "" {
		home, dir = t.TempDir(), t.TempDir()
		if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(personalAuth), 0600); err != nil {
			t.Fatal(err)
		}
	}
	links := make(chan *websocket.Conn, 1)
	var accepted atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/v1/stream" || accepted.Swap(true) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		links <- conn
	}))
	t.Cleanup(ts.Close)
	d := agent.NewDaemon(ts.URL, ts.Client(), dir, []string{home})
	d.WatchPeriod, d.HeartbeatSec, d.PullCheckSec = watch, 50*time.Millisecond, 40*time.Millisecond
	for _, opt := range opts {
		opt(d)
	}
	g := &gateway{
		t: t, d: d, home: home, dir: dir, auth: filepath.Join(home, "auth.json"),
		pending: filepath.Join(dir, "pending-upload.json"), run: startDaemon(t, d),
	}
	select {
	case g.conn = <-links:
		t.Cleanup(func() { g.conn.CloseNow() })
	case <-g.run.done:
		t.Fatalf("daemon exited during dial: %v", g.run.err)
	case <-time.After(5 * time.Second):
		t.Fatal("stream not connected")
	}
	return g
}

func (g *gateway) send(msg hub.ServerMessage) {
	g.t.Helper()
	ctx, cancel := context.WithTimeout(g.t.Context(), 4*time.Second)
	defer cancel()
	if err := wsjson.Write(ctx, g.conn, msg); err != nil {
		g.t.Fatal(err)
	}
}

func (g *gateway) receive(kind string) hub.AgentMessage {
	g.t.Helper()
	ctx, cancel := context.WithTimeout(g.t.Context(), 4*time.Second)
	defer cancel()
	for {
		var m hub.AgentMessage
		if err := wsjson.Read(ctx, g.conn, &m); err != nil {
			g.t.Fatalf("waiting for %s: %v", kind, err)
		}
		if m.Type == "heartbeat" && kind != m.Type {
			continue
		}
		if m.Type != kind {
			g.t.Fatalf("expected %s, got %s (error=%s)", kind, m.Type, m.Error)
		}
		return m
	}
}

func (g *gateway) push(msg hub.ServerMessage) {
	g.t.Helper()
	g.send(msg)
	ack := g.receive("ack")
	if !ack.OK || ack.GrantID != msg.GrantID || ack.Generation != msg.Generation {
		g.t.Fatalf("unexpected push ack: %+v", ack)
	}
}

// A stale wipe is a round trip through the actor without modifying this lease.
func (g *gateway) barrier() {
	g.t.Helper()
	g.send(hub.ServerMessage{Type: "wipe", GrantID: "other"})
	if ack := g.receive("wipe_ack"); !ack.Wiped || ack.GrantID != "other" {
		g.t.Fatalf("bad stale wipe reply: %+v", ack)
	}
}

func (g *gateway) assertRestored() {
	g.t.Helper()
	st := g.d.CurrentState()
	if p := st.PendingWipeAck; p != nil {
		if p.Type != "wipe_ack" && p.Type != "return_ack" {
			g.t.Fatal("invalid cleanup receipt")
		}
		st.PendingWipeAck = nil
	}
	if string(readFile(g.t, g.auth)) != personalAuth || st != (agent.LocalState{}) {
		g.t.Fatal("personal auth or local state not restored")
	}
	requireAbsent(g.t, g.pending)
}

func assertTokenFree(t *testing.T, reply hub.AgentMessage) {
	t.Helper()
	if reply.RefreshToken != "" || reply.IDToken != "" || reply.AccessToken != "" {
		t.Fatalf("%s contained credentials", reply.Type)
	}
}

func TestStreamReturnAndDuplicateCommands(t *testing.T) {
	g := newGateway(t, "", "", time.Hour)
	g.push(leasePush())
	if st := g.d.CurrentState(); st.ChatGPTAccountID != "cg" || st.ChatGPTUserID != "user" {
		t.Fatal("missing JWT identity fallback")
	}
	writeAuth(t, g.d, "cg", "user", "final-rt")
	g.send(grantMessage("lease_return"))
	up := g.receive("return_upload")
	if up.RefreshToken != "final-rt" || up.Generation != 8 || up.ChatGPTUserID != "user" || !g.d.CurrentState().Returning {
		t.Fatal("did not stage final rotation")
	}
	ack := grantMessage("return_uploaded")
	ack.Generation = up.Generation
	g.send(ack)
	g.barrier()
	if !bytes.Contains(readFile(t, g.auth), []byte("final-rt")) || !g.d.CurrentState().Returning {
		t.Fatal("failed phase 1 wiped the lease")
	}
	// A delayed acknowledgement for a backup cannot consume a return upload.
	backupAck := ack
	backupAck.Type, backupAck.OK = "upload_ack", true
	g.send(backupAck)
	g.barrier()
	if !bytes.Contains(readFile(t, g.pending), []byte("return_upload")) {
		t.Fatal("lost pending return")
	}
	ack.OK = true
	g.send(ack)
	reply := g.receive("return_ack")
	assertTokenFree(t, reply)
	if !reply.Wiped || !reply.RestoredBackup || reply.Generation != 8 {
		t.Fatalf("wrong return confirmation: %+v", reply)
	}
	g.assertRestored()
	g.send(ack)
	g.send(hub.ServerMessage{Type: "lease_return"})
	for _, kind := range []string{"lease_return", "wipe", "wipe", "lease_return"} {
		g.send(grantMessage(kind))
		want := "wipe_ack"
		if kind == "lease_return" {
			want = "return_ack"
		}
		reply = g.receive(want)
		assertTokenFree(t, reply)
		if !reply.Wiped || reply.RestoredBackup {
			t.Fatalf("duplicate %s not idempotent", kind)
		}
		g.assertRestored()
	}
}

func TestStreamWipeFailureAndRetry(t *testing.T) {
	for _, kind := range []string{"wipe", "lease_return"} {
		t.Run(kind, func(t *testing.T) {
			g := newGateway(t, "", "", time.Hour)
			g.push(leasePush())
			req := grantMessage(kind)
			replyType := "wipe_ack"
			if kind == "lease_return" {
				state := grantMessage("grant_state")
				state.Status = store.GrantStatusReturning
				g.send(state)
				g.receive("return_upload")
				// A rotation between phase 1 and its ACK must be committed too.
				writeAuth(t, g.d, "cg", "user", "even-newer")
				req.Type, req.OK = "return_uploaded", true
				g.send(req)
				if up := g.receive("return_upload"); up.Generation != 8 || up.RefreshToken != "even-newer" {
					t.Fatal("missed rotation during phase 1")
				}
				g.send(req)
				g.barrier()
				req.Generation, replyType = 8, "return_ack"
			}
			cfg := filepath.Join(g.home, "config.toml")
			if err := os.Rename(cfg, cfg+".orig"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(cfg, 0700); err != nil {
				t.Fatal(err)
			}
			g.send(req)
			ack := g.receive(replyType)
			if ack.Wiped || ack.Error == "" || g.d.CurrentState().GrantID != "lease" {
				t.Fatalf("claimed success on failed restore: %+v", ack)
			}
			if err := os.Remove(cfg); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(cfg+".orig", cfg); err != nil {
				t.Fatal(err)
			}
			if kind == "lease_return" {
				g.run.stop(t)
				g = newGateway(t, g.home, g.dir, 10*time.Millisecond)
				req = grantMessage("lease_return")
			}
			g.send(req)
			ack = g.receive(replyType)
			assertTokenFree(t, ack)
			if !ack.Wiped {
				t.Fatalf("restore retry failed: %v", ack.Error)
			}
			g.assertRestored()
		})
	}
}

func TestLeaseRefusesForeignLogin(t *testing.T) {
	for _, tc := range []struct{ account, user string }{{"different", "user"}, {"cg", "different"}, {"", "user"}, {"cg", "user"}} {
		t.Run(tc.account+"-"+tc.user, func(t *testing.T) {
			g := newGateway(t, "", "", 10*time.Millisecond)
			g.push(leasePush())
			removeMarker := tc.account == "cg" && tc.user == "user"
			if err := g.d.ReplaceLoginForTest(authFixture(t, tc.account, tc.user, "private-rt"), removeMarker); err != nil {
				t.Fatal(err)
			}
			foreign := readFile(t, g.auth)
			g.receive("heartbeat")
			g.receive("heartbeat")
			state := grantMessage("grant_state")
			state.RequestUpload = true
			g.send(state)
			g.send(grantMessage("lease_return"))
			reply := g.receive("return_ack")
			assertTokenFree(t, reply)
			if reply.Wiped || reply.Error == "" || g.d.CurrentState().Generation != 7 {
				t.Fatalf("accepted a foreign login: %+v", reply)
			}
			if err := g.d.VoluntaryReturn(t.Context()); err == nil || !bytes.Equal(foreign, readFile(t, g.auth)) {
				t.Fatal("HTTP return accepted or changed personal credentials")
			}
			requireAbsent(t, g.pending)
		})
	}
}

func TestLeaseOfflineRestartAndReconciliation(t *testing.T) {
	for _, kind := range []string{"grant_state", "token_push"} {
		t.Run(kind, func(t *testing.T) {
			g := newGateway(t, "", "", 10*time.Millisecond)
			g.push(leasePush())
			if err := g.conn.Close(hub.CloseCodeServerClosing, "offline"); err != nil {
				t.Fatal(err)
			}
			writeAuth(t, g.d, "cg", "user", "offline-rt")
			eventually(t, func() bool { return g.d.CurrentState().Generation == 8 })
			g.run.stop(t)
			if info, err := os.Stat(g.pending); err != nil || !agent.PrivateFileForTest(g.pending, info) {
				t.Fatalf("private queue missing or permissions wrong: %v", err)
			}
			var p hub.AgentMessage
			if err := json.Unmarshal(readFile(t, g.pending), &p); err != nil || p.Generation != 8 || p.RefreshToken != "offline-rt" {
				t.Fatalf("invalid queued rotation: %v", err)
			}
			statePath := filepath.Join(g.dir, "agent-state.json")
			raw := readFile(t, statePath)
			if bytes.Contains(raw, []byte("offline-rt")) || bytes.Contains(raw, []byte(p.AccessToken)) {
				t.Fatal("token material in agent-state.json")
			}
			live := readFile(t, g.auth)
			g = newGateway(t, g.home, g.dir, time.Hour)
			stale := grantMessage(kind)
			stale.Email, stale.PlanType = "managed@example.org", "plus"
			if kind == "token_push" {
				stale.RefreshToken, stale.AccessToken = "rollback", "old"
			}
			g.send(stale)
			got := g.receive("rt_upload")
			if got != p || !bytes.Equal(live, readFile(t, g.auth)) || g.d.CurrentState().Email != stale.Email {
				t.Fatal("stale reconnect overwrote disk, lost metadata or failed to replay pending upload")
			}
			for _, ack := range []hub.ServerMessage{
				{Type: "upload_ack", GrantID: "lease", Generation: 8},
				{Type: "upload_ack", GrantID: "other", Generation: 8, OK: true},
				{Type: "upload_ack", GrantID: "lease", Generation: 7, OK: true},
			} {
				g.send(ack)
				g.barrier()
				readFile(t, g.pending)
			}
			ack := hub.ServerMessage{Type: "upload_ack", GrantID: "lease", Generation: 8, OK: true}
			g.send(ack)
			g.barrier()
			requireAbsent(t, g.pending)
			equal := leasePush()
			equal.Generation = 8
			g.push(equal)
			if !bytes.Equal(live, readFile(t, g.auth)) {
				t.Fatal("equal generation push rewrote newer local credentials")
			}
			request := grantMessage("grant_state")
			request.Generation, request.RequestUpload = 8, true
			g.send(request)
			if got := g.receive("rt_upload"); got != p {
				t.Fatal("explicit upload request did not read the managed credentials")
			}
			g.send(ack)
			g.barrier()
			requireAbsent(t, g.pending)
		})
	}
}

func TestPendingReturnSupersedesOldConfirmationAfterCrash(t *testing.T) {
	g := newGateway(t, "", "", time.Hour)
	g.push(leasePush())
	g.send(grantMessage("lease_return"))
	g.receive("return_upload")
	old := g.d.CurrentState()
	old.ReturnUploadedGen = old.Generation
	writeAuth(t, g.d, "cg", "user", "newer-return")
	g.send(grantMessage("lease_return"))
	g.receive("return_upload")
	g.run.stop(t)

	// Simulate interruption between the two renames. Only the pending file
	// contains the newer generation, and only the old one was confirmed.
	raw, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(g.dir, "agent-state.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	g = newGateway(t, g.home, g.dir, time.Hour)
	state := grantMessage("grant_state")
	state.Status = store.GrantStatusReturning
	g.send(state)
	if up := g.receive("return_upload"); up.Generation != 8 || up.RefreshToken != "newer-return" || g.d.CurrentState().ReturnUploadedGen != 0 {
		t.Fatal("reused stale phase-1 confirmation or counted a rotation twice")
	}
	ack := grantMessage("return_uploaded")
	ack.OK, ack.Generation = true, 8
	g.send(ack)
	if !g.receive("return_ack").Wiped {
		t.Fatal("failed to wipe confirmed generation")
	}
	g.assertRestored()
}

func TestPendingUploadRechecksLoginAfterRestart(t *testing.T) {
	g := newGateway(t, "", "", time.Hour)
	g.push(leasePush())
	writeAuth(t, g.d, "cg", "user", "queued-rt")
	g.send(grantMessage("grant_state"))
	g.receive("rt_upload")
	g.run.stop(t)
	pending := readFile(t, g.pending)
	writeAuth(t, g.d, "cg", "someone-else", "private-rt")
	foreign := readFile(t, g.auth)
	g = newGateway(t, g.home, g.dir, 10*time.Millisecond)
	g.send(grantMessage("grant_state"))
	g.send(grantMessage("lease_return"))
	ack := g.receive("return_ack")
	assertTokenFree(t, ack)
	if ack.Wiped || ack.Error == "" || !bytes.Equal(readFile(t, g.pending), pending) || !bytes.Equal(readFile(t, g.auth), foreign) {
		t.Fatal("a foreign login replaced a pending upload or was overwritten")
	}
}

func TestWatcherRetriesStatePersistence(t *testing.T) {
	g := newGateway(t, "", "", 15*time.Millisecond)
	g.push(leasePush())
	path := filepath.Join(g.dir, "agent-state.json")
	removeLive(t, path)
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	writeAuth(t, g.d, "cg", "user", "retry-rt")
	eventually(t, func() bool { return g.d.CurrentState().Generation == 8 })
	readFile(t, g.pending)
	g.barrier()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if m := g.receive("rt_upload"); m.Generation != 8 || m.RefreshToken != "retry-rt" {
		t.Fatal("lost rotation after failed metadata write")
	}
	var st agent.LocalState
	if err := json.Unmarshal(readFile(t, path), &st); err != nil || st.Generation != 8 {
		t.Fatal("metadata did not recover")
	}
}

// removeLive deletes a file that the running agent may be reading right now,
// which Windows does not allow.
func removeLive(t *testing.T, path string) {
	t.Helper()
	err := os.Remove(path)
	for end := time.Now().Add(5 * time.Second); err != nil && runtime.GOOS == "windows" && time.Now().Before(end); err = os.Remove(path) {
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestModeASelfHealRequiresMarker(t *testing.T) {
	g := newGateway(t, "", "", time.Hour)
	share := leasePush()
	share.Mode, share.ATExpiresAt = store.GrantShare, time.Now().Add(time.Minute).Format(time.RFC3339)
	g.push(share)
	removeLive(t, g.auth)
	eventually(t, func() bool {
		live, _, err := g.d.Writer.ReadPrimaryAuth()
		if err != nil || live.Tokens.RefreshToken != vault.PlaceholderRefreshToken {
			return false
		}
		m, err := g.d.Writer.ReadPrimaryMarker()
		return err == nil && m.Phase == "managed"
	})
	// Wait for the actor op that wrote auth.json and the managed marker to return.
	_ = g.d.CurrentState()
	for _, path := range []string{filepath.Join(g.home, ".accts-managed.json"), g.auth} {
		removeLive(t, path)
	}
	g.receive("pull_request")
	g.receive("pull_request")
	requireAbsent(t, g.auth)
}

func TestVoluntaryReturn(t *testing.T) {
	for _, mode := range []string{store.GrantLease, store.GrantShare} {
		t.Run(mode, func(t *testing.T) {
			g := newGateway(t, "", "", time.Hour)
			push := leasePush()
			push.Mode = mode
			g.push(push)
			g.run.stop(t)
			gen := int64(7)
			if mode == store.GrantLease {
				writeAuth(t, g.d, "cg", "user", "http-final")
				gen++
			}
			managed := readFile(t, g.auth)
			var uploads, confirms atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var m hub.AgentMessage
				if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&m) != nil ||
					m.GrantID != "lease" || m.AccountID != "acc" || m.Generation != gen {
					t.Error("invalid return request")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				live, err := os.ReadFile(g.auth)
				if err != nil {
					t.Error(err)
				}
				switch r.URL.Path {
				case "/agent/v1/lease/return/upload":
					if !bytes.Equal(live, managed) || m.Wiped || m.RefreshToken != "http-final" || m.IDToken == "" ||
						m.AccessToken == "" || m.ATExpiresAt == "" || m.ChatGPTAccountID != "cg" || m.ChatGPTUserID != "user" {
						t.Error("wrong credentials or premature wipe")
					}
					if uploads.Add(1) == 1 {
						w.WriteHeader(http.StatusConflict)
						return
					}
				case "/agent/v1/lease/return/confirm":
					if string(live) != personalAuth || !m.Wiped || !m.RestoredBackup || m.RefreshToken != "" || m.IDToken != "" || m.AccessToken != "" {
						t.Error("confirmation did not follow a successful wipe or contained credentials")
					}
					if confirms.Add(1) == 1 {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
				default:
					t.Errorf("unexpected route: %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				fmt.Fprint(w, `{"ok":true}`)
			}))
			defer ts.Close()
			newClient := func() *agent.Daemon { return agent.NewDaemon(ts.URL, ts.Client(), g.dir, []string{g.home}) }
			d := newClient()
			wantUploads := int32(0)
			if mode == store.GrantLease {
				wantUploads = 2
				if err := d.VoluntaryReturn(t.Context()); err == nil || !bytes.Equal(readFile(t, g.auth), managed) || confirms.Load() != 0 {
					t.Fatal("upload rejection did not preserve managed credentials")
				}
				readFile(t, g.pending)
			}
			if err := d.VoluntaryReturn(t.Context()); err == nil || string(readFile(t, g.auth)) != personalAuth || !d.CurrentState().ReturnWiped {
				t.Fatal("failed confirm did not retain recovery metadata")
			}
			if mode == store.GrantLease {
				readFile(t, g.pending)
			}
			d = newClient()
			if err := d.VoluntaryReturn(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := d.VoluntaryReturn(t.Context()); err == nil || err.Error() != "当前没有活跃的托管授权" {
				t.Fatalf("empty return: %v", err)
			}
			if uploads.Load() != wantUploads || confirms.Load() != 2 || newClient().CurrentState() != (agent.LocalState{}) ||
				string(readFile(t, g.auth)) != personalAuth {
				t.Fatal("return retry uploaded personal credentials or failed to clear state")
			}
			requireAbsent(t, g.pending)
		})
	}
}

func TestHTTPWipeFailureNeverConfirms(t *testing.T) {
	g := newGateway(t, "", "", time.Hour)
	g.push(leasePush())
	g.run.stop(t)
	cfg := filepath.Join(g.home, "config.toml")
	if err := os.Remove(cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(cfg, 0700); err != nil {
		t.Fatal(err)
	}
	var uploads atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/v1/lease/return/upload" {
			t.Errorf("unexpected confirmation: %s", r.URL.Path)
		}
		uploads.Add(1)
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer ts.Close()
	d := agent.NewDaemon(ts.URL, ts.Client(), g.dir, []string{g.home})
	if err := d.VoluntaryReturn(t.Context()); err == nil || uploads.Load() != 1 || d.CurrentState().GrantID != "lease" {
		t.Fatal("failed wipe was confirmed or lost state")
	}
	readFile(t, g.pending)
}

func TestConcurrentVoluntaryReturnRechecksGeneration(t *testing.T) {
	g := newGateway(t, "", "", time.Hour)
	g.push(leasePush())
	g.run.stop(t)
	started, release := make(chan struct{}), make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/agent/v1/stream" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path != "/agent/v1/lease/return/upload" {
			t.Errorf("stale upload triggered %s", r.URL.Path)
			return
		}
		close(started)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(ts.Close)
	d := agent.NewDaemon(ts.URL, ts.Client(), g.dir, []string{g.home})
	d.WatchPeriod = 10 * time.Millisecond
	startDaemon(t, d)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- d.VoluntaryReturn(ctx) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("upload never started")
	}
	if !d.CurrentState().Returning || d.VoluntaryReturn(ctx) == nil {
		t.Fatal("accepted overlapping HTTP returns")
	}
	writeAuth(t, d, "cg", "user", "during-http")
	eventually(t, func() bool { return d.CurrentState().Generation == 8 })
	close(release)
	if err := <-done; err == nil || !bytes.Contains(readFile(t, g.auth), []byte("during-http")) || d.CurrentState().Generation != 8 {
		t.Fatal("wiped an unconfirmed rotation")
	}
}

func TestDisconnectRequiresConfirmedRevocation(t *testing.T) {
	for _, tc := range []struct {
		code        websocket.StatusCode
		dial, state int
	}{
		{code: hub.CloseCodeCertExpired}, {code: hub.CloseCodeReplaced}, {code: hub.CloseCodeServerClosing},
		{code: websocket.StatusPolicyViolation}, {dial: 403}, {dial: 503},
		{code: hub.CloseCodeDeviceRevoked, state: 401}, {code: hub.CloseCodeDeviceRevoked, state: 403},
		{code: hub.CloseCodeDeviceRevoked, state: 500}, {dial: 401, state: 401}, {dial: 401, state: 403}, {dial: 401, state: 500},
	} {
		t.Run(fmt.Sprintf("ws%d-dial%d-state%d", tc.code, tc.dial, tc.state), func(t *testing.T) {
			t.Parallel()
			g := newGateway(t, "", "", time.Hour)
			g.push(leasePush())
			request := grantMessage("grant_state")
			request.RequestUpload = true
			g.send(request)
			g.receive("rt_upload")
			g.run.stop(t)
			managed := readFile(t, g.auth)
			var dials, probes atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/agent/v1/state" && r.Method == http.MethodGet {
					probes.Add(1)
					if tc.state == 0 {
						t.Error("unexpected revocation probe")
						w.WriteHeader(401)
						return
					}
					if live, err := os.ReadFile(g.auth); err != nil || !bytes.Equal(live, managed) {
						t.Error("wiped before state probe")
					}
					w.WriteHeader(tc.state)
					return
				}
				if r.URL.Path != "/agent/v1/stream" || dials.Add(1) > 1 {
					w.WriteHeader(503)
					return
				}
				if tc.dial != 0 {
					w.WriteHeader(tc.dial)
					return
				}
				c, err := websocket.Accept(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer c.CloseNow()
				var hb hub.AgentMessage
				if err := wsjson.Read(r.Context(), c, &hb); err != nil {
					t.Error(err)
					return
				}
				c.Close(tc.code, "test")
			}))
			t.Cleanup(ts.Close)
			d := agent.NewDaemon(ts.URL, ts.Client(), g.dir, []string{g.home})
			run := startDaemon(t, d)
			expired := tc.code == hub.CloseCodeCertExpired
			denied := tc.dial == 403 || tc.state == 403
			if tc.code == hub.CloseCodeReplaced {
				if e := run.wait(t); e == nil || dials.Load() != 1 {
					t.Fatal("replaced connection must stay stopped", e)
				}
			} else if expired || denied || tc.state == 401 {
				if err := run.wait(t); err == nil || strings.Contains(err.Error(), "accts-agent renew") || expired && !strings.Contains(err.Error(), "已过期") || denied && !strings.Contains(err.Error(), "拒绝访问") {
					t.Fatalf("wrong terminal result: %v", err)
				}
			} else {
				eventually(t, func() bool { return dials.Load() >= 2 })
				run.stop(t)
			}
			if (tc.state == 0 && probes.Load() != 0) || (tc.state != 0 && probes.Load() != 1) {
				t.Fatalf("wrong number of probes: %d", probes.Load())
			}
			if tc.state == 401 {
				if string(readFile(t, g.auth)) != personalAuth || d.CurrentState().GrantID != "" {
					t.Fatal("confirmed revocation did not restore personal auth")
				}
				requireAbsent(t, g.pending)
			} else {
				if !bytes.Equal(readFile(t, g.auth), managed) || d.CurrentState().GrantID != "lease" {
					t.Fatal("unconfirmed revocation wiped managed auth")
				}
				readFile(t, g.pending)
			}
		})
	}
}

func TestExplicitRevocation(t *testing.T) {
	g := newGateway(t, "", "", time.Hour)
	g.push(leasePush())
	g.send(hub.ServerMessage{Type: "revoked"})
	if err := g.run.wait(t); err == nil {
		t.Fatal("revocation was not terminal")
	}
	g.assertRestored()
}

func TestRenewIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "device.pem")
	old, oldFP, err := agent.LoadOrCreateIdentity(path, true)
	if err != nil {
		t.Fatal(err)
	}
	original := readFile(t, path)
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// Windows resolves the file ID lazily. Pin it before the path changes.
	if !os.SameFile(before, before) {
		t.Fatal("could not read file identity")
	}
	var calls atomic.Int32
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/agent/v1/cert/renew" || len(r.TLS.PeerCertificates) != 1 ||
			!bytes.Equal(old.Certificate[0], r.TLS.PeerCertificates[0].Raw) {
			t.Error("renew did not authenticate with old certificate")
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body) != 1 {
			t.Errorf("bad renewal payload: %v", err)
		}
		pub, rest := pem.Decode([]byte(body["newCertPem"]))
		staged, fp, err := agent.LoadOrCreateIdentity(path+".pending", false)
		if err != nil || fp == oldFP || pub == nil || len(rest) != 0 || pub.Type != "CERTIFICATE" || !bytes.Equal(pub.Bytes, staged.Certificate[0]) {
			t.Error("server did not receive only the staged public certificate")
		}
		if live, err := os.ReadFile(path); err != nil || !bytes.Equal(live, original) {
			t.Error("replaced old identity before server acceptance")
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusConflict)
			return
		}
		fmt.Fprintf(w, `{"ok":true,"fingerprint":%q}`, fp)
	}))
	ts.TLS = server.AgentTLSConfig()
	ts.StartTLS()
	defer ts.Close()
	tlsCfg := ts.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	tlsCfg.Certificates = []tls.Certificate{old}
	hc := &http.Client{Transport: &http.Transport{TLSClientConfig: tlsCfg}}
	defer hc.CloseIdleConnections()
	if _, err := agent.RenewIdentity(t.Context(), ts.URL, hc, path); err == nil || !bytes.Equal(readFile(t, path), original) {
		t.Fatal("rejected renewal modified the old identity")
	}
	// Even a proxy-generated 409 cannot prove that the request was never committed.
	pending := readFile(t, path+".pending")
	if len(pending) == 0 {
		t.Fatal("missing candidate")
	}
	// Simulate independent operator reconciliation before a new operation.
	for _, suffix := range []string{".pending", ".pending.json"} {
		if err := os.Remove(path + suffix); err != nil {
			t.Fatal(err)
		}
	}
	got, err := agent.RenewIdentity(t.Context(), ts.URL, hc, path)
	if err != nil {
		t.Fatal(err)
	}
	requireAbsent(t, path+".pending")
	_, fp, err := agent.LoadOrCreateIdentity(path, false)
	if err != nil || fp != got || got == oldFP || calls.Load() != 2 {
		t.Fatalf("wrong renewed fingerprint or request count: %v", err)
	}
	if after, err := os.Stat(path); err != nil || !agent.PrivateFileForTest(path, after) || os.SameFile(before, after) {
		t.Fatal("identity was not atomically replaced with private permissions")
	}
}

func TestRenewIdentityLostResponseKeepsBothKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "device.pem")
	if _, _, err := agent.LoadOrCreateIdentity(path, true); err != nil {
		t.Fatal(err)
	}
	original := readFile(t, path)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["newCertPem"] == "" {
			t.Error("missing certificate")
		}
		// The server may have committed the rotation before the response was lost.
		panic(http.ErrAbortHandler)
	}))
	defer ts.Close()
	if _, err := agent.RenewIdentity(t.Context(), ts.URL, ts.Client(), path); err == nil {
		t.Fatal("reported success without a response")
	}
	pending := readFile(t, path+".pending")
	if _, err := agent.RenewIdentity(t.Context(), ts.URL, ts.Client(), path); err == nil ||
		!bytes.Equal(readFile(t, path), original) || !bytes.Equal(readFile(t, path+".pending"), pending) {
		t.Fatal("retry lost a recoverable identity")
	}
}

func TestPermanentGrantUpdateClearsStaleEndsAt(t *testing.T) {
	g := newGateway(t, "", "", time.Hour)
	push := leasePush()
	push.EndsAt = time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
	g.push(push)
	if got := g.d.CurrentState().EndsAt; got == "" {
		t.Fatal("expected initial finite endsAt")
	}
	// Server updates grant_state to permanent (endsAt omitted / empty string).
	state := grantMessage("grant_state")
	state.EndsAt = ""
	g.send(state)
	g.barrier()
	if got := g.d.CurrentState().EndsAt; got != "" {
		t.Fatalf("permanent grant_state must clear stale local endsAt, got %q", got)
	}
}

func TestV1ReconnectReplaysCleanupBeforeHeartbeat(t *testing.T) {
	for _, kind := range []string{"wipe_ack", "return_ack"} {
		t.Run(kind, func(t *testing.T) {
			home, dir := t.TempDir(), t.TempDir()
			ack := agent.PendingWipeAck{Type: kind, GrantID: "lease", AccountID: "acc", Generation: 7, RestoredBackup: true}
			data, err := json.Marshal(agent.LocalState{PendingWipeAck: &ack})
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(filepath.Join(dir, "agent-state.json"), data, 0600); err != nil {
				t.Fatal(err)
			}
			g := newGateway(t, home, dir, time.Hour)
			got := g.receive(kind)
			if !got.Wiped || !got.RestoredBackup || got.Generation != 7 {
				t.Fatal(got)
			}
			assertTokenFree(t, got)
			if kind == "return_ack" {
				if got.ReqID == "" {
					t.Fatal("no confirmation requested")
				}
				msg := grantMessage("return_confirmed")
				msg.OK = true
				msg.ReqID = got.ReqID
				g.send(msg)
			} else {
				g.receive("heartbeat")
				g.send(hub.ServerMessage{Type: "heartbeat_ack"})
			}
			g.barrier()
			if g.d.CurrentState().PendingWipeAck != nil {
				t.Fatal("receipt still pending")
			}
			request := "wipe"
			if kind == "return_ack" {
				request = "lease_return"
			}
			g.send(grantMessage(request))
			if again := g.receive(kind); again != got {
				t.Fatal("changed receipt", again)
			}
		})
	}
}
