package agent

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

const personalLogin = `{"tokens":{"account_id":"personal","refresh_token":"my-login"}}`

func testWriter(t *testing.T) *CodexWriter {
	t.Helper()
	return NewCodexWriter([]string{t.TempDir()}, t.TempDir())
}

func TestReadAuthRequiresStableMarker(t *testing.T) {
	w := testWriter(t)
	home := w.PrimaryHome()
	before := ManagedMarker{ManagedBy: managedBy, GrantID: "original", Mode: "lease"}
	if err := before.write(home, phaseManaged); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(home, "auth.json"), "{}")
	if doc, err := w.readAuthForMarker(before); err != nil || doc == nil {
		t.Fatal("unchanged marker rejected", err)
	}
	// The login has changed since the caller read the original marker.
	if err := os.Remove(filepath.Join(home, managedMarkerFile)); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(home, "auth.json"), personalLogin)
	if doc, err := w.readAuthForMarker(before); err == nil || doc != nil {
		t.Fatal("accepted a login after the marker was removed")
	}
	replaced := before
	replaced.GrantID = "replacement"
	if err := replaced.write(home, phaseManaged); err != nil {
		t.Fatal(err)
	}
	if doc, err := w.readAuthForMarker(before); err == nil || doc != nil {
		t.Fatal("accepted a login after the marker was replaced")
	}
}

func writeTestFile(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func wantFile(t *testing.T, path, want string) {
	t.Helper()
	if got := readTestFile(t, path); got != want {
		t.Fatalf("unexpected contents of %s: got %q, want %q", path, got, want)
	}
}

func wantAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s to be absent, got %v", path, err)
	}
}

func applyTestGrant(t *testing.T, w *CodexWriter, grant, mode string) {
	t.Helper()
	if err := w.ApplyManagedAuth(grant, "account", mode, 42, CodexAuthTokens{
		AccountID: "leased", RefreshToken: "real-refresh", AccessToken: "access",
	}); err != nil {
		t.Fatal(err)
	}
}

func wantWipe(t *testing.T, w *CodexWriter, wantRestored bool) {
	t.Helper()
	if restored, err := w.WipeAndRestore(); err != nil || restored != wantRestored {
		t.Fatalf("wipe restored=%v, want %v, err=%v", restored, wantRestored, err)
	}
}

func TestRestoreWithoutMarkerPreservesPersonalAuth(t *testing.T) {
	w := testWriter(t)
	home := w.PrimaryHome()
	auth, cfg := filepath.Join(home, "auth.json"), filepath.Join(home, "config.toml")
	writeTestFile(t, auth, personalLogin+"\r\n")
	writeTestFile(t, cfg, "# personal\n")
	// Even orphaned backups never authorize a restore.
	if _, err := w.stashOriginals(home, []byte("older"), []byte("older config")); err != nil {
		t.Fatal(err)
	}
	wantWipe(t, w, false)
	path := filepath.Join(home, managedMarkerFile)
	wantAbsent(t, path)
	wantFile(t, auth, personalLogin+"\r\n")
	wantFile(t, cfg, "# personal\n")

	foreign := `{"managed_by":"other","mode":"share"}`
	writeTestFile(t, path, foreign)
	wantWipe(t, w, false)
	wantFile(t, path, foreign)
	writeTestFile(t, path, "{")
	if _, err := w.WipeAndRestore(); err == nil {
		t.Fatal("corrupt marker should fail closed")
	}
	wantFile(t, auth, personalLogin+"\r\n")
	wantFile(t, cfg, "# personal\n")
	wantFile(t, filepath.Join(w.homeStashDir(home), "auth.json.bak"), "older")
}

