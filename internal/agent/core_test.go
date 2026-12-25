package agent

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func hasRealStateLock() bool { return runtime.GOOS == "linux" || runtime.GOOS == "darwin" }

// newTestCore builds a Core in a short temp dir with one explicit CODEX_HOME.
func newTestCore(t *testing.T) (*Core, string) {
	t.Helper()
	base, err := os.MkdirTemp("", "accts-core-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	home := filepath.Join(base, "cx")
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	c, err := NewCore(filepath.Join(base, "st"), []string{home})
	if err != nil {
		t.Fatal(err)
	}
	c.PersonalWatchInterval = 20 * time.Millisecond
	// The temporary CODEX_HOME is not used by the developer's running app.
	c.DesktopRunning = func() bool { return false }
	return c, home
}

func startCore(t *testing.T, c *Core) (cancel func() error) {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	wctx, wcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer wcancel()
	if err := c.WaitReady(wctx); err != nil {
		stop()
		t.Fatalf("core not ready: %v", err)
	}
	var once sync.Once
	var runErr error
	cancel = func() error {
		once.Do(func() {
			stop()
			select {
			case runErr = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("Run did not return after cancel")
			}
		})
		return runErr
	}
	t.Cleanup(func() { _ = cancel() })
	return cancel
}

func fakeJWT(claims string) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + enc([]byte(claims)) + ".c2ln"
}

