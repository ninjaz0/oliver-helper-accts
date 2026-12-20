package vault

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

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