func TestRepeatedWipeIsIdempotent(t *testing.T) {
	for _, original := range []string{personalLogin, ""} {
		w := testWriter(t)
		auth := filepath.Join(w.PrimaryHome(), "auth.json")
		cfg := filepath.Join(w.PrimaryHome(), "config.toml")
		writeTestFile(t, auth, original)
		writeTestFile(t, cfg, "")
		applyTestGrant(t, w, "grant", "share")
		wantWipe(t, w, true)
		wantWipe(t, w, false)
		wantFile(t, auth, original)
		wantFile(t, cfg, "")
		wantAbsent(t, filepath.Join(w.PrimaryHome(), managedMarkerFile))
		if w.HasStash() {
			t.Fatal("consumed backup is still active")
		}
	}
}

func TestWipeForMismatchedGrantIDDoesNothing(t *testing.T) {
	w := testWriter(t)
	home := w.PrimaryHome()
	writeTestFile(t, filepath.Join(home, "auth.json"), personalLogin)
	applyTestGrant(t, w, "old", "share")
	applyTestGrant(t, w, "new", "share")
	snapshot := map[string]string{}
	for _, name := range []string{"auth.json", "config.toml", managedMarkerFile} {
		snapshot[name] = readTestFile(t, filepath.Join(home, name))
	}
	if restored, err := w.WipeAndRestoreForGrant("old"); restored || err != nil {
		t.Fatalf("stale wipe restored=%v err=%v", restored, err)
	}
	for name, contents := range snapshot {
		wantFile(t, filepath.Join(home, name), contents)
	}
	if restored, err := w.WipeAndRestoreForGrant("new"); !restored || err != nil {
		t.Fatalf("current wipe restored=%v err=%v", restored, err)
	}
	wantFile(t, filepath.Join(home, "auth.json"), personalLogin)
}

func TestCrashBetweenAuthAndMarkerWritePreservesStash(t *testing.T) {
	for _, mode := range []string{"share", "lease"} {
		t.Run(mode, func(t *testing.T) {
			w := testWriter(t)
			home := w.PrimaryHome()
			auth, cfg := filepath.Join(home, "auth.json"), filepath.Join(home, "config.toml")
			writeTestFile(t, auth, personalLogin)
			writeTestFile(t, cfg, "model = 'personal'\n")
			applyTestGrant(t, w, "one", mode)
			// Simulate the legacy crash window or a manually deleted marker.
			if err := os.Remove(filepath.Join(home, managedMarkerFile)); err != nil {
				t.Fatal(err)
			}
			applyTestGrant(t, w, "two", mode)
			wantFile(t, filepath.Join(w.homeStashDir(home), "auth.json.bak"), personalLogin)
			wantFile(t, filepath.Join(w.homeStashDir(home), "config.toml.bak"), "model = 'personal'\n")
			// A crash after the auth rename leaves the write-ahead marker.
			m, err := w.ReadPrimaryMarker()
			if err != nil {
				t.Fatal(err)
			}
			if err := m.write(home, phasePreparing); err != nil {
				t.Fatal(err)
			}
			wantWipe(t, NewCodexWriter(w.Homes, filepath.Dir(w.StashDir)), true)
			wantFile(t, auth, personalLogin)
			wantFile(t, cfg, "model = 'personal'\n")
		})
	}
}

func TestReapplyDoesNotStashPlaceholderOrGeneratedConfig(t *testing.T) {
	w := testWriter(t)
	home := w.PrimaryHome()
	applyTestGrant(t, w, "one", "share")
	if err := os.Remove(filepath.Join(home, managedMarkerFile)); err != nil {
		t.Fatal(err)
	}
	applyTestGrant(t, w, "two", "share")
	if w.HasStash() {
		t.Fatal("placeholder login stashed as personal")
	}
	wantWipe(t, w, false)
	wantAbsent(t, filepath.Join(home, "auth.json"))
	wantAbsent(t, filepath.Join(home, "config.toml"))
}

