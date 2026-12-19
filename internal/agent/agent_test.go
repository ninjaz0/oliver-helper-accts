package agent_test

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

func fakeJWT(email string, exp int64) string {
	h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`))
	b, _ := json.Marshal(map[string]any{
		"email": email,
		"exp":   exp,
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "cg-100",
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
	info, err := os.Stat(filepath.Join(codexHome, "auth.json"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("expected 0600 auth.json, got err=%v mode=%o", err, info.Mode().Perm())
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

	tenID, _, _ := st.CreateTenant(store.TenantInput{Name: "E2E租户", MaxDevices: 5, MaxSharedGrants: 5, MaxLeases: 2}, "platform")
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

	// 2. Mode B Lease -> daemon receives real RT -> simulate Codex self-rotating RT on disk -> server receives backup!
	gB, _, _, err := coord.IssueGrant(context.Background(), accID, devID, store.GrantLease, "", 60, "platform")
	if err != nil {
		t.Fatal(err)
	}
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

	// 3. Graceful lease return -> daemon captures final auth.json, wipes & restores personal auth.json, server becomes IDLE!
	_, _, _ = st.ReleaseGrant(gB.ID, "", false, "platform")
	h.Send(devID, hub.ServerMessage{Type: "lease_return", GrantID: gB.ID, AccountID: accID, Reason: "test return"})

	waitFor("server reclaims refresh_owner and returns to IDLE", func() bool {
		acc, tok, err := st.GetAccountTokens(accID)
		return err == nil && acc.Mode == store.ModeIdle && acc.RefreshOwner == store.RefreshOwnerServer && tok.RefreshToken == "rt-codex-self-rotated-999"
	})
	waitFor("personal auth.json restored after Mode B return", func() bool {
		b, err := os.ReadFile(filepath.Join(codexHome, "auth.json"))
		return err == nil && string(b) == personalAuth
	})
}
