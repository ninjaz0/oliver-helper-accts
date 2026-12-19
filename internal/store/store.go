package store

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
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
	db    *sql.DB
	vault *vault.Vault
	now   func() time.Time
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
	if _, err := db.Exec("PRAGMA journal_mode=WAL;\n" + schemaSQL); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db, vault: v, now: time.Now}, nil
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
		err = s.db.QueryRow(`SELECT name, status FROM tenants WHERE id = ?`, tenantID).Scan(&tenantName, &status)
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", "", ErrNotFound
		}
		if err != nil {
			return "", "", "", err
		}
	}
	return role, tenantID, tenantName, nil
}

func (s *Store) DeleteSession(sessionSecretHash string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE token_hash = ?`, sessionSecretHash)
	return err
}

func (s *Store) LookupTenantByKeyHash(keyHash string) (id, name, status string, err error) {
	err = s.db.QueryRow(`SELECT id, name, status FROM tenants WHERE key_hash = ?`, keyHash).Scan(&id, &name, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", "", ErrNotFound
	}
	return id, name, status, err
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
				return err
			}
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

	res, err := tx.Exec(`UPDATE tenants SET key_hash = ? WHERE id = ?`, HashSHA256(rawKey), id)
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