func TestPreparingRetryRecognizesOnlyStashedOriginal(t *testing.T) {
	w := testWriter(t)
	home := w.PrimaryHome()
	auth := filepath.Join(home, "auth.json")
	writeTestFile(t, auth, personalLogin)
	if _, err := w.stashOriginals(home, []byte(personalLogin), nil); err != nil {
		t.Fatal(err)
	}
	m := ManagedMarker{ManagedBy: managedBy, GrantID: "g", Mode: "share", ConfigCreatedByAgent: true}
	if err := m.write(home, phasePreparing); err != nil {
		t.Fatal(err)
	}
	applyTestGrant(t, w, "g", "share")
	if err := m.write(home, phasePreparing); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, auth, "new login")
	if err := w.ApplyManagedAuth("g", "a", "share", 2, CodexAuthTokens{}); err == nil {
		t.Fatal("preparing retry overwrote a replacement login")
	}
	wantFile(t, auth, "new login")
	wantFile(t, filepath.Join(w.homeStashDir(home), "auth.json.bak"), personalLogin)
}

func TestApplyAbortsOnReadFailure(t *testing.T) {
	for _, name := range []string{"auth.json", "config.toml", managedMarkerFile} {
		t.Run(name, func(t *testing.T) {
			w := testWriter(t)
			home := w.PrimaryHome()
			if err := os.Mkdir(filepath.Join(home, name), 0700); err != nil {
				t.Fatal(err)
			}
			if err := w.ApplyManagedAuth("g", "a", "share", 1, CodexAuthTokens{}); err == nil {
				t.Fatal("read error ignored")
			}
			for _, other := range []string{"auth.json", "config.toml", managedMarkerFile} {
				if other != name {
					wantAbsent(t, filepath.Join(home, other))
				}
			}
		})
	}
}

func TestRestoreRetryPreservesAlreadyRestoredLeaseLogin(t *testing.T) {
	w := testWriter(t)
	home := w.PrimaryHome()
	auth, cfg := filepath.Join(home, "auth.json"), filepath.Join(home, "config.toml")
	// The personal login and the lease can have the same account ID.
	original := `{"tokens":{"account_id":"leased","refresh_token":"my-own-session"}}`
	writeTestFile(t, auth, original)
	applyTestGrant(t, w, "grant", "lease")
	if err := os.Remove(cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(cfg, 0700); err != nil {
		t.Fatal(err)
	}
	if restored, err := w.WipeAndRestore(); !restored || err == nil {
		t.Fatalf("expected interruption after auth restore, restored=%v err=%v", restored, err)
	}
	m, err := w.ReadPrimaryMarker()
	if err != nil || m.Phase != "restoring" || w.HasStash() {
		t.Fatalf("restore lost progress: marker=%+v err=%v", m, err)
	}
	wantFile(t, auth, original)
	if err := os.Remove(cfg); err != nil {
		t.Fatal(err)
	}
	wantWipe(t, w, false)
	wantFile(t, auth, original)
	wantAbsent(t, filepath.Join(home, managedMarkerFile))
}

func accountJWT(account string) string {
	payload := `{"https://api.openai.com/auth":{"chatgpt_account_id":"` + account + `"}}`
	return "e30." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".sig"
}

func TestWipeDoesNotDeleteUserReplacedPersonalAuth(t *testing.T) {
	for _, tc := range []struct{ mode, login string }{
		{"share", personalLogin}, {"lease", personalLogin},
		{"lease", `{"tokens":{"id_token":"` + accountJWT("personal") + `"}}`},
		{"lease", `{"OPENAI_API_KEY":"personal"}`},
		{"share", "partially-written"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			w := testWriter(t)
			auth := filepath.Join(w.PrimaryHome(), "auth.json")
			cfg := filepath.Join(w.PrimaryHome(), "config.toml")
			writeTestFile(t, auth, "previous login")
			writeTestFile(t, cfg, "model = 'previous'\n")
			applyTestGrant(t, w, "one", tc.mode)
			writeTestFile(t, auth, tc.login)
			writeTestFile(t, cfg, "model = 'mine'\n")
			wantWipe(t, w, false)
			wantFile(t, auth, tc.login)
			wantFile(t, cfg, "model = 'mine'\n")
			wantAbsent(t, filepath.Join(w.PrimaryHome(), managedMarkerFile))
			archived, err := filepath.Glob(w.homeStashDir(w.PrimaryHome()) + "-previous-*/originals")
			if err != nil || len(archived) != 1 {
				t.Fatalf("missing archived originals: %v %v", archived, err)
			}
			wantFile(t, filepath.Join(archived[0], "auth.json.bak"), "previous login")
			// A future takeover must restore the replacement, not stale data.
			applyTestGrant(t, w, "two", "share")
			wantWipe(t, w, true)
			wantFile(t, auth, tc.login)
			wantFile(t, cfg, "model = 'mine'\n")
		})
	}
}

