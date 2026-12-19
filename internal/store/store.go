package store

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schemaSQL string

// Account modes matching the state machine in docs/design.md.
const (
	ModeIdle         = "idle"
	ModeShared       = "shared"
	ModeLeased       = "leased"
	ModeNeedsRelogin = "needs_relogin"
	ModeLeaseLost    = "lease_lost"

	GrantShare = "share"
	GrantLease = "lease"

	GrantStatusActive    = "active"
	GrantStatusReturning = "returning"
	GrantStatusRevoked   = "revoked"
	GrantStatusExpired   = "expired"

	RefreshOwnerServer = "server"
	RefreshOwnerNone   = "none"
)

var (
	ErrNotFound           = errors.New("not found")
	ErrConflict           = errors.New("conflict")
	ErrForbidden          = errors.New("forbidden")
	ErrInvalid            = errors.New("invalid input")
	ErrGenerationConflict = errors.New("generation conflict")
)

// QuotaSnapshot stores parsed /backend-api/wham/usage fields.
type QuotaSnapshot struct {
	Allowed                bool    `json:"allowed"`
	LimitReached           bool    `json:"limitReached"`
	PrimaryUsedPercent     float64 `json:"primaryUsedPercent"`
	PrimaryWindowSeconds   int64   `json:"primaryWindowSeconds"`
	PrimaryResetAt         string  `json:"primaryResetAt"`
	SecondaryUsedPercent   float64 `json:"secondaryUsedPercent"`
	SecondaryWindowSeconds int64   `json:"secondaryWindowSeconds"`
	SecondaryResetAt       string  `json:"secondaryResetAt"`
	HasCredits             bool    `json:"hasCredits"`
	Unlimited              bool    `json:"unlimited"`
	Balance                string  `json:"balance"`
}

// AppInfo records detected client Codex CLI and Desktop App metadata.
type AppInfo struct {
	CodexCLIVersion   string   `json:"codexCliVersion"`
	DesktopAppName    string   `json:"desktopAppName"`
	DesktopAppVersion string   `json:"desktopAppVersion"`
	DesktopBundleID   string   `json:"desktopBundleId"`
	CodexHomes        []string `json:"codexHomes"`
}

// Account is the server-side representation of a managed account.
type Account struct {
	ID               string
	Label            string
	Email            string
	ChatGPTAccountID string
	ChatGPTUserID    string
	OrgID            string
	PlanType         string
	Mode             string
	RefreshOwner     string
	Generation       int64
	ProxyURL         string
	HasRefreshToken  bool
	MaxShared        int
	ATExpiresAt      int64
	LastRefreshAt    int64
	LastError        string
	QuotaJSON        string
	QuotaUpdatedAt   int64
	EncTokens        []byte
	CreatedAt        int64
	UpdatedAt        int64
}

// Grant represents an active or historical Mode A share or Mode B lease.
type Grant struct {
	ID                string
	TenantID          string
	AccountID         string
	DeviceID          string
	Kind              string
	Status            string
	StartsAt          int64
	EndsAt            int64
	LastAckGeneration int64
	LastPushAt        int64
	CreatedAt         int64
}

// Device represents an enrolled Agent machine.
type Device struct {
	ID              string
	TenantID        string
	Name            string
	OS              string
	Arch            string
	Hostname        string
	AppInfoJSON     string
	CertFingerprint string
	Status          string
	LastSeenAt      int64
	CreatedAt       int64
}

// Tenant represents a customer organization.
type Tenant struct {
	ID              string
	Name            string
	Status          string
	PlanName        string
	MaxDevices      int
	MaxSharedGrants int
	MaxLeases       int
	ExpiresAt       int64
	CreatedAt       int64
}

// Store encapsulates SQLite persistence and vault crypto.
type Store struct {
	db                        *sql.DB
	vault                     *vault.Vault
	now                       func() time.Time
	sanitizeText, redactProxy func(string) string
}

