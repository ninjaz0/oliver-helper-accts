package vault

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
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
	if info.Mode().Perm() != 0600 {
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