func personalAuthJSON(t *testing.T, email, account, at, rt string) []byte {
	t.Helper()
	idTok := fakeJWT(`{"email":"` + email + `","https://api.openai.com/auth":{"chatgpt_account_id":"` + account + `","chatgpt_user_id":"user-` + account + `","chatgpt_plan_type":"plus"}}`)
	raw, err := json.Marshal(CodexAuthFile{AuthMode: "chatgpt", Tokens: CodexAuthTokens{
		IDToken: idTok, AccessToken: at, RefreshToken: rt, AccountID: account,
	}})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestCoreInProcessRunCallSubscribe(t *testing.T) {
	c, home := newTestCore(t)
	if err := os.WriteFile(filepath.Join(home, "auth.json"), personalAuthJSON(t, "me@example.com", "acc-me", "at_me_SECRET", "rt_me_SECRET"), 0600); err != nil {
		t.Fatal(err)
	}

	// Before Run: explicit not-ready error, but Snapshot stays directly callable.
	if c.Ready() {
		t.Fatal("core ready before Run")
	}
	if _, err := c.Call(context.Background(), "get_snapshot", nil); !errors.Is(err, ErrCoreNotReady) {
		t.Fatalf("Call before Run: want ErrCoreNotReady, got %v", err)
	}
	_ = c.Snapshot()

	stop := startCore(t, c)
	if !c.Ready() {
		t.Fatal("core not ready after WaitReady")
	}

	var mu sync.Mutex
	var events []string
	var lastSnap LocalSnapshot
	delivered := make(chan struct{}, 4)
	unsub := c.Subscribe(func(event string, data any) {
		// Re-entering Core from a subscriber must not deadlock.
		_ = c.Snapshot()
		if _, err := c.Call(context.Background(), "get_snapshot", nil); err != nil {
			t.Errorf("re-entrant get_snapshot: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		events = append(events, event)
		if s, ok := data.(LocalSnapshot); ok && event == "snapshot" {
			lastSnap = s
			delivered <- struct{}{}
		}
	})
	var selfCalls atomic.Int32
	left := make(chan struct{}, 4)
	var selfUnsub func()
	selfUnsub = c.Subscribe(func(string, any) {
		selfCalls.Add(1)
		selfUnsub() // unsubscribe from inside fn
		selfUnsub() // idempotent
		left <- struct{}{}
	})

	raw, err := c.Call(context.Background(), "get_snapshot", nil)
	if err != nil {
		t.Fatal(err)
	}
	snap := raw.(LocalSnapshot)
	if len(snap.PersonalAccounts) != 1 || snap.ActiveAccount.Source != "personal" {
		t.Fatalf("initial personal login not adopted: %+v / %+v", snap.PersonalAccounts, snap.ActiveAccount)
	}

	for _, notify := range []bool{false, true} {
		if _, err := c.Call(context.Background(), "update_preferences", json.RawMessage(`{"notifyExpiry":`+map[bool]string{true: "true", false: "false"}[notify]+`}`)); err != nil {
			t.Fatal(err)
		}
		select {
		case <-delivered:
		case <-time.After(time.Second):
			t.Fatal("subscriber timeout")
		}
		mu.Lock()
		got := lastSnap.Config.NotifyExpiry
		mu.Unlock()
		if got != notify {
			t.Fatalf("subscriber snapshot NotifyExpiry=%v want %v", got, notify)
		}
		if !notify {
			// Every subscriber is served on its own. The next event comes only
			// after this one has left, and must not reach it.
			select {
			case <-left:
			case <-time.After(5 * time.Second):
				t.Fatal("self-unsubscribing subscriber was not called")
			}
		}
	}
	if n := selfCalls.Load(); n != 1 {
		t.Fatalf("self-unsubscribing subscriber called %d times, want 1", n)
	}

	unsub()
	unsub()
	mu.Lock()
	before := len(events)
	mu.Unlock()
	if _, err := c.Call(context.Background(), "update_preferences", json.RawMessage(`{"notifyExpiry":false}`)); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	after := len(events)
	mu.Unlock()
	if after != before {
		t.Fatalf("unsubscribed listener still received %d events", after-before)
	}

	diag, err := c.Call(context.Background(), "export_diagnostics", nil)
	if err != nil || diag == nil {
		t.Fatalf("export_diagnostics: %v", err)
	}

	if err := stop(); err != nil {
		t.Fatalf("Run returned %v", err)
	}
	if c.Ready() {
		t.Fatal("core still ready after Run returned")
	}
	if _, err := c.Call(context.Background(), "get_snapshot", nil); !errors.Is(err, ErrCoreNotReady) {
		t.Fatalf("Call after Run: want ErrCoreNotReady, got %v", err)
	}
}

func TestCoreCallWhenStateLockHeld(t *testing.T) {
	if !hasRealStateLock() {
		t.Skip("no advisory state lock on this OS")
	}
	c, _ := newTestCore(t)
	unlock, err := AcquireStateLock(c.StateDir())
	if err != nil {
		t.Fatal(err)
	}

	runErr := c.Run(context.Background()) // returns immediately: lock is busy
	if runErr == nil {
		unlock()
		t.Fatal("Run succeeded while another holder owns the state lock")
	}
	_, err = c.Call(context.Background(), "get_snapshot", nil)
	if !errors.Is(err, ErrCoreLocked) {
		t.Fatalf("want explicit lock error, got %v", err)
	}
	// A finished failed attempt is not reported to a later WaitReady (it waits for
	// the next Run instead) ...
	sctx, scancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer scancel()
	if err := c.WaitReady(sctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitReady on stale failure: want deadline, got %v", err)
	}
	// ... but a Run attempt started while waiting reports its lock failure.
	go func() {
		time.Sleep(20 * time.Millisecond)
		_ = c.Run(context.Background())
	}()
	wctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.WaitReady(wctx); !errors.Is(err, ErrCoreLocked) {
		t.Fatalf("WaitReady: want ErrCoreLocked, got %v", err)
	}

	// Once the other holder exits, the same Core can run.
	unlock()
	stop := startCore(t, c)
	if _, err := c.Call(context.Background(), "get_snapshot", nil); err != nil {
		t.Fatal(err)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestCoreRunRejectsConcurrentRun(t *testing.T) {
	c, _ := newTestCore(t)
	startCore(t, c)
	if err := c.Run(context.Background()); !errors.Is(err, ErrCoreRunning) {
		t.Fatalf("second Run: want ErrCoreRunning, got %v", err)
	}
	if !c.Ready() {
		t.Fatal("rejected second Run must not affect the running Core")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCoreCallRejectsUnknownAndSanitizesErrors(t *testing.T) {
	c, _ := newTestCore(t)
	jwt := fakeJWT(`{"sub":"leak"}`)

	// Whitelist applies even before Run, and the echoed method name is sanitized.
	_, err := c.Call(context.Background(), "rm_rf "+jwt, nil)
	if err == nil || !strings.Contains(err.Error(), "未知操作") || strings.Contains(err.Error(), jwt) {
		t.Fatalf("unknown method: got %v", err)
	}
	if IsAllowedCoreMethod("servePeer") || !IsAllowedCoreMethod("get_snapshot") {
		t.Fatal("IsAllowedCoreMethod whitelist mismatch")
	}

	secretRT := "rt_LEAK_0123456789abcdef"
	secretSK := "sk-LEAK0123456789abcdef"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "upstream echoed refresh_token=" + secretRT + " Authorization: Bearer " + secretSK + " id=" + jwt})
	}))
	defer srv.Close()
	c.mu.Lock()
	c.cfg.ServerURL, c.cfg.InsecureLocal = srv.URL, true
	c.mu.Unlock()
	saveFixture(t, c.configPath(), c.cfg)
	startCore(t, c)
	_, err = c.Call(context.Background(), "login", json.RawMessage(`{"username":"demo","password":"password"}`))
	if err == nil || !strings.Contains(err.Error(), "upstream echoed") {
		t.Fatalf("expected the answer of the server, got %v", err)
	}
	for _, leak := range []string{secretRT, secretSK, jwt} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("Call leaked %q in error: %s", leak, err)
		}
	}
	if !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("expected redaction marker in %q", err)
	}
}