// Open initializes SQLite with WAL, foreign keys, and busy_timeout.
func Open(path string, v *vault.Vault) (*Store, error) {
	if v == nil {
		return nil, errors.New("vault is required")
	}
	db, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		db.Close()
		return nil, err
	}
	s := &Store{db: db, vault: v, now: time.Now, sanitizeText: safeDiagnostic, redactProxy: proxyOrigin}
	if err := s.initialize(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// SetOAuthRedactors wires the OAuth package's redactors during initialization.
// oauth depends on store for QuotaSnapshot, so standalone stores use conservative defaults.
func (s *Store) SetOAuthRedactors(sanitizeText, redactProxy func(string) string) {
	s.sanitizeText, s.redactProxy = sanitizeText, redactProxy
}

func safeDiagnostic(text string) string {
	lower := strings.ToLower(text)
	for _, marker := range []string{"token", "bearer", "://", "eyj"} {
		if strings.Contains(lower, marker) {
			return "[REDACTED]"
		}
	}
	return truncateErr(text)
}

func proxyOrigin(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.Scheme == "" {
		return "[invalid-proxy]"
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host}).String()
}

func (s *Store) initialize() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Existing tables need their columns before schema.sql installs indexes.
	// Keep DDL, the vault check and backfill atomic even on a wrong key.
	for _, column := range []struct{ table, name, ddl string }{
		{"tenants", "key_version", `ALTER TABLE tenants ADD COLUMN key_version INTEGER NOT NULL DEFAULT 1`},
		{"accounts", "rt_fingerprint", `ALTER TABLE accounts ADD COLUMN rt_fingerprint TEXT NOT NULL DEFAULT ''`},
		{"grants", "return_uploaded_gen", `ALTER TABLE grants ADD COLUMN return_uploaded_gen INTEGER NOT NULL DEFAULT 0`},
	} {
		var missing bool
		if err := tx.QueryRow(`SELECT count(*)>0 AND count(*) FILTER (WHERE name=?)=0
			FROM pragma_table_info(?)`, column.name, column.table).Scan(&missing); err != nil {
			return err
		}
		if missing {
			if _, err := tx.Exec(column.ddl); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec(schemaSQL); err != nil {
		return accountWriteError(err)
	}
	var check []byte
	err = tx.QueryRow(`SELECT value FROM meta WHERE key='vault_key_check'`).Scan(&check)
	switch {
	case err == nil:
		if s.vault.VerifyKeyCheckToken(check) != nil {
			return vault.ErrMasterKeyMismatch
		}
	case errors.Is(err, sql.ErrNoRows):
		var id string
		var sealed []byte
		err := tx.QueryRow(`SELECT id, enc_tokens FROM accounts ORDER BY rowid LIMIT 1`).Scan(&id, &sealed)
		if err == nil {
			if _, err := s.vault.Decrypt(id, sealed); err != nil {
				return vault.ErrMasterKeyMismatch
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		check, err := s.vault.KeyCheckToken()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO meta(key,value) VALUES('vault_key_check',?)`, check); err != nil {
			return err
		}
	default:
		return err
	}

	// Also backfill databases that already had the column but never wrote it.
	rows, err := tx.Query(`SELECT id, enc_tokens FROM accounts WHERE rt_fingerprint='' AND has_refresh_token=1`)
	if err != nil {
		return err
	}
	fingerprints := make(map[string]string)
	for rows.Next() {
		var id string
		var sealed []byte
		if err := rows.Scan(&id, &sealed); err != nil {
			rows.Close()
			return err
		}
		bundle, err := s.vault.Decrypt(id, sealed)
		if err != nil {
			log.Printf("account %s: unable to backfill token fingerprint, re-login required", id)
			continue
		}
		fingerprints[id] = s.rtFingerprint(bundle)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for id, fp := range fingerprints {
		if _, err := tx.Exec(`UPDATE accounts SET rt_fingerprint=? WHERE id=?`, fp, id); err != nil {
			return accountWriteError(err)
		}
	}
	return tx.Commit()
}

func isForeignKeyErr(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "foreign key constraint failed")
}

// SetClock allows deterministic time in tests.
func (s *Store) SetClock(fn func() time.Time) {
	if fn != nil {
		s.now = fn
	}
}

// Now returns the current clock time.
func (s *Store) Now() time.Time { return s.now() }

// Close closes the underlying SQLite connection.
func (s *Store) Close() error { return s.db.Close() }

// Ping verifies database availability.
func (s *Store) Ping() error { return s.db.Ping() }

// DeviceOwner returns the canonical refresh_owner string for a device.
func DeviceOwner(deviceID string) string { return "device:" + deviceID }

// NewID generates a random prefixed hex identifier.
func NewID(prefix string) string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return prefix + "_" + hex.EncodeToString(b)
}

// NewSecret generates a 48-char random hex secret.
func NewSecret() string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// HashSHA256 hashes a secret or fingerprint deterministically.
func HashSHA256(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// FormatTime formats a unix timestamp as RFC3339 UTC, or empty string if <= 0.
func FormatTime(ts int64) string {
	if ts <= 0 {
		return ""
	}
	return time.Unix(ts, 0).UTC().Format(time.RFC3339)
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *Store) recordAuditTx(tx *sql.Tx, tenantID, actor, action, targetType, targetID, detail string, at int64) error {
	_, err := tx.Exec(
		`INSERT INTO audit_logs(id, tenant_id, actor, action, target_type, target_id, detail, at) VALUES(?,?,?,?,?,?,?,?)`,
		NewID("aud"), tenantID, actor, action, targetType, targetID, detail, at,
	)
	return err
}

func (s *Store) recordTokenEventTx(tx *sql.Tx, accountID string, gen int64, source, kind, detail string, at int64) error {
	_, err := tx.Exec(
		`INSERT INTO token_events(id, account_id, generation, source, kind, detail, at) VALUES(?,?,?,?,?,?,?)`,
		NewID("tev"), accountID, gen, source, kind, detail, at,
	)
	return err
}

// --- Sessions & Auth ---

func (s *Store) CreateSession(sessionSecretHash, role, tenantID string, ttl time.Duration) error {
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM sessions WHERE expires_at <= ?`, now); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO sessions(token_hash, role, tenant_id, expires_at) VALUES(?,?,?,?)`,
		sessionSecretHash, role, tenantID, now+int64(ttl.Seconds())); err != nil {
		return err
	}
	return tx.Commit()
}

// CreateTenantSession atomically verifies tenant status, expiry, and key_version before
// issuing a browser session, closing the login vs RotateTenantKey concurrency window.
func (s *Store) CreateTenantSession(sessionSecretHash, tenantID string, expectedKeyVersion int64, ttl time.Duration) error {
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var status string
	var exp, kv int64
	err = tx.QueryRow(`SELECT status, expires_at, key_version FROM tenants WHERE id = ?`, tenantID).Scan(&status, &exp, &kv)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if status != "active" || (exp > 0 && exp <= now) {
		return fmt.Errorf("%w: 租户已暂停或套餐已过期", ErrForbidden)
	}
	if kv != expectedKeyVersion {
		return fmt.Errorf("%w: 租户密钥已轮换，请使用新密钥登录", ErrForbidden)
	}
	if _, err := tx.Exec(`DELETE FROM sessions WHERE expires_at <= ?`, now); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO sessions(token_hash, role, tenant_id, expires_at) VALUES(?,?,?,?)`,
		sessionSecretHash, "tenant", tenantID, now+int64(ttl.Seconds())); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) LookupSession(sessionSecretHash string) (role, tenantID, tenantName string, err error) {
	now := s.now().Unix()
	err = s.db.QueryRow(`SELECT role, tenant_id FROM sessions WHERE token_hash = ? AND expires_at > ?`,
		sessionSecretHash, now).Scan(&role, &tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", "", ErrNotFound
	}
	if err != nil {
		return "", "", "", err
	}
	if role == "tenant" && tenantID != "" {
		var status string
		var exp int64
		err = s.db.QueryRow(`SELECT name, status, expires_at FROM tenants WHERE id = ?`, tenantID).Scan(&tenantName, &status, &exp)
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", "", ErrNotFound
		}
		if err != nil {
			return "", "", "", err
		}
		if status != "active" || (exp > 0 && exp <= now) {
			return "", "", "", fmt.Errorf("%w: 租户已暂停或套餐已到期", ErrForbidden)
		}
	}
	return role, tenantID, tenantName, nil
}

func (s *Store) DeleteSession(sessionSecretHash string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE token_hash = ?`, sessionSecretHash)
	return err
}

func (s *Store) LookupTenantByKeyHash(keyHash string) (id, name, status string, expiresAt, keyVersion int64, err error) {
	err = s.db.QueryRow(`SELECT id, name, status, expires_at, key_version FROM tenants WHERE key_hash = ?`, keyHash).
		Scan(&id, &name, &status, &expiresAt, &keyVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", "", 0, 0, ErrNotFound
	}
	return id, name, status, expiresAt, keyVersion, err
}

// --- Tenants & Pools ---

type TenantInput struct {
	Name            string
	Status          string
	PlanName        string
	MaxDevices      int
	MaxSharedGrants int
	MaxLeases       int
	ExpiresAt       int64
	PoolIDs         []string
}

func (s *Store) CreateTenant(in TenantInput, actor string) (id, rawKey string, err error) {
	name := strings.TrimSpace(in.Name)
	if name == "" || len([]rune(name)) > 64 {
		return "", "", fmt.Errorf("%w: 租户名称需为 1-64 个字符", ErrInvalid)
	}
	if in.MaxDevices < 1 {
		in.MaxDevices = 10
	}
	if in.MaxSharedGrants < 0 {
		in.MaxSharedGrants = 0
	}
	if in.MaxLeases < 0 {
		in.MaxLeases = 0
	}
	if strings.TrimSpace(in.PlanName) == "" {
		in.PlanName = "Standard"
	}
	id = NewID("ten")
	rawKey = "accts_t_" + NewSecret()
	now := s.now().Unix()

	tx, err := s.db.Begin()
	if err != nil {
		return "", "", err
	}
	defer tx.Rollback()

	res, err := tx.Exec(
		`INSERT INTO tenants(id, name, key_hash, status, plan_name, max_devices, max_shared_grants, max_leases, expires_at, created_at)
		 VALUES(?,?,?,'active',?,?,?,?,?,?) ON CONFLICT(name) DO NOTHING`,
		id, name, HashSHA256(rawKey), strings.TrimSpace(in.PlanName), in.MaxDevices, in.MaxSharedGrants, in.MaxLeases, in.ExpiresAt, now,
	)
	if err != nil {
		return "", "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", "", fmt.Errorf("%w: 租户名称已存在", ErrConflict)
	}
	for _, pid := range in.PoolIDs {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO tenant_pools(tenant_id, pool_id) VALUES(?,?)`, id, pid); err != nil {
			if isForeignKeyErr(err) {
				return "", "", fmt.Errorf("%w: 指定的账号池不存在", ErrInvalid)
			}
			return "", "", err
		}
	}
	if err := s.recordAuditTx(tx, id, actor, "创建租户", "tenant", id, fmt.Sprintf("%s (%s)", name, in.PlanName), now); err != nil {
		return "", "", err
	}
	if err := tx.Commit(); err != nil {
		return "", "", err
	}
	return id, rawKey, nil
}

