package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

// PlaceholderRefreshToken is written to Mode A (share) devices so Codex never
// holds or consumes the server's real refresh_token.
const PlaceholderRefreshToken = "accts_managed_at_only_do_not_refresh"

// TokenBundle holds the sensitive OAuth credential set for one managed account.
type TokenBundle struct {
	AuthMode         string `json:"auth_mode"`
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	IDToken          string `json:"id_token"`
	ChatGPTAccountID string `json:"account_id"`
}

// String redacts token values so fmt/log calls cannot leak credentials.
func (TokenBundle) String() string { return "[REDACTED TokenBundle]" }

// LogValue redacts token values for structured slog logging.
func (TokenBundle) LogValue() slog.Value { return slog.StringValue("[REDACTED TokenBundle]") }

// HasRefreshToken reports whether the bundle contains a usable real refresh token.
func (b TokenBundle) HasRefreshToken() bool {
	rt := strings.TrimSpace(b.RefreshToken)
	return rt != "" && rt != PlaceholderRefreshToken
}

// Vault encrypts and decrypts account TokenBundles using AES-256-GCM with AAD.
type Vault struct {
	aead cipher.AEAD
}

// New constructs a Vault from a 32-byte AES-256 key.
func New(key []byte) (*Vault, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("vault master key must be 32 bytes, got %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Vault{aead: aead}, nil
}

// LoadOrCreate loads the 32-byte master key from ACCTS_MASTER_KEY (hex or base64)
// or from <dir>/master.key (generating one with 0600 permissions if absent).
func LoadOrCreate(dir string) (*Vault, error) {
	if raw := strings.TrimSpace(os.Getenv("ACCTS_MASTER_KEY")); raw != "" {
		key, err := decodeKey(raw)
		if err != nil {
			return nil, fmt.Errorf("invalid ACCTS_MASTER_KEY: %w", err)
		}
		return New(key)
	}
	path := filepath.Join(dir, "master.key")
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		key := make([]byte, 32)
		if _, err = io.ReadFull(rand.Reader, key); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return nil, err
		}
		_, writeErr := fmt.Fprintln(f, hex.EncodeToString(key))
		closeErr := f.Close()
		if writeErr != nil {
			return nil, writeErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
		return New(key)
	}
	if err != nil {
		return nil, err
	}
	key, err := decodeKey(strings.TrimSpace(string(raw)))
	if err != nil {
		return nil, fmt.Errorf("invalid %s: %w", path, err)
	}
	return New(key)
}

func decodeKey(s string) ([]byte, error) {
	if b, err := hex.DecodeString(s); err == nil && len(b) == 32 {
		return b, nil
	}
	if b, err := base64.StdEncoding.DecodeString(s); err == nil && len(b) == 32 {
		return b, nil
	}
	if b, err := base64.RawURLEncoding.DecodeString(s); err == nil && len(b) == 32 {
		return b, nil
	}
	return nil, errors.New("expected 32-byte hex or base64 key")
}

func aad(accountID string) []byte {
	return []byte("oliver-accts:vault:v1:" + accountID)
}

// Encrypt seals a TokenBundle bound to accountID via GCM AAD.
func (v *Vault) Encrypt(accountID string, bundle TokenBundle) ([]byte, error) {
	if accountID == "" {
		return nil, errors.New("accountID required for vault encryption")
	}
	if bundle.AuthMode == "" {
		bundle.AuthMode = "chatgpt"
	}
	plain, err := json.Marshal(bundle)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, v.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	return v.aead.Seal(nonce, nonce, plain, aad(accountID)), nil
}

// Decrypt unseals a TokenBundle and verifies it belongs to accountID.
func (v *Vault) Decrypt(accountID string, sealed []byte) (TokenBundle, error) {
	var out TokenBundle
	if accountID == "" {
		return out, errors.New("accountID required for vault decryption")
	}
	ns := v.aead.NonceSize()
	if len(sealed) < ns+v.aead.Overhead() {
		return out, errors.New("ciphertext truncated")
	}
	plain, err := v.aead.Open(nil, sealed[:ns], sealed[ns:], aad(accountID))
	if err != nil {
		return out, errors.New("vault decryption failed")
	}
	if err := json.Unmarshal(plain, &out); err != nil {
		return out, err
	}
	return out, nil
}
