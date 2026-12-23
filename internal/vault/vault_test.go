package vault

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestExclusiveProfileBoundToRecord(t *testing.T) {
	v, err := New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	const id, email, password, seed = "demo", "demo@example.test", " ---- 中文 $% ! ", "EXAMPLE"
	sealed, err := v.SealExclusiveProfile(id, email, ExclusiveProfile{Password: password, TOTPSecret: seed})
	if err != nil {
		t.Fatal(err)
	}
	if err := v.VerifyExclusiveProfile(id, email, sealed); err != nil {
		t.Fatal(err)
	}
	if v.VerifyExclusiveProfile(id+"2", email, sealed) == nil || v.VerifyExclusiveProfile(id, "other@example.test", sealed) == nil {
		t.Fatal("profile was not bound to its ID and email")
	}
	raw, err := v.open(sealed, exclusiveProfileAAD(id, email))
	defer clear(raw)
	var body struct{ Password, TOTPSecret string }
	if err != nil || json.Unmarshal(raw, &body) != nil || body.Password != password || body.TOTPSecret != seed {
		t.Fatal("profile fields did not survive encrypted round trip")
	}
	// An older server reads the same bytes, so a card without an inbox must
	// not carry a trace of one.
	if bytes.Contains(raw, []byte("Inbox")) {
		t.Fatal(string(raw))
	}
	full := ExclusiveProfile{Password: password, TOTPSecret: seed, Inbox: "https://mail.example.test/x"}
	if sealed, err = v.SealExclusiveProfile(id, email, full); err != nil {
		t.Fatal(err)
	}
	if got, err := v.OpenExclusiveProfile(id, email, sealed); err != nil || got != full || strings.Contains(fmt.Sprintf("%v %#v", got, got), "mail.example") {
		t.Fatal(got, err)
	}
	if _, err := v.SealExclusiveProfile(id, email, ExclusiveProfile{Password: password}); err == nil {
		t.Fatal("sealed a card that cannot be signed in to")
	}
	if _, err := v.Decrypt(id, sealed); err == nil {
		t.Fatal("profile could be read as an OAuth credential")
	}
}

func TestVaultEncryptDecryptAndAAD(t *testing.T) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	v, err := New(key)
	if err != nil {
		t.Fatal(err)
	}

	orig := TokenBundle{
		AuthMode:         "chatgpt",
		AccessToken:      "eyJ.access.token",
		RefreshToken:     "rt_secret_12345",
		IDToken:          "eyJ.id.token",
		ChatGPTAccountID: "acct-uuid-1",
	}

	// Ensure formatting never leaks secrets.
	if s := fmt.Sprint(orig); strings.Contains(s, "rt_secret") || strings.Contains(s, "access.token") {
		t.Fatalf("String() leaked secret: %q", s)
	}

	sealed, err := v.Encrypt("acc_1", orig)
	if err != nil {
		t.Fatal(err)
	}

	got, err := v.Decrypt("acc_1", sealed)
	if err != nil {
		t.Fatal(err)
	}
	if got != orig {
		t.Fatalf("roundtrip mismatch: got %+v want %+v", got, orig)
	}

	// Cross-account ciphertext swap must fail AAD check.
	if _, err := v.Decrypt("acc_2", sealed); err == nil {
		t.Fatal("expected decryption with different accountID to fail")
	}

	// Tampered ciphertext must fail authentication tag.
	sealed[len(sealed)-1] ^= 0xff
	if _, err := v.Decrypt("acc_1", sealed); err == nil {
		t.Fatal("expected tampered ciphertext to fail")
	}
}

func TestLoadOrCreateFileAndEnv(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ACCTS_MASTER_KEY", "")

	v1, err := LoadOrCreate(dir)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("expected 0600 permissions on master.key, got %o", info.Mode().Perm())
	}

	sealed, err := v1.Encrypt("acc_x", TokenBundle{AccessToken: "at", RefreshToken: "rt"})
	if err != nil {
		t.Fatal(err)
	}

	v2, err := LoadOrCreate(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := v2.Decrypt("acc_x", sealed)
	if err != nil || got.RefreshToken != "rt" {
		t.Fatalf("reloaded vault failed: got=%+v err=%v", got, err)
	}

	// Env override test
	envKey := make([]byte, 32)
	rand.Read(envKey)
	t.Setenv("ACCTS_MASTER_KEY", hex.EncodeToString(envKey))
	v3, err := LoadOrCreate(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v3.Decrypt("acc_x", sealed); err == nil {
		t.Fatal("expected different env key to fail decrypting old ciphertext")
	}
}

func TestLoadExistingOrCreateRejectsMissingKeyWhenDBExists(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ACCTS_MASTER_KEY", "")
	if _, err := LoadExistingOrCreate(dir, true); !errors.Is(err, ErrMasterKeyMissing) {
		t.Fatalf("expected ErrMasterKeyMissing, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "master.key")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected master.key after failed load: %v", err)
	}

	t.Setenv("ACCTS_MASTER_KEY", strings.Repeat("ab", 32))
	if _, err := LoadExistingOrCreate(dir, true); err != nil {
		t.Fatalf("existing database with environment key: %v", err)
	}
	t.Setenv("ACCTS_MASTER_KEY", "")
	if _, err := LoadExistingOrCreate(dir, false); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadExistingOrCreate(dir, true); err != nil {
		t.Fatalf("existing database with key file: %v", err)
	}
}

func TestLoadRejectsBroadKeyPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permissions required")
	}
	dir := t.TempDir()
	t.Setenv("ACCTS_MASTER_KEY", "")
	if _, err := LoadOrCreate(dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "master.key")
	for _, mode := range []os.FileMode{0640, 0601, 0666} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadOrCreate(dir); err == nil || !strings.Contains(err.Error(), "permissions") {
			t.Fatalf("expected permission error for mode %04o, got %v", mode, err)
		}
	}
	if err := os.Chmod(path, 0400); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreate(dir); err != nil {
		t.Fatalf("owner-readable key rejected: %v", err)
	}
}