func (s *Store) UpdateTenant(id string, in TenantInput, actor string) error {
	name := strings.TrimSpace(in.Name)
	if name == "" || len([]rune(name)) > 64 {
		return fmt.Errorf("%w: 租户名称需为 1-64 个字符", ErrInvalid)
	}
	if in.Status != "active" && in.Status != "suspended" {
		in.Status = "active"
	}
	if in.MaxDevices < 1 {
		return fmt.Errorf("%w: 设备上限至少为 1", ErrInvalid)
	}
	if in.MaxSharedGrants < 0 || in.MaxLeases < 0 {
		return fmt.Errorf("%w: 配额上限不能为负", ErrInvalid)
	}
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	res, err := tx.Exec(
		`UPDATE tenants SET name=?, status=?, plan_name=?, max_devices=?, max_shared_grants=?, max_leases=?, expires_at=? WHERE id=?`,
		name, in.Status, strings.TrimSpace(in.PlanName), in.MaxDevices, in.MaxSharedGrants, in.MaxLeases, in.ExpiresAt, id,
	)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return fmt.Errorf("%w: 租户名称已被占用", ErrConflict)
		}
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if in.PoolIDs != nil {
		if _, err := tx.Exec(`DELETE FROM tenant_pools WHERE tenant_id = ?`, id); err != nil {
			return err
		}
		for _, pid := range in.PoolIDs {
			if _, err := tx.Exec(`INSERT OR IGNORE INTO tenant_pools(tenant_id, pool_id) VALUES(?,?)`, id, pid); err != nil {
				if isForeignKeyErr(err) {
					return fmt.Errorf("%w: 指定的账号池不存在", ErrInvalid)
				}
				return err
			}
		}
	}
	if in.Status == "suspended" {
		if _, err := tx.Exec(`DELETE FROM sessions WHERE tenant_id = ?`, id); err != nil {
			return err
		}
	}
	if err := s.recordAuditTx(tx, id, actor, "更新租户", "tenant", id, fmt.Sprintf("%s [%s]", name, in.Status), now); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) RotateTenantKey(id, actor string) (string, error) {
	rawKey := "accts_t_" + NewSecret()
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	res, err := tx.Exec(`UPDATE tenants SET key_hash = ?, key_version = key_version + 1 WHERE id = ?`, HashSHA256(rawKey), id)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", ErrNotFound
	}
	if _, err := tx.Exec(`DELETE FROM sessions WHERE tenant_id = ?`, id); err != nil {
		return "", err
	}
	if err := s.recordAuditTx(tx, id, actor, "重置租户密钥", "tenant", id, "已吊销旧会话", now); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return rawKey, nil
}