// TestCoreMethodsMatchDispatch keeps the exported whitelist and dispatch in lockstep.
func TestCoreMethodsMatchDispatch(t *testing.T) {
	src, err := os.ReadFile("ipc.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	start := strings.Index(body, "func (c *Core) dispatch(")
	if start < 0 {
		t.Fatal("dispatch not found")
	}
	body = body[start:]
	if end := strings.Index(body[1:], "\nfunc "); end > 0 {
		body = body[:end+1]
	}
	handled := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^\tcase ("[^:]+):`).FindAllStringSubmatch(body, -1) {
		for _, q := range regexp.MustCompile(`"([a-z_]+)"`).FindAllStringSubmatch(m[1], -1) {
			handled[q[1]] = true
		}
	}
	for _, m := range CoreMethods {
		if !handled[m] {
			t.Errorf("CoreMethods lists %q but dispatch does not handle it", m)
		}
		delete(handled, m)
	}
	for m := range handled {
		t.Errorf("dispatch handles %q but CoreMethods does not whitelist it", m)
	}
}

// Cancellation drains in-flight calls before releasing the state lock.
func TestCoreRunCancelledMidFlight(t *testing.T) {
	c, _ := newTestCore(t)
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- c.Run(ctx) }()
	wctx, wcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer wcancel()
	if err := c.WaitReady(wctx); err != nil {
		t.Fatal(err)
	}
	release, err := c.enter() // a call that takes its time
	if err != nil {
		t.Fatal(err)
	}
	cancel()

	select {
	case <-runDone:
		t.Fatal("Run returned while a call was still in flight")
	case <-time.After(150 * time.Millisecond):
	}
	if c.Ready() {
		t.Fatal("Core still accepts calls after cancel")
	}
	if _, err := c.Call(context.Background(), "get_snapshot", nil); !errors.Is(err, ErrCoreNotReady) {
		t.Fatalf("Call during shutdown: want ErrCoreNotReady, got %v", err)
	}
	if hasRealStateLock() {
		if u, err := AcquireStateLock(c.StateDir()); err == nil {
			u()
			t.Fatal("state lock released before in-flight call drained")
		}
	}

	release()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("Run returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	c.mu.Lock()
	stopped := c.daemonCancel == nil && c.daemonDone == nil
	c.mu.Unlock()
	if !stopped {
		t.Fatal("daemon still running after Run returned")
	}
	unlock, err := AcquireStateLock(c.StateDir())
	if err != nil {
		t.Fatalf("state lock not released: %v", err)
	}
	unlock()

	// Immediate re-run on the same Core.
	stop := startCore(t, c)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestServeUnixStandaloneWaitsForCore(t *testing.T) {
	if !hasRealStateLock() {
		t.Skip("unix socket transport not exercised on this OS")
	}
	c, _ := newTestCore(t)
	sock := filepath.Join(c.StateDir(), "s.sock")
	// A stale non-socket file must never be removed by ServeUnix.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveDone := make(chan error, 1)
	go func() { serveDone <- ServeUnix(ctx, c, sock) }()
	time.Sleep(50 * time.Millisecond)
	if _, err := os.Lstat(sock); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("ServeUnix touched socketPath before Core held the state lock")
	}

	stop := startCore(t, c)
	var conn net.Conn
	deadline := time.Now().Add(5 * time.Second)
	for {
		var err error
		if conn, err = net.Dial("unix", sock); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("dial: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	defer conn.Close()
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	if !sc.Scan() || !strings.Contains(sc.Text(), `"event":"snapshot"`) {
		t.Fatalf("expected initial snapshot push, got %q", sc.Text())
	}
	if _, err := conn.Write([]byte(`{"id":"1","method":"nope"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	if !sc.Scan() || !strings.Contains(sc.Text(), "未知操作") {
		t.Fatalf("expected unknown-method response, got %q", sc.Text())
	}

	// Stopping Core removes the socket while the lock is still held and ends ServeUnix.
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(sock); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("socket file not removed when Core stopped")
	}
	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("ServeUnix: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ServeUnix did not exit after Core stopped")
	}
}

// TestSnapshotContainsNoSecrets is the security-boundary audit: across every state the
// UI can observe, the serialized snapshot and diagnostics never carry credential material.
func TestSnapshotContainsNoSecrets(t *testing.T) {
	c, home := newTestCore(t)
	w := NewCodexWriter([]string{home}, c.stateDir)

	var secrets []string
	addSecret := func(s ...string) { secrets = append(secrets, s...) }
	var stages []string
	check := func(stage string) {
		t.Helper()
		stages = append(stages, stage)
		raw, err := json.Marshal(c.Snapshot())
		if err != nil {
			t.Fatal(err)
		}
		diag, err := c.dispatch(context.Background(), "export_diagnostics", nil)
		if err != nil {
			t.Fatal(err)
		}
		draw, err := json.Marshal(diag)
		if err != nil {
			t.Fatal(err)
		}
		for name, blob := range map[string]string{"snapshot": string(raw), "diagnostics": string(draw)} {
			for _, s := range secrets {
				if strings.Contains(blob, s) {
					t.Fatalf("[%s] %s leaked secret %q:\n%s", stage, name, s, blob)
				}
			}
			for _, marker := range []string{"PRIVATE KEY", "BEGIN CERTIFICATE", "lastRtHash", "eyJ"} {
				if strings.Contains(blob, marker) {
					t.Fatalf("[%s] %s contains forbidden marker %q:\n%s", stage, name, marker, blob)
				}
			}
		}
	}
	reloadDaemon := func() {
		c.mu.Lock()
		c.daemon = c.newDaemon(c.identityGen, 0, c.cfg.ServerURL, nil, "", c.cfg.CodexHomes)
		c.mu.Unlock()
	}

	// 1. Unenrolled, nothing on disk.
	check("unenrolled")

	// 2. Personal stash with multiple real RTs (two separate `codex login`s).
	p1 := personalAuthJSON(t, "one@example.com", "acc-one", "at_personal_ONE_secret", "rt_personal_ONE_secret")
	p2 := personalAuthJSON(t, "two@example.com", "acc-two", "at_personal_TWO_secret", "rt_personal_TWO_secret")
	addSecret("at_personal_ONE_secret", "rt_personal_ONE_secret", "at_personal_TWO_secret", "rt_personal_TWO_secret")
	for _, p := range [][]byte{p1, p2} {
		var f CodexAuthFile
		_ = json.Unmarshal(p, &f)
		addSecret(f.Tokens.IDToken)
		if err := os.WriteFile(filepath.Join(home, "auth.json"), p, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := c.syncPersonal(); err != nil {
			t.Fatal(err)
		}
		check("personal stash")
	}
	if n := len(c.Snapshot().PersonalAccounts); n != 2 {
		t.Fatalf("expected 2 stashed personal slots, got %d", n)
	}

	// 3. Logged in with a password device token on disk.
	devTok := "devtok_9f8e7d6c5b4a_SECRET"
	addSecret(devTok)
	if err := atomicWriteFile(c.tokenPath, []byte(devTok+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if c.Snapshot().AuthMode != "password" {
		t.Fatal("expected password auth mode")
	}
	check("password")

	writeState := func(st LocalState) {
		raw, _ := json.Marshal(st)
		if err := atomicWriteFile(filepath.Join(c.stateDir, "agent-state.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}

	// 4. Active Mode A share.
	shareTok := CodexAuthTokens{
		IDToken:      fakeJWT(`{"email":"shared@example.com","https://api.openai.com/auth":{"chatgpt_account_id":"acc-share"}}`),
		AccessToken:  "at_share_SECRET_abc",
		RefreshToken: "rt_share_SECRET_abc",
		AccountID:    "acc-share",
	}
	addSecret(shareTok.IDToken, shareTok.AccessToken, shareTok.RefreshToken, hashToken(shareTok.RefreshToken))
	if err := w.ApplyManagedAuth("grt_share", "acct_share", store.GrantShare, 3, shareTok); err != nil {
		t.Fatal(err)
	}
	writeState(LocalState{GrantID: "grt_share", AccountID: "acct_share", Mode: store.GrantShare, Generation: 3,
		Email: "shared@example.com", LastRTHash: hashToken(shareTok.RefreshToken), ChatGPTAccountID: "acc-share"})
	reloadDaemon()
	if s := c.Snapshot(); s.Grant.Mode != store.GrantShare || s.ActiveAccount.Source != "cloud" {
		t.Fatalf("Mode A not active in snapshot: %+v", s.Grant)
	}
	check("mode A share")

	// 5. Active Mode B lease with a real RT in auth.json plus an offline park.
	leaseTok := CodexAuthTokens{
		IDToken:      fakeJWT(`{"email":"lease@example.com","https://api.openai.com/auth":{"chatgpt_account_id":"acc-lease"}}`),
		AccessToken:  "at_lease_SECRET_xyz",
		RefreshToken: "rt_lease_SECRET_xyz",
		AccountID:    "acc-lease",
	}
	addSecret(leaseTok.IDToken, leaseTok.AccessToken, leaseTok.RefreshToken, hashToken(leaseTok.RefreshToken))
	if err := w.ApplyManagedAuth("grt_lease", "acct_lease", store.GrantLease, 7, leaseTok); err != nil {
		t.Fatal(err)
	}
	writeState(LocalState{GrantID: "grt_lease", AccountID: "acct_lease", Mode: store.GrantLease, Generation: 7,
		Email: "lease@example.com", LastRTHash: hashToken(leaseTok.RefreshToken), ChatGPTAccountID: "acc-lease"})
	park, _ := json.Marshal(OfflinePark{GrantID: "grt_lease", AccountID: "acct_lease", Generation: 7, Tokens: leaseTok})
	if err := atomicWriteFile(filepath.Join(c.stateDir, "offline-park.json"), park, 0600); err != nil {
		t.Fatal(err)
	}
	reloadDaemon()
	if s := c.Snapshot(); s.Grant.Mode != store.GrantLease || !s.HasPendingUpload {
		t.Fatalf("Mode B lease not active in snapshot: %+v pending=%v", s.Grant, s.HasPendingUpload)
	}
	check("mode B lease")

	// 6. lastError and logs fed with synthetic credentials through every entry point.
	errJWT := fakeJWT(`{"sub":"err"}`)
	leakRT := "rt_LASTERR_0123456789"
	leakSK := "sk-LASTERR0123456789"
	addSecret(errJWT, leakRT, leakSK)
	detail := "upstream said refresh_token=" + leakRT + " Authorization: Bearer " + leakSK + " jwt " + errJWT
	c.handleDaemonEvent(c.identityGen, 0, DaemonEvent{Kind: "connection", State: "reconnecting", Detail: detail})
	check("lastError via connection event")
	c.handleDaemonEvent(c.identityGen, 0, DaemonEvent{Kind: "revoked", State: "revoked", Detail: detail})
	check("lastError via revoked event")
	c.mu.Lock()
	c.lastError = detail
	c.appendLogLocked("error", detail)
	c.mu.Unlock()
	check("raw lastError")

	if len(stages) < 8 {
		t.Fatalf("audit covered only %d stages", len(stages))
	}
}

func TestRunDropsStalePreLockIdentity(t *testing.T) {
	dir, oldHome, home := t.TempDir(), t.TempDir(), t.TempDir()
	path := filepath.Join(dir, "ui-config.json")
	saveFixture(t, path, UIConfig{DeviceID: "old", TenantID: "old", Username: "old", CodexHomes: []string{oldHome}})
	c, err := NewCore(dir, []string{home})
	if err != nil {
		t.Fatal(err)
	}
	// Another writer logged out between construction and lock acquisition.
	saveFixture(t, path, UIConfig{Theme: "dark"})
	// Run does not wait for the usage worker, which may still be creating its
	// files while the temporary directory is removed.
	t.Cleanup(func() {
		select {
		case <-c.usage.Done():
		case <-time.After(5 * time.Second):
			t.Error("usage worker not stopped")
		}
	})
	startCore(t, c)
	cfg := c.Snapshot().Config
	if cfg.DeviceID != "" || cfg.Username != "" || cfg.TenantID != "" || cfg.Theme != "dark" || len(cfg.CodexHomes) != 1 || cfg.CodexHomes[0] != resolveHome(home) {
		t.Fatal("retained stale identity or home")
	}
	wantAbsent(t, filepath.Join(oldHome, ".accts-home.lock"))
}

func TestPortalConfigMigration(t *testing.T) {
	const server = "https://server.example.test"
	for _, tc := range []struct{ name, old, want string }{
		{"old default", server + "/portal/", server + "/"},
		{"relative", "/portal/", server + "/"},
		{"custom", "https://other.example.test/portal/", "https://other.example.test/portal/"},
		{"custom path", server + "/other/portal/", server + "/other/portal/"},
		{"current", server + "/", server + "/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, home := newTestCore(t)
			raw, _ := json.Marshal(map[string]any{"serverUrl": server + "/", "portalUrl": tc.old, "futureField": "keep", "notifyExpiry": false})
			if err := os.WriteFile(c.configPath(), raw, 0600); err != nil {
				t.Fatal(err)
			}
			preview := loadCore(c.stateDir, []string{home})
			if preview.cfg.PortalURL != tc.want {
				t.Errorf("preview got %q", preview.cfg.PortalURL)
			}
			if b, err := os.ReadFile(c.configPath()); err != nil || string(b) != string(raw) {
				t.Fatal("read-only preview wrote config", err)
			}
			for range 2 {
				stop := startCore(t, c)
				if got := c.Snapshot().Config.PortalURL; got != tc.want {
					t.Errorf("got %q, want %q", got, tc.want)
				}
				if err := stop(); err != nil {
					t.Fatal(err)
				}
				b, err := os.ReadFile(c.configPath())
				var cfg map[string]any
				if err != nil || json.Unmarshal(b, &cfg) != nil || cfg["portalUrl"] != tc.want || cfg["futureField"] != "keep" || cfg["notifyExpiry"] != false {
					t.Fatalf("unexpected config %s (%v)", b, err)
				}
				if tc.old == tc.want && string(raw) != string(b) {
					t.Fatal("rewrote current configuration")
				}
			}
		})
	}
}

func TestLoginDiagnosticsHidePersonalDetails(t *testing.T) {
	c, _ := newTestCore(t)
	const detail = "登录失败 /Users/fixture/.codex/auth.json owner@example.test access_token=secret"
	c.appendLogLocked("error", detail)
	_, err := c.Call(t.Context(), detail, nil)
	for _, msg := range []string{c.logs[0].Detail, err.Error(), ProcessLog(c.stateDir, "agent").Tail(2048)} {
		for _, leak := range []string{"/Users/fixture", "owner@example.test", "secret"} {
			if strings.Contains(msg, leak) {
				t.Error("personal detail in login diagnostic")
			}
		}
	}
}

func TestAwaitEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			name             string
			ends, busy, want time.Duration
			ended            bool
		}{
			{"at once", time.Second, 0, time.Second, true},
			{"not in time", time.Hour, 0, 5 * time.Second, false},
			{"busy for a while", 7500 * time.Millisecond, 7 * time.Second, 7500 * time.Millisecond, true},
			{"busy, but does not end then", time.Hour, 7 * time.Second, 7 * time.Second, false},
			{"busy without end", time.Hour, time.Hour, 15 * time.Second, false},
		} {
			from, done := time.Now(), make(chan struct{})
			time.AfterFunc(tc.ends, func() { close(done) })
			ended := AwaitEnd(t.Context(), done, 5*time.Second, 15*time.Second, func() bool { return time.Since(from) < tc.busy })
			if took := time.Since(from); ended != tc.ended || took < tc.want || took > tc.want+1100*time.Millisecond {
				t.Errorf("%s: %v after %v, want %v after %v", tc.name, ended, took, tc.ended, tc.want)
			}
			<-done
		}
	})
}