func TestKeyCheckTokenRoundtripAndMismatch(t *testing.T) {
	v, err := New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	check, err := v.KeyCheckToken()
	if err != nil {
		t.Fatal(err)
	}
	reloaded, err := New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	if err := reloaded.VerifyKeyCheckToken(check); err != nil {
		t.Fatal(err)
	}
	other, err := New(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if err := other.VerifyKeyCheckToken(check); !errors.Is(err, ErrMasterKeyMismatch) {
		t.Fatalf("wrong key: %v", err)
	}
	// Even authenticated data under the same AAD must match the fixed payload.
	bundle, err := v.Encrypt("key-check", TokenBundle{AccessToken: "at"})
	if err != nil {
		t.Fatal(err)
	}
	check[len(check)-1] ^= 1
	for _, invalid := range [][]byte{nil, check[:1], check, bundle} {
		if err := v.VerifyKeyCheckToken(invalid); !errors.Is(err, ErrMasterKeyMismatch) {
			t.Fatalf("invalid check token: %v", err)
		}
	}
}

func TestFingerprintDeterministicAndKeyed(t *testing.T) {
	key := make([]byte, 32)
	v, err := New(key)
	if err != nil {
		t.Fatal(err)
	}
	same, err := New(key)
	if err != nil {
		t.Fatal(err)
	}
	fp := v.Fingerprint("rt", "secret")
	if digest, err := hex.DecodeString(fp); err != nil || len(digest) != 32 {
		t.Fatal("expected a hex-encoded SHA-256 digest")
	}
	key[0]++
	other, err := New(key)
	if err != nil {
		t.Fatal(err)
	}
	if fp != same.Fingerprint("rt", "secret") || fp != v.Fingerprint("rt", "secret") {
		t.Fatal("fingerprint must be stable and independent of the caller's key buffer")
	}
	if fp == other.Fingerprint("rt", "secret") || fp == v.Fingerprint("at", "secret") || fp == v.Fingerprint("rt", "other") {
		t.Fatal("fingerprint must bind the key, purpose and secret")
	}
	if v.Fingerprint("rt", "") != "" {
		t.Fatal("empty secret must not produce a fingerprint")
	}
}

func TestTokenBundleRedactionAndKeyDecoding(t *testing.T) {
	b := TokenBundle{AccessToken: "at-secret", RefreshToken: "rt-secret", IDToken: "id-secret"}
	if got := b.LogValue().String(); strings.Contains(got, "secret") {
		t.Fatalf("LogValue leaked secret: %q", got)
	}
	if !b.HasRefreshToken() {
		t.Fatal("expected HasRefreshToken true for real RT")
	}
	for _, rt := range []string{"", "   ", PlaceholderRefreshToken} {
		if (TokenBundle{RefreshToken: rt}).HasRefreshToken() {
			t.Fatalf("expected HasRefreshToken false for %q", rt)
		}
	}

	rawKey := bytes.Repeat([]byte{0x2a}, 32)
	for _, encoded := range []string{
		hex.EncodeToString(rawKey),
		"KioqKioqKioqKioqKioqKioqKioqKioqKioqKioqKio=",
		"KioqKioqKioqKioqKioqKioqKioqKioqKioqKioqKio",
	} {
		got, err := decodeKey(encoded)
		if err != nil || !bytes.Equal(got, rawKey) {
			t.Fatalf("decodeKey failed for %q: err=%v", encoded, err)
		}
	}
	for _, bad := range []string{"", "not-a-key", hex.EncodeToString(rawKey[:16])} {
		if _, err := decodeKey(bad); err == nil {
			t.Fatalf("expected decodeKey to reject %q", bad)
		}
	}
}

func TestUsageDedupKeyDerivation(t *testing.T) {
	key := bytes.Repeat([]byte{7}, 32)
	v, err := New(key)
	if err != nil {
		t.Fatal(err)
	}
	same, err := New(key)
	if err != nil {
		t.Fatal(err)
	}
	other, err := New(bytes.Repeat([]byte{8}, 32))
	if err != nil {
		t.Fatal(err)
	}
	const inst = "0123456789abcdef0123456789abcdef"
	mustKey := func(v *Vault, inst, tenant string, ver int) []byte {
		t.Helper()
		k, err := v.DeriveUsageDedupKey(inst, tenant, ver)
		if err != nil {
			t.Fatal(err)
		}
		if len(k) != 32 {
			t.Fatalf("expected 32-byte key, got %d", len(k))
		}
		return k
	}
	mustCheck := func(v *Vault, inst string, ver int) []byte {
		t.Helper()
		c, err := v.UsageDedupKeyCheck(inst, ver)
		if err != nil {
			t.Fatal(err)
		}
		if len(c) != 32 {
			t.Fatalf("expected 32-byte check, got %d", len(c))
		}
		return c
	}

	base := mustKey(v, inst, "ten_a", 1)
	// Deterministic across calls and across Vault instances with the same key;
	// independent of later mutation of the caller's key buffer and of returned slices.
	key[0] ^= 0xff
	if again := mustKey(v, inst, "ten_a", 1); !bytes.Equal(base, again) {
		t.Fatal("derivation must be deterministic and independent of the caller's key buffer")
	}
	if !bytes.Equal(base, mustKey(same, inst, "ten_a", 1)) {
		t.Fatal("same master key must reproduce the same dedup key")
	}
	base[0] ^= 0xff
	if bytes.Equal(base, mustKey(v, inst, "ten_a", 1)) {
		t.Fatal("mutating a returned key must not affect later derivations")
	}
	base[0] ^= 0xff

	seen := map[string]string{hex.EncodeToString(base): "base"}
	distinct := func(name string, b []byte) {
		t.Helper()
		h := hex.EncodeToString(b)
		if prev, ok := seen[h]; ok {
			t.Fatalf("%s collides with %s", name, prev)
		}
		seen[h] = name
	}
	distinct("tenant", mustKey(v, inst, "ten_b", 1))
	distinct("version", mustKey(v, inst, "ten_a", 2))
	distinct("installation", mustKey(v, "fedcba9876543210fedcba9876543210", "ten_a", 1))
	distinct("master key", mustKey(other, inst, "ten_a", 1))
	// Boundary shifting between installation and tenant must not collide.
	distinct("shifted", mustKey(v, inst+"t", "en_a", 1))

	check := mustCheck(v, inst, 1)
	if !bytes.Equal(check, mustCheck(same, inst, 1)) {
		t.Fatal("key check must be deterministic")
	}
	distinct("check", check)
	distinct("check version", mustCheck(v, inst, 2))
	distinct("check installation", mustCheck(v, "fedcba9876543210fedcba9876543210", 1))
	distinct("check master key", mustCheck(other, inst, 1))

	// Domain separation from the fingerprint HMAC path.
	for _, fp := range []string{
		v.Fingerprint("rt", "secret"),
		v.Fingerprint("accts/usage-dedup/v1", inst+"|ten_a"),
		v.Fingerprint("accts/usage-dedup/check", inst+"|v1"),
	} {
		distinct("fingerprint "+fp[:8], mustHex(t, fp))
	}
}

func TestUsageDedupKeyRejectsInvalidInput(t *testing.T) {
	v, err := New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		inst, tenant string
		ver          int
	}{
		{"", "ten_a", 1},
		{"inst", "", 1},
		{"inst", "ten_a", 0},
		{"inst", "ten_a", -1},
		{"in|st", "ten_a", 1},
	} {
		if k, err := v.DeriveUsageDedupKey(tc.inst, tc.tenant, tc.ver); err == nil || k != nil {
			t.Fatalf("DeriveUsageDedupKey(%q,%q,%d) must fail", tc.inst, tc.tenant, tc.ver)
		}
	}
	for _, tc := range []struct {
		inst string
		ver  int
	}{{"", 1}, {"inst", 0}, {"inst", -3}, {"in|st", 1}} {
		if c, err := v.UsageDedupKeyCheck(tc.inst, tc.ver); err == nil || c != nil {
			t.Fatalf("UsageDedupKeyCheck(%q,%d) must fail", tc.inst, tc.ver)
		}
	}
}

func TestVaultFormattingDoesNotLeakUsageKeys(t *testing.T) {
	key := bytes.Repeat([]byte{0x5c}, 32)
	v, err := New(key)
	if err != nil {
		t.Fatal(err)
	}
	dedup, err := v.DeriveUsageDedupKey("inst", "ten_a", 1)
	if err != nil {
		t.Fatal(err)
	}
	formatted := fmt.Sprintf("%v %+v %#v", v, v, *v)
	for _, secret := range [][]byte{key, dedup} {
		for _, enc := range []string{hex.EncodeToString(secret), string(secret), fmt.Sprint(secret)} {
			if strings.Contains(formatted, enc) {
				t.Fatal("vault formatting leaked key material")
			}
		}
	}
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
