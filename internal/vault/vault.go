package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

var (
	ErrMasterKeyMissing  = errors.New("master key missing for existing database")
	ErrMasterKeyMismatch = errors.New("vault master key mismatch")
)

const (
	keyCheckAAD     = "oliver-accts:vault:v1:key-check"
	keyCheckPayload = "oliver-accts:vault:v1:ok"

	// usageDedupRootInfo separates the usage dedup key tree from every other
	// use of the master key (AES-GCM sealing and the fingerprint HMAC).
	usageDedupRootInfo = "oliver-accts:vault:v1:usage-dedup-root"
	usageDedupKeyLen   = 32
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
	aead              cipher.AEAD
	newFingerprintMAC func() hash.Hash
	// usageKey derives a usage dedup subkey for an HKDF info string. The root
	// it closes over never appears in struct formatting.
	usageKey func(info string) ([]byte, error)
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
	// Keep the derived key out of struct formatting and give each call its own MAC.
	derive := hmac.New(sha256.New, key)
	derive.Write([]byte("oliver-accts:vault:v1:fingerprint"))
	subkey := derive.Sum(nil)
	usageRoot, err := hkdf.Key(sha256.New, key, nil, usageDedupRootInfo, usageDedupKeyLen)
	if err != nil {
		return nil, err
	}
	return &Vault{
		aead:              aead,
		newFingerprintMAC: func() hash.Hash { return hmac.New(sha256.New, subkey) },
		usageKey: func(info string) ([]byte, error) {
			return hkdf.Key(sha256.New, usageRoot, nil, info, usageDedupKeyLen)
		},
	}, nil
}

// LoadOrCreate loads the 32-byte master key from ACCTS_MASTER_KEY (hex or base64)
// or from <dir>/master.key (generating one with 0600 permissions if absent).
func LoadOrCreate(dir string) (*Vault, error) {
	return LoadExistingOrCreate(dir, false)
}

// LoadExistingOrCreate refuses to generate a replacement key for an existing database.
func LoadExistingOrCreate(dir string, dbExists bool) (*Vault, error) {
	if raw := strings.TrimSpace(os.Getenv("ACCTS_MASTER_KEY")); raw != "" {
		key, err := decodeKey(raw)
		if err != nil {
			return nil, fmt.Errorf("invalid ACCTS_MASTER_KEY: %w", err)
		}
		return New(key)
	}
	path := filepath.Join(dir, "master.key")
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		if dbExists {
			return nil, ErrMasterKeyMissing
		}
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
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return nil, fmt.Errorf("insecure permissions %04o on %s: restrict access to the owner (chmod 600)", info.Mode().Perm(), path)
	}
	raw, err := io.ReadAll(f)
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

// KeyCheckToken seals a fixed, non-JSON payload for checking the database key at startup.
func (v *Vault) KeyCheckToken() ([]byte, error) {
	return v.seal([]byte(keyCheckPayload), []byte(keyCheckAAD))
}

// VerifyKeyCheckToken reports ErrMasterKeyMismatch for any invalid check token.
func (v *Vault) VerifyKeyCheckToken(sealed []byte) error {
	plain, err := v.open(sealed, []byte(keyCheckAAD))
	if err != nil || !hmac.Equal(plain, []byte(keyCheckPayload)) {
		return ErrMasterKeyMismatch
	}
	return nil
}

// Fingerprint returns a stable, purpose-specific credential digest under this vault's key.
func (v *Vault) Fingerprint(purpose, secret string) string {
	if secret == "" {
		return ""
	}
	mac := v.newFingerprintMAC()
	mac.Write([]byte(purpose + ":" + secret))
	return hex.EncodeToString(mac.Sum(nil))
}

// DeriveUsageDedupKey returns the tenant-scoped 32-byte HMAC key that agents
// use to compute usage event IDs. It is derived on demand (never stored) from
// the master key, so a rebuilt agent database or a new device of the same
// tenant reproduces identical event IDs, while different tenants, server
// installations and key versions never share a key.
func (v *Vault) DeriveUsageDedupKey(installationID, tenantID string, keyVersion int) ([]byte, error) {
	// A '|' inside the installation ID would make the info string ambiguous.
	if !validInstallationID(installationID) || tenantID == "" || keyVersion < 1 {
		return nil, errors.New("usage dedup key requires installation, tenant and a positive key version")
	}
	return v.usageKey(fmt.Sprintf("accts/usage-dedup/v%d|%s|%s", keyVersion, installationID, tenantID))
}

