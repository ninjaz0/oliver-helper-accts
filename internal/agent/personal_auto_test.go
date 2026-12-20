package agent_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// personalAuthJSON builds a realistic personal ChatGPT auth.json with consistent JWT/outer claims.
func personalAuthJSON(email, account, user, rt string) []byte {
	jwt := makeFullJWT(email, account, user, time.Now().Add(4*time.Hour).Unix())
	return fmt.Appendf(nil, `{"auth_mode":"chatgpt","tokens":{"id_token":%q,"access_token":%q,"refresh_token":%q,"account_id":%q}}`, jwt, jwt, rt, account)
}

// legacyBakPath mirrors CodexWriter's per-home stash layout for the single-slot auth.json.bak.
func legacyBakPath(stateDir, home string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(home)))
	return filepath.Join(stateDir, "stash", hex.EncodeToString(sum[:8]), "auth.json.bak")
}

func writeFile0600(t *testing.T, path string, raw []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".tmp", raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		t.Fatal(err)
	}
}

func slotIDs(slots []agent.PersonalSlotMeta) []string {
	ids := make([]string, 0, len(slots))
	for _, s := range slots {
		ids = append(ids, s.ID)
	}
	return ids
}

func TestPreTakeoverAutoCapturesNewPersonalLogin(t *testing.T) {
	for _, tc := range []struct {
		name    string
		push    hub.ServerMessage
		secrets []string
	}{
		{"mode-a-share", sharePush("grt_a", "acc_a", 1, "at-share-1"), []string{"at-share-1", "server-managed-refresh-token", vault.PlaceholderRefreshToken}},
		{"mode-b-lease", leasePush(), []string{"lease-rt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, dir := t.TempDir(), t.TempDir()
			// A legacy backup from a prior takeover cycle already exists, so the writer's
			// stash-once backup will NOT preserve the newly logged-in personal account.
			oldBak := personalAuthJSON("old@example.com", "ws-old", "usr-me", "personal-rt-old")
			bak := legacyBakPath(dir, home)
			writeFile0600(t, bak, oldBak)
			writeFile0600(t, filepath.Join(home, "auth.json"), personalAuthJSON("new@example.com", "ws-new", "usr-me", "personal-rt-new"))

			ps := agent.NewPersonalStash(dir)
			stashPath := filepath.Join(dir, "personal-stash.json")
			g := newGateway(t, home, dir, 10*time.Millisecond, func(d *agent.Daemon) { d.PersonalStash = ps })
			requireAbsent(t, stashPath) // Nothing scanned before the push: only the pre-takeover hook can save it.

			g.push(tc.push)

			if bytes.Contains(readFile(t, g.auth), []byte("personal-rt-new")) {
				t.Fatal("push did not take over auth.json")
			}
			if !bytes.Equal(readFile(t, bak), oldBak) {
				t.Fatal("legacy auth.json.bak unexpectedly replaced")
			}
			stash := readFile(t, stashPath)
			if !bytes.Contains(stash, []byte("personal-rt-new")) {
				t.Fatal("new personal login was not saved before the managed push overwrote auth.json")
			}
			for _, secret := range tc.secrets {
				if bytes.Contains(stash, []byte(secret)) {
					t.Fatalf("CRITICAL: managed credential %q captured into personal stash", secret)
				}
			}
			if info, err := os.Stat(stashPath); err != nil || !agent.PrivateFileForTest(stashPath, info) {
				t.Fatalf("personal stash must be 0600: %v %v", info, err)
			}

			sync, err := ps.SyncAndList(g.d.Writer, g.d.CurrentState(), false)
			if err != nil {
				t.Fatal(err)
			}
			ids := slotIDs(sync.Slots)
			if len(ids) != 2 || !slices.Contains(ids, "usr-me|account:ws-new") || !slices.Contains(ids, "usr-me|account:ws-old") {
				t.Fatalf("unexpected slots after takeover: %v", ids)
			}
			if sync.ActiveID != "" {
				t.Fatalf("managed account must not be reported as active personal slot: %q", sync.ActiveID)
			}
		})
	}
}

