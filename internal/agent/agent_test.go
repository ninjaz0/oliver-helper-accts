package agent_test

import (
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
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

const personalAuth = `{"auth_mode":"chatgpt","tokens":{"account_id":"personal","access_token":"private-at","refresh_token":"private-rt"}}`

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

// hosted is a computer that has taken a login from the server.
type hosted struct {
	d               *agent.Daemon
	home, dir, auth string
}

func host(t *testing.T, home, dir string, push hub.ServerMessage, stash *agent.PersonalStash) hosted {
	t.Helper()
	if home == "" {
		home, dir = t.TempDir(), t.TempDir()
		if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(personalAuth), 0600); err != nil {
			t.Fatal(err)
		}
	}
	d := agent.NewDaemon("", nil, dir, []string{home})
	d.PersonalStash = stash
	if err := d.ApplyPushForTest(push); err != nil {
		t.Fatal(err)
	}
	return hosted{d, home, dir, filepath.Join(home, "auth.json")}
}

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