func TestModeBWritesOnlySingleAuthoritativeHome(t *testing.T) {
	w := testWriter(t)
	secondary := t.TempDir()
	w.Homes = append(w.Homes, secondary)
	writeTestFile(t, filepath.Join(secondary, "auth.json"), personalLogin)
	applyTestGrant(t, w, "lease-grant", "lease")
	live, digest, err := w.ReadPrimaryAuth()
	if err != nil || live.Tokens.RefreshToken != "real-refresh" {
		t.Fatalf("missing lease credential: %v", err)
	}
	m, err := w.ReadPrimaryMarker()
	if err != nil || m.ManagedBy != managedBy || m.Phase != "managed" || m.Mode != "lease" ||
		m.GrantID != "lease-grant" || m.AccountID != "account" || m.Generation != 42 ||
		m.ChatGPTAccountID != "leased" || m.AuthSHA256 != digest || !m.ConfigCreatedByAgent ||
		m.ConfigManagedSHA256 != fileSHA256([]byte(fileStoreSetting+"\n")) || m.UpdatedAt == "" {
		t.Fatalf("unexpected lease marker: %+v err=%v", m, err)
	}
	wantFile(t, filepath.Join(secondary, "auth.json"), personalLogin)
	wantAbsent(t, filepath.Join(secondary, managedMarkerFile))
	wantAbsent(t, filepath.Join(secondary, "config.toml"))
	wantWipe(t, w, false)
	applyTestGrant(t, w, "share-grant", "share")
	for _, home := range w.Homes {
		var doc CodexAuthFile
		raw := readTestFile(t, filepath.Join(home, "auth.json"))
		if json.Unmarshal([]byte(raw), &doc) != nil || doc.Tokens.RefreshToken != vault.PlaceholderRefreshToken {
			t.Error("share grant must use a placeholder in every home")
		}
	}
	wantWipe(t, w, true)
	wantFile(t, filepath.Join(secondary, "auth.json"), personalLogin)
}

func TestRotatedLeaseWorkspaceAloneIsNotOwnership(t *testing.T) {
	w := testWriter(t)
	if err := w.ApplyManagedAuth("g", "a", "lease", 1, CodexAuthTokens{AccessToken: accountJWT("leased")}); err != nil {
		t.Fatal(err)
	}
	m, err := w.ReadPrimaryMarker()
	if err != nil || m.ChatGPTAccountID != "leased" {
		t.Fatalf("missing JWT account: %+v err=%v", m, err)
	}
	auth := filepath.Join(w.PrimaryHome(), "auth.json")
	writeTestFile(t, auth, `{"tokens":{"id_token":"`+accountJWT("leased")+`","refresh_token":"rotated"}}`)
	wantWipe(t, w, false)
	wantFile(t, auth, `{"tokens":{"id_token":"`+accountJWT("leased")+`","refresh_token":"rotated"}}`)
}

