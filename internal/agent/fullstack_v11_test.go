// Full-stack v1.1 integration test suite exercising real W2-A Control Plane + real W2-B Agent.
// Copy into internal/agent/fullstack_v11_test.go after W2-A and W2-B both merge into main.
package agent_test

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

func makeFullJWT(email, cgAccID, cgUserID string, exp int64) string {
	h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`))
	b, _ := json.Marshal(map[string]any{
		"email": email,
		"exp":   exp,
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": cgAccID,
			"chatgpt_user_id":    cgUserID,
			"chatgpt_plan_type":  "plus",
		},
	})
	return h + "." + base64.RawURLEncoding.EncodeToString(b) + ".sig"
}

func writeCertPEM(t *testing.T, ts *httptest.Server) string {
	t.Helper()
	caPath := filepath.Join(t.TempDir(), "server-ca.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw})
	if err := os.WriteFile(caPath, certPEM, 0600); err != nil {
		t.Fatal(err)
	}
	return caPath
}

func TestFullStackV11AgentServerIntegration(t *testing.T) {
	now := time.Now().UTC()
	var seq atomic.Int32
	fakeOAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := seq.Add(1)
		tok := makeFullJWT("lease@example.com", "cg-v11", "usr-v11", now.Add(6*time.Hour).Unix())
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  tok,
			"refresh_token": fmt.Sprintf("rt-srv-gen-%d", n),
			"id_token":      tok,
			"expires_in":    21600,
		})
	}))
	defer fakeOAuth.Close()

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	v, err := vault.New(key)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "v11.db"), v)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	oa := oauth.NewClient()
	defer oa.CloseIdleConnections()
	oa.AuthBaseURL = fakeOAuth.URL
	oa.ChatGPTBaseURL = fakeOAuth.URL
	h := hub.New()
	coord := scheduler.New(st, oa, h, scheduler.DefaultConfig())
	srv := server.New(st, oa, coord, h, server.Config{AdminKey: "admin-key-v11-12345678901234567890"})

	agentTS := httptest.NewUnstartedServer(srv.AgentHandler())
	agentTS.TLS = server.AgentTLSConfig()
	agentTS.StartTLS()
	defer agentTS.Close()

	caPath := writeCertPEM(t, agentTS)

	tenID, err := st.CreateTenant(store.TenantInput{Username: store.NewID("u"), Password: "password-123456",
		Name: "V11租户", MaxDevices: 5, MaxSharedGrants: 5, MaxLeases: 2,
	}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	seedTok := makeFullJWT("lease@example.com", "cg-v11", "usr-v11", now.Add(4*time.Hour).Unix())
	accID, _, _, err := st.UpsertAccount(store.AccountUpsertInput{
		Label: "V11号", Email: "lease@example.com", ChatGPTAccountID: "cg-v11", ChatGPTUserID: "usr-v11", PlanType: "plus",
		DispatchMode: store.GrantLease,
		ATExpiresAt:  now.Add(4 * time.Hour).Unix(),
		Bundle: vault.TokenBundle{
			AccessToken: seedTok, RefreshToken: "rt-seed-v11", IDToken: seedTok, ChatGPTAccountID: "cg-v11",
		},
		Actor: "platform",
	})
	if err != nil {
		t.Fatal(err)
	}
	code, _, err := st.CreateEnrollmentCode(tenID, "", "platform")
	if err != nil {
		t.Fatal(err)
	}

	stateDir := filepath.Join(t.TempDir(), "agent-state")
	codexHome := filepath.Join(t.TempDir(), ".codex")
	if err := os.MkdirAll(codexHome, 0700); err != nil {
		t.Fatal(err)
	}
	personalAuth := `{"auth_mode":"chatgpt","tokens":{"access_token":"personal-at-v11","refresh_token":"personal-rt-v11","account_id":"cg-personal"}}`
	if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(personalAuth), 0600); err != nil {
		t.Fatal(err)
	}

	idPath := filepath.Join(stateDir, "device.pem")
	cert, oldFP, err := agent.LoadOrCreateIdentity(idPath, true)
	if err != nil {
		t.Fatal(err)
	}
	hc, err := agent.NewMTLSClient(cert, caPath)
	if err != nil {
		t.Fatal(err)
	}

	devID, _, err := agent.Enroll(context.Background(), agentTS.URL, hc, code, "V11-Mac", []string{codexHome})
	if err != nil {
		t.Fatalf("Enroll failed: %v", err)
	}

	waitFor := func(desc string, cond func() bool) {
		t.Helper()
		dl := time.Now().Add(5 * time.Second)
		for time.Now().Before(dl) {
			if cond() {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for: %s", desc)
	}

	// 1. Start daemon #1, issue Mode B lease, verify delivered & acknowledged.
	startDaemon := func(client *http.Client) (*agent.Daemon, context.CancelFunc, <-chan error) {
		d := agent.NewDaemon(agentTS.URL, client, stateDir, []string{codexHome})
		d.WatchPeriod = 60 * time.Millisecond
		d.HeartbeatSec = 400 * time.Millisecond
		d.PullCheckSec = 400 * time.Millisecond
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- d.Run(ctx) }()
		return d, cancel, done
	}

	d1, stop1, done1 := startDaemon(hc)
	waitFor("device online (run 1)", func() bool { return h.IsOnline(devID) })

	g1, _, _, err := coord.IssueGrant(context.Background(), accID, devID, store.GrantLease, "", 60, "platform")
	if err != nil {
		t.Fatalf("IssueGrant lease failed: %v", err)
	}
	waitFor("lease acked on server", func() bool {
		g, err := st.GetActiveGrantForDevice(devID)
		return err == nil && g != nil && g.ID == g1.ID && g.LastAckGeneration >= 2
	})

	// 2. Disconnect daemon #1, simulate Codex rotating RT offline, start daemon #2 ->
	//    reconnect must send grant_state (NO rollback!) and upload offline RT!
	stop1()
	<-done1
	waitFor("device offline after stop1", func() bool { return !h.IsOnline(devID) })

	offlineTok := makeFullJWT("lease@example.com", "cg-v11", "usr-v11", now.Add(9*time.Hour).Unix())
	rotDoc := agent.CodexAuthFile{
		AuthMode: "chatgpt",
		Tokens: agent.CodexAuthTokens{
			IDToken:      offlineTok,
			AccessToken:  offlineTok,
			RefreshToken: "rt-offline-rotated-v11",
			AccountID:    "cg-v11",
		},
		LastRefresh: time.Now().UTC().Format(time.RFC3339),
	}
	rotRaw, _ := json.MarshalIndent(rotDoc, "", "  ")
	if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), rotRaw, 0600); err != nil {
		t.Fatal(err)
	}

	d2, stop2, done2 := startDaemon(hc)
	waitFor("offline rotated RT uploaded on reconnect without rollback", func() bool {
		_, tok, err := st.GetAccountTokens(accID)
		return err == nil && tok.RefreshToken == "rt-offline-rotated-v11"
	})
	liveAfterReconnect, _, err := d2.Writer.ReadPrimaryAuth()
	if err != nil || liveAfterReconnect.Tokens.RefreshToken != "rt-offline-rotated-v11" {
		t.Fatalf("local auth.json was rolled back on reconnect: %+v err=%v", liveAfterReconnect, err)
	}

	// 3. Server-initiated two-phase WS lease_return -> return_upload -> return_uploaded -> wipe -> return_ack!
	_, _, err = st.ReleaseGrant(g1.ID, "", false, "platform")
	if err != nil {
		t.Fatal(err)
	}
	h.Send(devID, hub.ServerMessage{Type: "lease_return", GrantID: g1.ID, AccountID: accID, Reason: "v11 ws return"})
	waitFor("two-phase WS return restores server owner and IDLE", func() bool {
		acc, tok, err := st.GetAccountTokens(accID)
		return err == nil && acc.Mode == store.ModeIdle && acc.RefreshOwner == store.RefreshOwnerServer && tok.RefreshToken == "rt-offline-rotated-v11"
	})
	waitFor("personal auth.json restored byte-for-byte after WS return", func() bool {
		raw, err := os.ReadFile(filepath.Join(codexHome, "auth.json"))
		return err == nil && string(raw) == personalAuth
	})

	// 4. Issue second Mode B lease, stop daemon, test two-phase HTTP VoluntaryReturn!
	g2, _, _, err := coord.IssueGrant(context.Background(), accID, devID, store.GrantLease, "", 60, "platform")
	if err != nil {
		t.Fatalf("second IssueGrant lease failed: %v", err)
	}
	waitFor("second lease delivered", func() bool {
		g, err := st.GetActiveGrantForDevice(devID)
		return err == nil && g != nil && g.ID == g2.ID && g.LastAckGeneration > 0
	})
	stop2()
	<-done2

	dCLI := agent.NewDaemon(agentTS.URL, hc, stateDir, []string{codexHome})
	if err := dCLI.VoluntaryReturn(context.Background()); err != nil {
		t.Fatalf("HTTP two-phase VoluntaryReturn failed: %v", err)
	}
	accAfterCLI, _, err := st.GetAccountTokens(accID)
	if err != nil || accAfterCLI.Mode != store.ModeIdle || accAfterCLI.RefreshOwner != store.RefreshOwnerServer {
		t.Fatalf("expected account IDLE/server after HTTP VoluntaryReturn, got %+v err=%v", accAfterCLI, err)
	}
	if got, err := os.ReadFile(filepath.Join(codexHome, "auth.json")); err != nil || string(got) != personalAuth {
		t.Fatalf("personal auth.json not restored after HTTP VoluntaryReturn: %q err=%v", string(got), err)
	}

	// 5. Real mTLS RenewIdentity -> old cert rejected, new cert succeeds!
	newFP, err := agent.RenewIdentity(context.Background(), agentTS.URL, hc, idPath)
	if err != nil || newFP == "" || newFP == oldFP {
		t.Fatalf("RenewIdentity failed: newFP=%q oldFP=%q err=%v", newFP, oldFP, err)
	}
	if _, err := agent.FetchRemoteState(context.Background(), agentTS.URL, hc); err == nil {
		t.Fatal("expected old mTLS client cert to be rejected after RenewIdentity")
	}
	newCert, loadedFP, err := agent.LoadOrCreateIdentity(idPath, false)
	if err != nil || loadedFP != newFP {
		t.Fatalf("reloaded identity mismatch: loadedFP=%q newFP=%q err=%v", loadedFP, newFP, err)
	}
	hcNew, err := agent.NewMTLSClient(newCert, caPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := agent.FetchRemoteState(context.Background(), agentTS.URL, hcNew); err != nil {
		t.Fatalf("expected renewed cert to succeed on FetchRemoteState, got %v", err)
	}

	// 6. Mode B personal account switch -> watcher refuses to upload foreign personal RT,
	//    and server vault never receives personal RT; wipe/return preserves user's personal auth.json!
	_, stop3, done3 := startDaemon(hcNew)
	defer stop3()
	waitFor("device online with renewed cert", func() bool { return h.IsOnline(devID) })

	g3, _, _, err := coord.IssueGrant(context.Background(), accID, devID, store.GrantLease, "", 60, "platform")
	if err != nil {
		t.Fatalf("third IssueGrant lease failed: %v", err)
	}
	waitFor("third lease delivered", func() bool {
		g, err := st.GetActiveGrantForDevice(devID)
		return err == nil && g != nil && g.ID == g3.ID && g.LastAckGeneration > 0
	})
	otherTok := makeFullJWT("someone-else@example.com", "cg-personal-999", "usr-personal-999", now.Add(9*time.Hour).Unix())
	switchedDoc := agent.CodexAuthFile{
		AuthMode: "chatgpt",
		Tokens: agent.CodexAuthTokens{
			IDToken:      otherTok,
			AccessToken:  otherTok,
			RefreshToken: "rt-my-private-personal-account-NEVER-UPLOAD",
			AccountID:    "cg-personal-999",
		},
		LastRefresh: time.Now().UTC().Format(time.RFC3339),
	}
	switchedRaw, _ := json.MarshalIndent(switchedDoc, "", "  ")
	if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), switchedRaw, 0600); err != nil {
		t.Fatal(err)
	}
	// Let several watch ticks run; server MUST NOT receive personal RT.
	time.Sleep(250 * time.Millisecond)
	_, tokAfterSwitch, err := st.GetAccountTokens(accID)
	if err != nil || tokAfterSwitch.RefreshToken == "rt-my-private-personal-account-NEVER-UPLOAD" {
		t.Fatalf("CRITICAL: personal RT leaked to server vault! tok=%q err=%v", tokAfterSwitch.RefreshToken, err)
	}

	// 7. Real RevokeDevice while online -> daemon confirms revocation, exits, preserves user's switched personal auth.json,
	//    and revoked cert cannot re-enroll!
	if _, err := st.RevokeDevice(devID, "", "v11 fullstack revoke", "platform"); err != nil {
		t.Fatal(err)
	}
	h.DisconnectWithCode(devID, hub.CloseCodeDeviceRevoked, "device revoked", &hub.ServerMessage{Type: "revoked", Reason: "v11 fullstack revoke"})

	select {
	case runErr := <-done3:
		if runErr == nil {
			t.Fatal("expected daemon to exit with error after revocation")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not exit after CloseCodeDeviceRevoked")
	}
	if got, err := os.ReadFile(filepath.Join(codexHome, "auth.json")); err != nil || string(got) != string(switchedRaw) {
		t.Fatalf("user's personal switched auth.json damaged on revoke: %q err=%v", string(got), err)
	}
	_, tokAfterRevoke, _ := st.GetAccountTokens(accID)
	if tokAfterRevoke.RefreshToken == "rt-my-private-personal-account-NEVER-UPLOAD" {
		t.Fatal("CRITICAL: personal RT uploaded during revoke/return!")
	}
	code2, _, _ := st.CreateEnrollmentCode(tenID, "", "platform")
	if _, _, err := agent.Enroll(context.Background(), agentTS.URL, hcNew, code2, "ShouldFail", []string{codexHome}); err == nil {
		t.Fatal("expected revoked certificate to be blocked from re-enrollment")
	}
	_ = d1
	_ = tls.VersionTLS13
}