func (s *Store) CreatePool(name, desc string, accountIDs []string, actor string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len([]rune(name)) > 64 {
		return "", fmt.Errorf("%w: 账号池名称需为 1-64 个字符", ErrInvalid)
	}
	id := NewID("pool")
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	res, err := tx.Exec(`INSERT INTO pools(id, name, description, created_at) VALUES(?,?,?,?) ON CONFLICT(name) DO NOTHING`,
		id, name, strings.TrimSpace(desc), now)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", fmt.Errorf("%w: 账号池名称已存在", ErrConflict)
	}
	for _, aid := range accountIDs {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO pool_accounts(pool_id, account_id) VALUES(?,?)`, id, aid); err != nil {
			if isForeignKeyErr(err) {
				return "", fmt.Errorf("%w: 指定的账号不存在", ErrInvalid)
			}
			return "", err
		}
	}
	if err := s.recordAuditTx(tx, "", actor, "创建账号池", "pool", id, name, now); err != nil {
		return "", err
	}
	return id, tx.Commit()
}

func (s *Store) UpdatePool(id, name, desc string, accountIDs []string, actor string) error {
	name = strings.TrimSpace(name)
	if name == "" || len([]rune(name)) > 64 {
		return fmt.Errorf("%w: 账号池名称需为 1-64 个字符", ErrInvalid)
	}
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE pools SET name=?, description=? WHERE id=?`, name, strings.TrimSpace(desc), id)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return fmt.Errorf("%w: 账号池名称已存在", ErrConflict)
		}
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if accountIDs != nil {
		if _, err := tx.Exec(`DELETE FROM pool_accounts WHERE pool_id = ?`, id); err != nil {
			return err
		}
		for _, aid := range accountIDs {
			if _, err := tx.Exec(`INSERT OR IGNORE INTO pool_accounts(pool_id, account_id) VALUES(?,?)`, id, aid); err != nil {
				if isForeignKeyErr(err) {
					return fmt.Errorf("%w: 指定的账号不存在", ErrInvalid)
				}
				return err
			}
		}
	}
	if err := s.recordAuditTx(tx, "", actor, "更新账号池", "pool", id, name, now); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) DeletePool(id, actor string) error {
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var name string
	if err := tx.QueryRow(`SELECT name FROM pools WHERE id=?`, id).Scan(&name); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM pools WHERE id=?`, id); err != nil {
		return err
	}
	if err := s.recordAuditTx(tx, "", actor, "删除账号池", "pool", id, name, now); err != nil {
		return err
	}
	return tx.Commit()
}