func TestDiscoverCodexHomesExplicitOverridesEnv(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	env, explicit := filepath.Join(root, "env"), filepath.Join(root, "explicit")
	t.Setenv("CODEX_HOME", env)
	if got := DiscoverCodexHomes(nil); !slices.Equal(got, []string{env}) {
		t.Fatalf("environment fallback: %v", got)
	}
	if got := DiscoverCodexHomes([]string{explicit, explicit + "/."}); !slices.Equal(got, []string{explicit}) {
		t.Fatalf("explicit homes: %v", got)
	}
	t.Setenv("CODEX_HOME", "")
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	if got := DiscoverCodexHomes(nil); !slices.Equal(got, []string{filepath.Join(root, ".codex")}) {
		t.Fatalf("home fallback: %v", got)
	}
	link := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(root, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation unavailable: %v", err)
		}
		t.Fatal(err)
	}
	for _, path := range []string{root, explicit} {
		alias := filepath.Join(link, strings.TrimPrefix(path, root))
		got := DiscoverCodexHomes([]string{alias, path})
		if !slices.Equal(got, []string{path}) {
			t.Fatalf("symlink or missing child not canonicalized: %v", got)
		}
	}
}

func TestEnsureFileCredentialStoreTOMLEdgeCases(t *testing.T) {
	const setting = `cli_auth_credentials_store = "file"`
	const stringsAndArrays = `# [comment]
title = "# [not a table] \""
text = """
[sec]
cli_auth_credentials_store = "inside a string"
"""
other = '''
[[also.not.a.table]]
# [comment]
'''
matrix = [
  [1, 2], # ] ]
  [3, 4],
]
`
	const table = "[[profiles.work]] # profile\ncli_auth_credentials_store = 'keyring'\n"
	for _, tc := range []struct{ name, input, want string }{
		{"new", "", setting + "\n"},
		{"BOM and CRLF", "\uFEFF# preface\r\n[table]\r\nk=2\r\n", "\uFEFF# preface\r\n" + setting + "\r\n[table]\r\nk=2\r\n"},
		{"bare", "\uFEFFcli_auth_credentials_store = 'keyring' # keep\r\n", "\uFEFF" + setting + " # keep\r\n"},
		{"double quoted", stringsAndArrays + "\"cli_auth_credentials_store\" = \"auto\" # keep\n" + table,
			stringsAndArrays + "\"cli_auth_credentials_store\" = \"file\" # keep\n" + table},
		{"literal key", "  'cli_auth_credentials_store'\t= 'auto' # comment",
			"  'cli_auth_credentials_store'\t= \"file\" # comment"},
		{"multiline value", "cli_auth_credentials_store = '''\nauto''' # keep\n", setting + " # keep\n"},
		{"nested arrays", stringsAndArrays + table, stringsAndArrays + setting + "\n" + table},
		{"table only", table, setting + "\n" + table},
		{"similar keys", "cli_auth_credentials_store_suffix = '# ['\n", setting + "\ncli_auth_credentials_store_suffix = '# ['\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			if tc.input != "" {
				writeTestFile(t, path, tc.input)
			}
			for range 2 {
				if err := (&CodexWriter{}).ensureFileCredentialStore(path); err != nil {
					t.Fatal(err)
				}
				wantFile(t, path, tc.want)
			}
		})
	}
	t.Run("no residual generated file", func(t *testing.T) {
		w := testWriter(t)
		applyTestGrant(t, w, "g", "share")
		wantWipe(t, w, false)
		wantAbsent(t, filepath.Join(w.PrimaryHome(), "config.toml"))
	})
}

func TestUserChangesToGeneratedConfigSurviveRefreshAndWipe(t *testing.T) {
	w := testWriter(t)
	applyTestGrant(t, w, "g", "share")
	cfg := filepath.Join(w.PrimaryHome(), "config.toml")
	edited := fileStoreSetting + "\nmodel = 'mine'\n"
	writeTestFile(t, cfg, edited)
	applyTestGrant(t, w, "g", "share")
	wantWipe(t, w, false)
	wantFile(t, cfg, edited)
}