func TestPersonalStashNeverCapturesManagedCredentials(t *testing.T) {
	stashHas := func(t *testing.T, dir, secret string) bool {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(dir, "personal-stash.json"))
		if os.IsNotExist(err) {
			return false
		}
		if err != nil {
			t.Fatal(err)
		}
		return bytes.Contains(raw, []byte(secret))
	}

	t.Run("mode-a-marker-removed", func(t *testing.T) {
		g := newGateway(t, "", "", 10*time.Millisecond)
		g.push(sharePush("grt_a", "acc_a", 1, "at-share-1"))
		if err := os.Remove(filepath.Join(g.home, ".accts-managed.json")); err != nil {
			t.Fatal(err)
		}
		ps := agent.NewPersonalStash(g.dir)
		for _, st := range []agent.LocalState{g.d.CurrentState(), {}} {
			sync, err := ps.SyncAndList(g.d.Writer, st, false)
			if err != nil {
				t.Fatal(err)
			}
			if sync.ActiveID != "" || slices.Contains(slotIDs(sync.Slots), "usr-acc_a|account:cg-acc_a") {
				t.Fatalf("CRITICAL: Mode A placeholder auth captured: %+v", sync)
			}
		}
		if stashHas(t, g.dir, "at-share-1") || stashHas(t, g.dir, vault.PlaceholderRefreshToken) {
			t.Fatal("CRITICAL: Mode A credential written into personal stash")
		}
	})

	t.Run("mode-b-marker-removed", func(t *testing.T) {
		g := newGateway(t, "", "", 10*time.Millisecond)
		g.push(leasePush())
		if err := os.Remove(filepath.Join(g.home, ".accts-managed.json")); err != nil {
			t.Fatal(err)
		}
		st, hasPending, _, _ := g.d.LocalRuntimeInfo()
		sync, err := agent.NewPersonalStash(g.dir).SyncAndList(g.d.Writer, st, hasPending)
		if err != nil {
			t.Fatal(err)
		}
		if sync.ActiveID != "" || stashHas(t, g.dir, "lease-rt") {
			t.Fatalf("CRITICAL: Mode B lease captured after marker removal: %+v", sync)
		}
	})

	// Stale or empty in-memory state must still never capture an RT the agent knows as managed.
	leaseAuth := personalAuthJSON("lease@example.com", "cg-lease", "usr-lease", "lease-rt-rotated")
	sum := sha256.Sum256([]byte("lease-rt-rotated"))
	for _, tc := range []struct {
		name  string
		state agent.LocalState
		file  string
		body  any
	}{
		{"pending-upload", agent.LocalState{}, "pending-upload.json", hub.AgentMessage{Type: "rt_upload", GrantID: "lease", RefreshToken: "lease-rt-rotated"}},
		{"offline-park", agent.LocalState{}, "offline-park.json", agent.OfflinePark{GrantID: "lease", Tokens: agent.CodexAuthTokens{RefreshToken: "lease-rt-rotated"}}},
		{"last-rt-hash", agent.LocalState{LastRTHash: hex.EncodeToString(sum[:])}, "", nil},
	} {
		t.Run("stale-state-"+tc.name, func(t *testing.T) {
			home, dir := t.TempDir(), t.TempDir()
			writeFile0600(t, filepath.Join(home, "auth.json"), leaseAuth)
			if tc.file != "" {
				raw, _ := json.Marshal(tc.body)
				writeFile0600(t, filepath.Join(dir, tc.file), raw)
			}
			w := agent.NewCodexWriter([]string{home}, dir)
			ps := agent.NewPersonalStash(dir)
			sync, err := ps.SyncAndList(w, tc.state, false)
			if err != nil {
				t.Fatal(err)
			}
			if sync.ActiveID != "" || len(sync.Slots) != 0 || stashHas(t, dir, "lease-rt-rotated") {
				t.Fatalf("CRITICAL: managed lease RT captured: %+v", sync)
			}
			// Control: once the agent no longer tracks it as managed, the same file is a personal login.
			if tc.file != "" {
				if err := os.Remove(filepath.Join(dir, tc.file)); err != nil {
					t.Fatal(err)
				}
			}
			sync, err = ps.SyncAndList(w, agent.LocalState{}, false)
			if err != nil || sync.ActiveID != "usr-lease|account:cg-lease" {
				t.Fatalf("expected control capture, got %+v err=%v", sync, err)
			}
		})
	}

	t.Run("non-chatgpt-and-conflicting-claims", func(t *testing.T) {
		conflictJWT := makeFullJWT("x@example.com", "ws-jwt", "usr-x", time.Now().Add(time.Hour).Unix())
		for _, raw := range []string{
			`{"auth_mode":"apikey","OPENAI_API_KEY":"sk-test-key"}`,
			fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"id_token":%q,"access_token":%q,"refresh_token":"rt-conflict","account_id":"ws-outer"}}`, conflictJWT, conflictJWT),
			`not json`,
		} {
			home, dir := t.TempDir(), t.TempDir()
			writeFile0600(t, filepath.Join(home, "auth.json"), []byte(raw))
			sync, err := agent.NewPersonalStash(dir).SyncAndList(agent.NewCodexWriter([]string{home}, dir), agent.LocalState{}, false)
			if err != nil || len(sync.Slots) != 0 || sync.ActiveID != "" {
				t.Fatalf("captured invalid auth %q: %+v err=%v", raw, sync, err)
			}
		}
	})
}