// UsageDedupKeyCheck returns a 32-byte value that changes whenever the master
// key, installation or key version changes, so usage.db can detect a restored
// or re-keyed server without storing any dedup key.
func (v *Vault) UsageDedupKeyCheck(installationID string, keyVersion int) ([]byte, error) {
	if !validInstallationID(installationID) || keyVersion < 1 {
		return nil, errors.New("usage dedup key check requires installation and a positive key version")
	}
	subkey, err := v.usageKey(fmt.Sprintf("accts/usage-dedup/check|%s|v%d", installationID, keyVersion))
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, subkey)
	mac.Write([]byte("ok"))
	return mac.Sum(nil), nil
}

func validInstallationID(id string) bool {
	return id != "" && !strings.Contains(id, "|")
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
	return v.seal(plain, aad(accountID))
}

func exclusiveProfileAAD(id, email string) []byte {
	return []byte("oliver-accts:exclusive:profile:v1:" + id + "\x00" + email)
}

// ExclusiveProfile is what an administrator enters to sign in to a card. The
// inbox link is optional and shows the latest mail of the account's address.
// Other ways to its mail are in Source and SourceURL, which older servers ignore.
type ExclusiveProfile struct {
	Password, TOTPSecret string
	Inbox                string `json:",omitempty"`
	Source, SourceURL    string `json:",omitempty"`
}

func (ExclusiveProfile) String() string   { return "[REDACTED ExclusiveProfile]" }
func (ExclusiveProfile) GoString() string { return "[REDACTED ExclusiveProfile]" }

// SealExclusiveProfile keeps the administrator's private fields out of token
// bundles. Bind the ciphertext to the immutable record and login identity.
func (v *Vault) SealExclusiveProfile(id, email string, p ExclusiveProfile) ([]byte, error) {
	if id == "" || email == "" || p.Password == "" || p.TOTPSecret == "" {
		return nil, errors.New("incomplete exclusive profile")
	}
	plain, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	defer clear(plain)
	return v.seal(plain, exclusiveProfileAAD(id, email))
}

// VerifyExclusiveProfile checks the key when recovering a database without a
// vault check token. Do not expose either profile field to the caller.
func (v *Vault) VerifyExclusiveProfile(id, email string, sealed []byte) error {
	plain, err := v.open(sealed, exclusiveProfileAAD(id, email))
	clear(plain)
	if err != nil {
		return ErrMasterKeyMismatch
	}
	return nil
}

// OpenExclusiveProfile returns the private fields for the card's own user.
func (v *Vault) OpenExclusiveProfile(id, email string, sealed []byte) (ExclusiveProfile, error) {
	var p ExclusiveProfile
	plain, err := v.open(sealed, exclusiveProfileAAD(id, email))
	if err != nil {
		return p, err
	}
	defer clear(plain)
	if json.Unmarshal(plain, &p) != nil || p.Password == "" || p.TOTPSecret == "" {
		return ExclusiveProfile{}, errors.New("incomplete exclusive profile")
	}
	return p, nil
}

func (v *Vault) seal(plain, additionalData []byte) ([]byte, error) {
	nonce := make([]byte, v.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	return v.aead.Seal(nonce, nonce, plain, additionalData), nil
}

// Decrypt unseals a TokenBundle and verifies it belongs to accountID.
func (v *Vault) Decrypt(accountID string, sealed []byte) (TokenBundle, error) {
	var out TokenBundle
	if accountID == "" {
		return out, errors.New("accountID required for vault decryption")
	}
	plain, err := v.open(sealed, aad(accountID))
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(plain, &out); err != nil {
		return out, err
	}
	return out, nil
}

func (v *Vault) open(sealed, additionalData []byte) ([]byte, error) {
	ns := v.aead.NonceSize()
	if len(sealed) < ns+v.aead.Overhead() {
		return nil, errors.New("ciphertext truncated")
	}
	plain, err := v.aead.Open(nil, sealed[:ns], sealed[ns:], additionalData)
	if err != nil {
		return nil, errors.New("vault decryption failed")
	}
	return plain, nil
}

// SealSecret encrypts a short text for one purpose and one owner.
func (v *Vault) SealSecret(purpose, id, secret string) ([]byte, error) {
	return v.seal([]byte(secret), []byte("oliver-accts:"+purpose+":v1:"+id))
}

// OpenSecret reverses SealSecret for the same purpose and owner.
func (v *Vault) OpenSecret(purpose, id string, sealed []byte) (string, error) {
	plain, err := v.open(sealed, []byte("oliver-accts:"+purpose+":v1:"+id))
	return string(plain), err
}