func TestValidateServerURLRejectsHTTP(t *testing.T) {
	for _, raw := range []string{"http://localhost", "http://127.0.0.1:8788", "http://[::1]:8788"} {
		if _, err := ValidateServerURL(raw, false); err == nil {
			t.Errorf("accepted plaintext by default: %s", raw)
		}
		if _, err := ValidateServerURL(raw, true); err != nil {
			t.Errorf("rejected opted-in loopback %s: %v", raw, err)
		}
	}
	for _, raw := range []string{
		"http://example.com", "http://localhost.example.com", "http://127.0.0.1@example.com",
		"http://0.0.0.0", "https:///empty-host", "https://:8788", "https://user:pass@example.com",
		"https://example.com?", "https://example.com?q", "https://example.com#", "https://example.com#f",
		"file:///test", "ws://localhost", "localhost", "",
	} {
		if _, err := ValidateServerURL(raw, true); err == nil {
			t.Errorf("accepted unsafe URL %q", raw)
		}
	}
	if u, err := ValidateServerURL("https://example.com:8788/api", false); err != nil || u.Hostname() != "example.com" || u.Path != "/api" {
		t.Fatalf("valid HTTPS base rejected: %v, %v", u, err)
	}
}

func TestDetectAppInfoCachesProbeButNotHomes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test CLI uses a POSIX shell")
	}
	dir := t.TempDir()
	bin, log := filepath.Join(dir, "codex"), filepath.Join(dir, "log")
	writeTestFile(t, bin, "#!/bin/sh\necho \"$1\" >> \"$PROBE_LOG\"\necho 'codex-cli test-version'\n")
	if err := os.Chmod(bin, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PROBE_LOG", log)
	t.Setenv("PATH", dir)
	expire := func() {
		appInfoCache.Lock()
		appInfoCache.expires = time.Time{}
		appInfoCache.Unlock()
	}
	expire()
	t.Cleanup(expire)
	var wg sync.WaitGroup
	for _, home := range []string{"first", "second", "third"} {
		wg.Go(func() {
			info := DetectAppInfo([]string{home})
			if info.CodexCLIVersion != "test-version" || !slices.Equal(info.CodexHomes, []string{home}) {
				t.Errorf("unexpected cached result: %+v", info)
			}
		})
	}
	wg.Wait()
	wantFile(t, log, "--version\n")
	expire()
	if info := DetectAppInfo(nil); info.CodexHomes == nil || len(info.CodexHomes) > 0 {
		t.Errorf("empty homes should be a non-nil slice: %+v", info)
	}
	wantFile(t, log, "--version\n--version\n")
}

func TestRestorePinsOriginalUntilConsumed(t *testing.T) {
	for _, when := range []string{"preparing", "managed", "wrong backup", "new login", "new backup"} {
		t.Run(when, func(t *testing.T) {
			w := testWriter(t)
			h := w.PrimaryHome()
			auth, backup := filepath.Join(h, "auth.json"), filepath.Join(w.homeStashDir(h), "auth.json.bak")
			writeTestFile(t, auth, personalLogin)
			applyTestGrant(t, w, "g", "share")
			const other = `{"OPENAI_API_KEY":"other"}`
			switch when {
			case "preparing", "managed", "wrong backup":
				phase := when
				if when == "wrong backup" {
					phase = phaseRestoring
					writeTestFile(t, backup, other)
				}
				m, err := ReadMarker(h)
				if err != nil {
					t.Fatal(err)
				}
				if err := m.write(h, phase); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(auth); err != nil {
					t.Fatal(err)
				}
			case "new login", "new backup":
				w.beforeWrite = func(p string) error {
					if p == backup {
						if when == "new login" {
							writeTestFile(t, auth, other)
						} else {
							writeTestFile(t, backup, other)
						}
					}
					return nil
				}
			}
			if _, err := w.WipeAndRestore(); err == nil {
				t.Error("consumed an unverified backup")
			}
			switch when {
			case "new login":
				wantFile(t, auth, other)
			case "new backup":
				wantFile(t, auth, personalLogin)
			default:
				wantAbsent(t, auth)
			}
			if when == "new backup" || when == "wrong backup" {
				wantFile(t, backup, other)
			} else {
				wantFile(t, backup, personalLogin)
			}
		})
	}
}
