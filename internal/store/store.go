package store

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schemaSQL string

//go:embed auth.sql
var authSchema string

//go:embed shop.sql
var shopSchema string

//go:embed account_deletion.sql
var accountDeletionSchema string

//go:embed exclusive_login.sql
var exclusiveLoginSchema string

//go:embed client_update.sql
var clientUpdateSchema string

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
	GrantStatusStandby   = "standby"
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
	SamplePlanType         string  `json:"-"` // only on a fresh successful probe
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
	// HasPrimaryWindow / HasSecondaryWindow distinguish a missing window
	// from an explicit 0% reading.
	HasPrimaryWindow   bool `json:"hasPrimaryWindow,omitempty"`
	HasSecondaryWindow bool `json:"hasSecondaryWindow,omitempty"`
	// ReadAt is when the question was sent, in milliseconds. 0 for now.
	ReadAt int64 `json:"-"`
}

// AppInfo records detected client Codex CLI and Desktop App metadata.
type AppInfo struct {
	CodexCLIVersion           string   `json:"codexCliVersion"`
	DesktopAppName            string   `json:"desktopAppName"`
	DesktopAppVersion         string   `json:"desktopAppVersion"`
	DesktopBundleID           string   `json:"desktopBundleId"`
	DesktopEmbeddedCLIVersion string   `json:"desktopEmbeddedCliVersion,omitempty"`
	DesktopAppRunning         bool     `json:"desktopAppRunning,omitempty"`
	CodexHomes                []string `json:"codexHomes"`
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
	DispatchMode     string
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
	// OwnLogin marks an exclusive card that the computer signed in to itself.
	// It keeps the tokens, and Generation counts its renewals.
	OwnLogin bool
}

// Grant represents an active, standby, or historical Mode A share or Mode B lease.
type Grant struct {
	ID                string
	TenantID          string
	AccountID         string
	DeviceID          string
	Kind              string
	Status            string
	PreviousStatus    string
	DemotedGrantID    string
	DeviceSeq         int64
	StartsAt          int64
	EndsAt            int64
	LastAckGeneration int64
	LastPushAt        int64
	CreatedAt         int64
	// ViaPool marks grants bound by the tenant's pool entitlement.
	ViaPool bool
	// FollowPoolExpiry makes EndsAt track the covering pools' expiry (0 = permanent).
	FollowPoolExpiry bool
	// Rental marks a share that has its account to itself, see rental.go.
	Rental bool
	// LoginID names the computer's own sign-in that a share of an exclusive
	// card delivers. Without it the server's login is delivered.
	LoginID string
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
	CertIssuedAt    int64
	CertExpiresAt   int64
	TokenHash       string
	GrantSeq        int64
	ProtocolVersion int
	DeviceSeq       int64
	DispatchEnabled bool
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
	CreatedAt       int64
}

// Store encapsulates SQLite persistence and vault crypto.
type Store struct {
	db                        *sql.DB
	offlineSeconds            int64
	vault                     *vault.Vault
	now                       func() time.Time
	sanitizeText, redactProxy func(string) string
	installationID            string
	activity                  grantActivity
	// Installed at coordinator startup. Serialize mutations through delivery
	// so concurrent switches cannot publish their replacements out of order.
	OnExclusiveDelivery func(ExclusiveDelivery)
	// OnExclusiveWanted names a card that has to be read now, so that a computer
	// can go on when its own one runs out. The computer does it if it has its
	// own login.
	OnExclusiveWanted func(device, card string, itself bool)
	exclusiveMu       sync.Mutex
}

// Open initializes SQLite with WAL, foreign keys, and busy_timeout.
func Open(path string, v *vault.Vault) (*Store, error) {
	if v == nil {
		return nil, errors.New("vault is required")
	}
	db, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(1)&_pragma=secure_delete(1)&_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		db.Close()
		return nil, err
	}
	s := &Store{db: db, offlineSeconds: 7200, vault: v, now: time.Now, sanitizeText: safeDiagnostic, redactProxy: proxyOrigin}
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
	// Set when dispatch_mode is added to a pre-v1.2 accounts table: every row
	// then carries the column default and must be classified below.
	addedDispatchMode := false
	addedUserKind := false
	addedDeviceCard := false
	addedAutoChosen := false
	addedExhaustion := false
	// Development builds created this table without the interrupted status.
	// It holds a week of diagnostics at most and no released version has it.
	var oldReceipts bool
	if err := tx.QueryRow(`SELECT count(*)>0 FROM sqlite_master WHERE name='import_receipts' AND sql NOT LIKE '%interrupted%'`).Scan(&oldReceipts); err != nil {
		return err
	}
	if oldReceipts {
		if _, err := tx.Exec(`DROP TABLE import_receipts`); err != nil {
			return err
		}
	}
	addedServiceDays := false
	// Existing tables need their columns before schema.sql installs indexes.
	// Keep DDL, the vault check and backfill atomic even on a wrong key.
	// Each column stands for itself, so the order does not matter. What needs data
	// from more than one follows after schema.sql. TestUpgradeFrom060 compares the
	// result with a new database.
	for _, column := range append([]struct{ table, name, ddl string }{
		{"tenants", "key_version", `ALTER TABLE tenants ADD COLUMN key_version INTEGER NOT NULL DEFAULT 1`},
		{"tenants", "username", `ALTER TABLE tenants ADD COLUMN username TEXT NOT NULL DEFAULT ''`},
		{"tenants", "password_hash", `ALTER TABLE tenants ADD COLUMN password_hash TEXT NOT NULL DEFAULT ''`},
		{"tenants", "is_admin", `ALTER TABLE tenants ADD COLUMN is_admin INTEGER NOT NULL DEFAULT 0`},
		{"accounts", "deleted_at", `ALTER TABLE accounts ADD COLUMN deleted_at INTEGER NOT NULL DEFAULT 0`},
		{"accounts", "exclusive_id", `ALTER TABLE accounts ADD COLUMN exclusive_id TEXT REFERENCES exclusive_accounts(id) CHECK(exclusive_id IS NULL OR exclusive_id=id)`},
		{"accounts", "dispatch_mode", `ALTER TABLE accounts ADD COLUMN dispatch_mode TEXT NOT NULL DEFAULT 'share' CHECK(dispatch_mode IN ('share','lease'))`},
		{"accounts", "rt_fingerprint", `ALTER TABLE accounts ADD COLUMN rt_fingerprint TEXT NOT NULL DEFAULT ''`},
		{"budget_rules", "uncertain_reason", `ALTER TABLE budget_rules ADD COLUMN uncertain_reason TEXT NOT NULL DEFAULT ''`},
		{"budget_rules", "exhaustion_seq", `ALTER TABLE budget_rules ADD COLUMN exhaustion_seq INTEGER NOT NULL DEFAULT 0`},
		{"budget_rules", "exhaustion_latched", `ALTER TABLE budget_rules ADD COLUMN exhaustion_latched INTEGER NOT NULL DEFAULT 0`},
		{"devices", "cert_issued_at", `ALTER TABLE devices ADD COLUMN cert_issued_at INTEGER NOT NULL DEFAULT 0`},
		{"devices", "cert_expires_at", `ALTER TABLE devices ADD COLUMN cert_expires_at INTEGER NOT NULL DEFAULT 0`},
		{"client_reports", "version", `ALTER TABLE client_reports ADD COLUMN version INTEGER NOT NULL DEFAULT 1`},
		{"pools", "version", `ALTER TABLE pools ADD COLUMN version INTEGER NOT NULL DEFAULT 1`},
		{"devices", "token_hash", `ALTER TABLE devices ADD COLUMN token_hash TEXT`},
		{"devices", "grant_seq", `ALTER TABLE devices ADD COLUMN grant_seq INTEGER NOT NULL DEFAULT 0`},
		{"devices", "protocol_version", `ALTER TABLE devices ADD COLUMN protocol_version INTEGER NOT NULL DEFAULT 1`},
		{"devices", "device_seq", `ALTER TABLE devices ADD COLUMN device_seq INTEGER NOT NULL DEFAULT 0`},
		{"devices", "dispatch_enabled", `ALTER TABLE devices ADD COLUMN dispatch_enabled INTEGER NOT NULL DEFAULT 1`},
		{"devices", "excluded_account_id", `ALTER TABLE devices ADD COLUMN excluded_account_id TEXT NOT NULL DEFAULT ''`},
		{"devices", "exclusive_current_id", `ALTER TABLE devices ADD COLUMN exclusive_current_id TEXT NOT NULL DEFAULT ''`},
		{"devices", "exclusive_switch_reason", `ALTER TABLE devices ADD COLUMN exclusive_switch_reason TEXT NOT NULL DEFAULT ''`},
		{"devices", "exclusive_switch_at", `ALTER TABLE devices ADD COLUMN exclusive_switch_at INTEGER NOT NULL DEFAULT 0`},
		{"devices", "client_local_state", `ALTER TABLE devices ADD COLUMN client_local_state TEXT NOT NULL DEFAULT ''`},
		{"devices", "last_client_seen_at", `ALTER TABLE devices ADD COLUMN last_client_seen_at INTEGER NOT NULL DEFAULT 0`},
		{"grants", "last_ack_at", `ALTER TABLE grants ADD COLUMN last_ack_at INTEGER NOT NULL DEFAULT 0`},
		{"grants", "last_push_at", `ALTER TABLE grants ADD COLUMN last_push_at INTEGER NOT NULL DEFAULT 0`},
		{"grants", "return_outcome", `ALTER TABLE grants ADD COLUMN return_outcome TEXT NOT NULL DEFAULT ''`},
		{"grants", "final_generation", `ALTER TABLE grants ADD COLUMN final_generation INTEGER NOT NULL DEFAULT 0`},
		{"grants", "late_returned_at", `ALTER TABLE grants ADD COLUMN late_returned_at INTEGER NOT NULL DEFAULT 0`},
		{"grants", "closed_at", `ALTER TABLE grants ADD COLUMN closed_at INTEGER NOT NULL DEFAULT 0`},
		{"grants", "return_uploaded_gen", `ALTER TABLE grants ADD COLUMN return_uploaded_gen INTEGER NOT NULL DEFAULT 0`},
		{"grants", "via_pool", `ALTER TABLE grants ADD COLUMN via_pool INTEGER NOT NULL DEFAULT 0`},
		{"grants", "follow_pool_expiry", `ALTER TABLE grants ADD COLUMN follow_pool_expiry INTEGER NOT NULL DEFAULT 0`},
		{"grants", "rental", `ALTER TABLE grants ADD COLUMN rental INTEGER NOT NULL DEFAULT 0`},
		{"grants", "login_id", `ALTER TABLE grants ADD COLUMN login_id TEXT NOT NULL DEFAULT ''`},
		{"tenant_pools", "expires_at", `ALTER TABLE tenant_pools ADD COLUMN expires_at INTEGER NOT NULL DEFAULT 0`},
		{"exclusive_accounts", "login_verified", `ALTER TABLE exclusive_accounts ADD COLUMN login_verified INTEGER NOT NULL DEFAULT 0`},
		{"tenants", "invited_by", `ALTER TABLE tenants ADD COLUMN invited_by TEXT NOT NULL DEFAULT ''`},
		{"tenants", "invite_code", `ALTER TABLE tenants ADD COLUMN invite_code TEXT NOT NULL DEFAULT ''`},
		{"tenants", "price_group", `ALTER TABLE tenants ADD COLUMN price_group TEXT NOT NULL DEFAULT ''`},
		{"tenants", "temp_password_until", `ALTER TABLE tenants ADD COLUMN temp_password_until INTEGER NOT NULL DEFAULT 0`},
		{"tenants", "enc_totp", `ALTER TABLE tenants ADD COLUMN enc_totp BLOB`},
		{"tenants", "totp_ready", `ALTER TABLE tenants ADD COLUMN totp_ready INTEGER NOT NULL DEFAULT 0`},
		{"tenants", "totp_last", `ALTER TABLE tenants ADD COLUMN totp_last INTEGER NOT NULL DEFAULT 0`},
		{"sessions", "created_at", `ALTER TABLE sessions ADD COLUMN created_at INTEGER NOT NULL DEFAULT 0`},
		{"sessions", "seen_at", `ALTER TABLE sessions ADD COLUMN seen_at INTEGER NOT NULL DEFAULT 0`},
		{"sessions", "verified_at", `ALTER TABLE sessions ADD COLUMN verified_at INTEGER NOT NULL DEFAULT 0`},
		{"sessions", "ip", `ALTER TABLE sessions ADD COLUMN ip TEXT NOT NULL DEFAULT ''`},
		{"sessions", "agent", `ALTER TABLE sessions ADD COLUMN agent TEXT NOT NULL DEFAULT ''`},
		{"sessions", "restricted", `ALTER TABLE sessions ADD COLUMN restricted TEXT NOT NULL DEFAULT ''`},
		{"exclusive_accounts", "service_days", `ALTER TABLE exclusive_accounts ADD COLUMN service_days INTEGER NOT NULL DEFAULT 28 CHECK(service_days>0)`},
		{"exclusive_accounts", "service_started_at", `ALTER TABLE exclusive_accounts ADD COLUMN service_started_at INTEGER NOT NULL DEFAULT 0`},
		{"exclusive_accounts", "verified_at", `ALTER TABLE exclusive_accounts ADD COLUMN verified_at INTEGER NOT NULL DEFAULT 0`},
		{"exclusive_accounts", "fault", `ALTER TABLE exclusive_accounts ADD COLUMN fault TEXT NOT NULL DEFAULT ''`},
		{"exclusive_accounts", "fault_at", `ALTER TABLE exclusive_accounts ADD COLUMN fault_at INTEGER NOT NULL DEFAULT 0`},
		{"exclusive_accounts", "fault_count", `ALTER TABLE exclusive_accounts ADD COLUMN fault_count INTEGER NOT NULL DEFAULT 0`},
		{"exclusive_accounts", "login_note", `ALTER TABLE exclusive_accounts ADD COLUMN login_note TEXT NOT NULL DEFAULT ''`},
		{"exclusive_accounts", "has_inbox", `ALTER TABLE exclusive_accounts ADD COLUMN has_inbox INTEGER NOT NULL DEFAULT 0`},
		{"tenants", "insider", `ALTER TABLE tenants ADD COLUMN insider INTEGER NOT NULL DEFAULT 0`},
		{"exclusive_accounts", "quota_due_at", `ALTER TABLE exclusive_accounts ADD COLUMN quota_due_at INTEGER NOT NULL DEFAULT 0`},
		{"exclusive_accounts", "quota_read_ms", `ALTER TABLE exclusive_accounts ADD COLUMN quota_read_ms INTEGER NOT NULL DEFAULT 0`},
		{"exclusive_accounts", "signin_turn", `ALTER TABLE exclusive_accounts ADD COLUMN signin_turn INTEGER NOT NULL DEFAULT 0`},
		{"devices", "client_login", `ALTER TABLE devices ADD COLUMN client_login INTEGER NOT NULL DEFAULT 0`},
		{"shop_orders", "auto_replaced", `ALTER TABLE shop_orders ADD COLUMN auto_replaced INTEGER NOT NULL DEFAULT 0`},
	}, accessHealthColumns...) {
		var missing bool
		if err := tx.QueryRow(`SELECT count(*)>0 AND count(*) FILTER (WHERE name=?)=0
			FROM pragma_table_info(?)`, column.name, column.table).Scan(&missing); err != nil {
			return err
		}
		if missing {
			if _, err := tx.Exec(column.ddl); err != nil {
				return err
			}
			if column.table == "budget_rules" && column.name == "exhaustion_latched" {
				addedExhaustion = true
			}
			if column.table == "accounts" && column.name == "dispatch_mode" {
				addedDispatchMode = true
			}
			if column.table == "tenants" && column.name == "user_kind" {
				addedUserKind = true
			}
			if column.name == "exclusive_auto_chosen" {
				addedAutoChosen = true
			}
			if column.name == "service_days" {
				addedServiceDays = true
			}
			if column.name == "verified_at" {
				// A login that the administrator completed has proved the card.
				if _, err := tx.Exec(`UPDATE exclusive_accounts SET verified_at=authorized_at WHERE generation>0`); err != nil {
					return err
				}
			}
			if column.table == "devices" && column.name == "exclusive_current_id" {
				addedDeviceCard = true
			}
			if column.table == "exclusive_accounts" && column.name == "login_verified" {
				// A new login cleared the reading, so a kept Plus or Pro reading
				// means a check already passed for the stored login.
				if _, err := tx.Exec(`UPDATE exclusive_accounts SET login_verified=1
					WHERE generation>0 AND needs_relogin=0 AND quota_json<>'' AND plan_type IN ('plus','pro')`); err != nil {
					return err
				}
			}
		}
	}
	if _, err := tx.Exec(schemaSQL); err != nil {
		return accountWriteError(err)
	}
	// Service used to start when a card was added. Cards nobody owns yet now
	// wait in stock with a full term. Delivered cards keep their end.
	if addedServiceDays {
		if _, err := tx.Exec(`UPDATE exclusive_accounts SET ends_at=? WHERE tenant_id IS NULL AND ends_at>?`, int64(stockEndsAt), s.now().Unix()); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE devices SET device_seq=grant_seq WHERE device_seq<grant_seq`); err != nil {
		return err
	}
	// Upgrade pre-v1.2 grants tables whose CHECK constraint lacked 'standby'.
	var grantsDDL string
	if err := tx.QueryRow(`SELECT COALESCE(sql, '') FROM sqlite_master WHERE type='table' AND name='grants'`).Scan(&grantsDDL); err != nil {
		return err
	}
	if grantsDDL != "" && !strings.Contains(grantsDDL, "'standby'") {
		for _, stmt := range []string{
			`CREATE TABLE grants_v12 (
				id TEXT PRIMARY KEY,
				tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
				account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
				device_id TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
				kind TEXT NOT NULL CHECK(kind IN ('share','lease')),
				status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','standby','returning','revoked','expired') AND (status <> 'standby' OR kind = 'share')),
				starts_at INTEGER NOT NULL,
				ends_at INTEGER NOT NULL,
				last_ack_generation INTEGER NOT NULL DEFAULT 0,
				last_ack_at INTEGER NOT NULL DEFAULT 0,
				return_uploaded_gen INTEGER NOT NULL DEFAULT 0,
				last_push_at INTEGER NOT NULL DEFAULT 0,
				return_outcome TEXT NOT NULL DEFAULT '',
				final_generation INTEGER NOT NULL DEFAULT 0,
				closed_at INTEGER NOT NULL DEFAULT 0,
				late_returned_at INTEGER NOT NULL DEFAULT 0,
				via_pool INTEGER NOT NULL DEFAULT 0,
				follow_pool_expiry INTEGER NOT NULL DEFAULT 0,
				rental INTEGER NOT NULL DEFAULT 0,
				login_id TEXT NOT NULL DEFAULT '',
				created_at INTEGER NOT NULL
			)`,
			`INSERT INTO grants_v12(id, tenant_id, account_id, device_id, kind, status, starts_at, ends_at, last_ack_generation, last_ack_at, return_uploaded_gen, last_push_at, return_outcome, final_generation, closed_at, late_returned_at, via_pool, follow_pool_expiry, rental, login_id, created_at)
			 SELECT id, tenant_id, account_id, device_id, kind, status, starts_at, ends_at, last_ack_generation, last_ack_at, return_uploaded_gen, last_push_at, return_outcome, final_generation, closed_at, late_returned_at, via_pool, follow_pool_expiry, rental, login_id, created_at FROM grants`,
			`DROP TABLE grants`,
			`ALTER TABLE grants_v12 RENAME TO grants`,
			`CREATE INDEX IF NOT EXISTS idx_grants_account_status ON grants(account_id, status)`,
			`CREATE INDEX IF NOT EXISTS idx_grants_device_status ON grants(device_id, status)`,
			`CREATE INDEX IF NOT EXISTS idx_grants_ends_at ON grants(ends_at)`,
			`CREATE UNIQUE INDEX IF NOT EXISTS idx_grants_device_active ON grants(device_id) WHERE status IN ('active','returning')`,
			`CREATE UNIQUE INDEX IF NOT EXISTS idx_grants_device_account_open ON grants(device_id, account_id) WHERE status IN ('active','standby','returning')`,
			`CREATE UNIQUE INDEX IF NOT EXISTS idx_grants_account_lease_active ON grants(account_id) WHERE kind='lease' AND status IN ('active','returning')`,
			`CREATE UNIQUE INDEX IF NOT EXISTS idx_grants_rental ON grants(account_id) WHERE rental=1 AND status IN ('active','standby','returning')`,
		} {
			if _, err := tx.Exec(stmt); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec(budgetSchema + "\n" + budgetSwapSchema); err != nil {
		return fmt.Errorf("budget schema: %w", err)
	}
	if _, err := tx.Exec(accountDeletionSchema); err != nil {
		return fmt.Errorf("account deletion schema: %w", err)
	}
	if addedExhaustion {
		if _, err := tx.Exec(`UPDATE budget_rules SET exhaustion_seq=1,exhaustion_latched=1
 WHERE state<>'off' AND cap>0 AND spent>=cap AND checked_at>0 AND uncertain=0 AND frozen=0`); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(exclusiveLoginSchema); err != nil {
		return fmt.Errorf("exclusive login schema: %w", err)
	}
	if _, err := tx.Exec(clientUpdateSchema); err != nil {
		return fmt.Errorf("client update schema: %w", err)
	}
	if _, err := tx.Exec(shopSchema); err != nil {
		return fmt.Errorf("shop schema: %w", err)
	}
	if _, err := tx.Exec(authSchema); err != nil {
		return fmt.Errorf("auth schema: %w", err)
	}
	if err := migrateTenantPoolExpiry(tx); err != nil {
		return err
	}
	if addedUserKind {
		if err := migrateExclusiveOwners(tx); err != nil {
			return err
		}
	}
	// Every computer keeps the card its owner had selected for all of them.
	if addedDeviceCard {
		if _, err := tx.Exec(`UPDATE devices SET exclusive_current_id=(SELECT exclusive_current_id FROM tenants t WHERE t.id=devices.tenant_id)
			WHERE status='active' AND tenant_id IN (SELECT id FROM tenants WHERE user_kind='exclusive')`); err != nil {
			return err
		}
	}
	if addedAutoChosen {
		if err := s.migrateExclusiveAuto(tx, s.now().Unix()); err != nil {
			return err
		}
	}
	// After the grants rebuild above, which would drop its triggers.
	if err := guardExclusiveCarriers(tx, s.now().Unix()); err != nil {
		return err
	}
	if s.installationID, err = ensureInstallationID(tx); err != nil {
		return err
	}
	if err := closeInterruptedImports(tx, "", "", s.now().Unix()); err != nil {
		return err
	}
	// Legacy accounts carry dispatch_mode='' (or only the column default when
	// the column was just added). '' used to mean "both A and B", which let one
	// account appear in both dispatch pools; classify each into exactly one.
	if _, err := tx.Exec(
		`UPDATE accounts SET dispatch_mode = CASE
			WHEN mode IN ('leased','lease_lost') OR EXISTS(
				SELECT 1 FROM grants g WHERE g.account_id = accounts.id AND g.kind = 'lease' AND g.status IN ('active','returning')
			) THEN 'lease'
			ELSE 'share'
		END
		WHERE dispatch_mode = '' OR ?`, boolToInt(addedDispatchMode),
	); err != nil {
		return err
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
		err := tx.QueryRow(`SELECT id, enc_tokens FROM accounts WHERE deleted_at=0 AND exclusive_id IS NULL ORDER BY rowid LIMIT 1`).Scan(&id, &sealed)
		if err == nil {
			if _, err := s.vault.Decrypt(id, sealed); err != nil {
				return vault.ErrMasterKeyMismatch
			}
		} else if errors.Is(err, sql.ErrNoRows) {
			var email string
			err = tx.QueryRow(`SELECT id, email, enc_profile FROM exclusive_accounts ORDER BY rowid LIMIT 1`).Scan(&id, &email, &sealed)
			if err == nil && s.vault.VerifyExclusiveProfile(id, email, sealed) != nil {
				return vault.ErrMasterKeyMismatch
			}
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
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
	rows, err := tx.Query(`SELECT id, enc_tokens FROM accounts WHERE deleted_at=0 AND rt_fingerprint='' AND has_refresh_token=1`)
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

// migrateTenantPoolExpiry moves the legacy tenant-wide expiry onto each of the
// tenant's pool bindings exactly once, so a time-limited customer does not
// silently become permanent, and marks open grants inside a tenant pool as
// pool-bound so they are reclaimed together with the entitlement.
func migrateTenantPoolExpiry(tx *sql.Tx) error {
	var done bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM meta WHERE key=?)`, tenantPoolExpiryMigrationKey).Scan(&done); err != nil || done {
		return err
	}
	for _, stmt := range []string{
		`UPDATE tenant_pools SET expires_at = (SELECT t.expires_at FROM tenants t WHERE t.id = tenant_pools.tenant_id)
		 WHERE expires_at = 0 AND EXISTS(SELECT 1 FROM tenants t WHERE t.id = tenant_pools.tenant_id AND t.expires_at > 0)`,
		`UPDATE tenants SET expires_at = 0 WHERE expires_at <> 0`,
		`UPDATE grants SET via_pool = 1
		 WHERE via_pool = 0 AND status IN ('active','standby','returning') AND EXISTS(
			SELECT 1 FROM tenant_pools tp JOIN pool_accounts pa ON pa.pool_id = tp.pool_id
			WHERE tp.tenant_id = grants.tenant_id AND pa.account_id = grants.account_id)`,
		`INSERT INTO meta(key, value) VALUES('` + tenantPoolExpiryMigrationKey + `', X'31')`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

const tenantPoolExpiryMigrationKey = "tenant_pool_expiry_migrated_v1"

// ensureInstallationID returns this database's permanent 128-bit identity,
// creating it on first use. It binds usage dedup keys and backups to this
// accts.db and must never change once written.
func ensureInstallationID(tx *sql.Tx) (string, error) {
	var id string
	err := tx.QueryRow(`SELECT CAST(value AS TEXT) FROM meta WHERE key='installation_id'`).Scan(&id)
	switch {
	case err == nil:
		if strings.TrimSpace(id) == "" {
			return "", errors.New("meta installation_id is empty")
		}
		return id, nil
	case !errors.Is(err, sql.ErrNoRows):
		return "", err
	}
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	id = hex.EncodeToString(raw)
	if _, err := tx.Exec(`INSERT INTO meta(key, value) VALUES('installation_id', ?)`, id); err != nil {
		return "", err
	}
	return id, nil
}

// InstallationID returns the permanent random identity of this accts.db.
func (s *Store) InstallationID() string { return s.installationID }

// Grant activity actions reported to OnGrantActivity hooks.
const (
	GrantActivityActivated = "activated"
	GrantActivityStandby   = "standby"
	GrantActivityRevoked   = "revoked"
	GrantActivityExpired   = "expired"
	GrantActivityReturned  = "returned"
)

// GrantActivityEvent describes a committed grant state transition.
type GrantActivityEvent struct {
	GrantID   string
	TenantID  string
	DeviceID  string
	AccountID string
	Action    string // "activated" | "standby" | "revoked" | "expired" | "returned"
	AtMs      int64
}

func grantEvent(g Grant, action string) GrantActivityEvent {
	return GrantActivityEvent{GrantID: g.ID, TenantID: g.TenantID, DeviceID: g.DeviceID, AccountID: g.AccountID, Action: action}
}

// grantActivity holds the optional hook and the events discovered by a
// contact transaction (see beginContact) until that transaction commits.
type grantActivity struct {
	hook    atomic.Pointer[func(GrantActivityEvent)]
	mu      sync.Mutex
	pending map[*sql.Tx][]GrantActivityEvent
}

// SetOnGrantActivity installs (or, with nil, removes) a hook called after a
// grant state transition commits. It runs synchronously on the committing
// goroutine after the database connection is released, so it must not block;
// a panic in the hook is recovered and logged.
func (s *Store) SetOnGrantActivity(fn func(GrantActivityEvent)) {
	if fn == nil {
		s.activity.hook.Store(nil)
		return
	}
	s.activity.hook.Store(&fn)
}

func (s *Store) grantActivityEnabled() bool { return s.activity.hook.Load() != nil }

// queueGrantActivity defers events until commitTx(tx) succeeds.
func (s *Store) queueGrantActivity(tx *sql.Tx, events ...GrantActivityEvent) {
	if len(events) == 0 || !s.grantActivityEnabled() {
		return
	}
	s.activity.mu.Lock()
	defer s.activity.mu.Unlock()
	if s.activity.pending == nil {
		s.activity.pending = make(map[*sql.Tx][]GrantActivityEvent)
	}
	s.activity.pending[tx] = append(s.activity.pending[tx], events...)
}

func (s *Store) takeGrantActivity(tx *sql.Tx) []GrantActivityEvent {
	s.activity.mu.Lock()
	defer s.activity.mu.Unlock()
	events := s.activity.pending[tx]
	delete(s.activity.pending, tx)
	return events
}

// commitTx commits tx and only then reports its queued events plus events.
func (s *Store) commitTx(tx *sql.Tx, events ...GrantActivityEvent) error {
	err := tx.Commit()
	queued := s.takeGrantActivity(tx)
	if err != nil {
		return err
	}
	s.emitGrantActivity(append(queued, events...)...)
	return nil
}

// rollbackTx rolls back tx (a no-op once committed) and drops queued events.
func (s *Store) rollbackTx(tx *sql.Tx) {
	_ = tx.Rollback()
	s.takeGrantActivity(tx)
}

// emitGrantActivity must only be called after the transition has committed.
func (s *Store) emitGrantActivity(events ...GrantActivityEvent) {
	hook := s.activity.hook.Load()
	if hook == nil || len(events) == 0 {
		return
	}
	at := s.now().UnixMilli()
	for _, ev := range events {
		if ev.AtMs == 0 {
			ev.AtMs = at
		}
		callGrantActivity(*hook, ev)
	}
}

func callGrantActivity(fn func(GrantActivityEvent), ev GrantActivityEvent) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("grant activity hook panicked: %v", r)
		}
	}()
	fn(ev)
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

const passwordPBKDF2Iter = 310000

// HashPassword derives a salted PBKDF2-HMAC-SHA256 hash using Go stdlib.
func HashPassword(password string) (string, error) {
	if len(password) < 6 || len(password) > 128 {
		return "", fmt.Errorf("%w: 密码长度需为 6-128 个字符", ErrInvalid)
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	dk, err := pbkdf2.Key(sha256.New, password, salt, passwordPBKDF2Iter, 32)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("pbkdf2_sha256$%d$%s$%s", passwordPBKDF2Iter, hex.EncodeToString(salt), hex.EncodeToString(dk)), nil
}

// VerifyPassword performs constant-time PBKDF2-HMAC-SHA256 verification.
func VerifyPassword(password, stored string) bool {
	parts := strings.Split(stored, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2_sha256" {
		return false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter < 10000 || iter > 2000000 {
		return false
	}
	salt, err := hex.DecodeString(parts[2])
	if err != nil || len(salt) < 8 {
		return false
	}
	want, err := hex.DecodeString(parts[3])
	if err != nil || len(want) == 0 {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, password, salt, iter, len(want))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}

func normalizeUsername(u string) string {
	return strings.ToLower(strings.TrimSpace(u))
}

func validateUsername(u string) (string, error) {
	u = normalizeUsername(u)
	if u == "" {
		return "", nil
	}
	if len([]rune(u)) < 2 || len([]rune(u)) > 64 {
		return "", fmt.Errorf("%w: 登录账号需为 2-64 个字符", ErrInvalid)
	}
	if strings.ContainsAny(u, " \t\r\n") {
		return "", fmt.Errorf("%w: 登录账号不能包含空白字符", ErrInvalid)
	}
	return u, nil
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
	if _, err := tx.Exec(`INSERT OR REPLACE INTO sessions(token_hash, role, tenant_id, expires_at, created_at, seen_at, verified_at) VALUES(?1,?2,?3,?4,?5,?5,CASE WHEN ?2='platform' AND ?3='' THEN ?5 ELSE 0 END)`,
		sessionSecretHash, role, tenantID, now+int64(ttl.Seconds()), now); err != nil {
		return err
	}
	return tx.Commit()
}

// CreateTenantSession atomically verifies tenant status and key_version before
// issuing a browser session, closing the login vs password-change concurrency window.
func (s *Store) CreateTenantSession(sessionSecretHash, tenantID string, expectedKeyVersion int64, ttl time.Duration) error {
	return s.createUserSession(sessionSecretHash, "tenant", tenantID, expectedKeyVersion, ttl)
}

// CreateAdminTenantSession issues a platform-role browser session for an
// is_admin tenant, recording the tenant as the session's own identity. It
// re-verifies status, key_version and is_admin inside the same transaction.
func (s *Store) CreateAdminTenantSession(sessionSecretHash, tenantID string, expectedKeyVersion int64, ttl time.Duration) error {
	return s.createUserSession(sessionSecretHash, "platform", tenantID, expectedKeyVersion, ttl)
}

func (s *Store) createUserSession(sessionSecretHash, role, tenantID string, expectedKeyVersion int64, ttl time.Duration) error {
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var status string
	var kv int64
	var isAdmin bool
	err = tx.QueryRow(`SELECT status, key_version, is_admin FROM tenants WHERE id = ?`, tenantID).Scan(&status, &kv, &isAdmin)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if status != "active" {
		return fmt.Errorf("%w: 该账号已被暂停，请联系管理员", ErrForbidden)
	}
	if kv != expectedKeyVersion {
		return fmt.Errorf("%w: 登录密码已变更，请重新登录", ErrForbidden)
	}
	if role == "platform" && !isAdmin {
		return fmt.Errorf("%w: 该账号没有管理员权限", ErrForbidden)
	}
	if _, err := tx.Exec(`DELETE FROM sessions WHERE expires_at <= ?`, now); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO sessions(token_hash, role, tenant_id, expires_at, created_at, seen_at, verified_at) VALUES(?1,?2,?3,?4,?5,?5,CASE WHEN ?2='platform' AND ?3='' THEN ?5 ELSE 0 END)`,
		sessionSecretHash, role, tenantID, now+int64(ttl.Seconds()), now); err != nil {
		return err
	}
	return tx.Commit()
}

// LookupSession resolves a browser session. tenantID is the scoping tenant for
// "tenant" sessions; for "platform" sessions it is the admin's own linked
// tenant ("" for admin.key logins) and grants no extra scope. A user-backed
// platform session dies as soon as its tenant is suspended or loses is_admin.
func (s *Store) LookupSession(sessionSecretHash string) (role, tenantID, tenantName string, err error) {
	return lookupSession(s.db, sessionSecretHash, s.now().Unix())
}

type rowQuerier interface{ QueryRow(string, ...any) *sql.Row }

func lookupSession(q rowQuerier, sessionSecretHash string, now int64) (role, tenantID, tenantName string, err error) {
	err = q.QueryRow(`SELECT role, tenant_id FROM sessions WHERE token_hash = ? AND expires_at > ?`,
		sessionSecretHash, now).Scan(&role, &tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", "", ErrNotFound
	}
	if err != nil {
		return "", "", "", err
	}
	if tenantID != "" {
		var status string
		var isAdmin bool
		err = q.QueryRow(`SELECT name, status, is_admin FROM tenants WHERE id = ?`, tenantID).Scan(&tenantName, &status, &isAdmin)
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", "", ErrNotFound
		}
		if err != nil {
			return "", "", "", err
		}
		if status != "active" {
			return "", "", "", fmt.Errorf("%w: 租户已暂停", ErrForbidden)
		}
		if role == "platform" && !isAdmin {
			return "", "", "", fmt.Errorf("%w: 管理员权限已撤销", ErrForbidden)
		}
	}
	return role, tenantID, tenantName, nil
}

func (s *Store) DeleteSession(sessionSecretHash string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE token_hash = ?`, sessionSecretHash)
	return err
}

// LookupTenantByCredentials verifies a tenant login. Tenants never expire;
// only the administrator-controlled status gates access. isAdmin only matters
// to the web console login; desktop device login must ignore it.
func (s *Store) LookupTenantByCredentials(username, password string) (id, name, status string, keyVersion int64, isAdmin bool, err error) {
	u := normalizeUsername(username)
	if u == "" || password == "" {
		return "", "", "", 0, false, ErrNotFound
	}
	var pwHash string
	err = s.db.QueryRow(`SELECT id, name, status, key_version, password_hash, is_admin FROM tenants WHERE username = ?`, u).
		Scan(&id, &name, &status, &keyVersion, &pwHash, &isAdmin)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", "", "", 0, false, err
	}
	// An unknown user has no hash and takes just as long to refuse.
	ok, err := verifyLimited(password, pwHash)
	if err != nil {
		return "", "", "", 0, false, err
	}
	if !ok {
		return "", "", "", 0, false, ErrNotFound
	}
	return id, name, status, keyVersion, isAdmin, nil
}

// --- Tenants & Pools ---

// TenantPoolInput binds a pool to a tenant until ExpiresAt (unix seconds, 0 = permanent).
type TenantPoolInput struct {
	PoolID    string
	ExpiresAt int64
}

// TenantInput carries tenant settings. Tenants themselves never expire: each
// pool binding carries its own expiry. Pools wins over PoolIDs when non-nil;
// PoolIDs alone keeps the current expiry of retained pools (new ones are permanent).
// Leaving both nil keeps the current bindings untouched on update.
type TenantInput struct {
	UserKind            string
	ExclusiveAutoSwitch *bool
	Name                string
	Username            string
	Password            string
	Status              string
	PlanName            string
	MaxDevices          int
	MaxSharedGrants     int
	MaxLeases           int
	PoolIDs             []string
	Pools               []TenantPoolInput
	Mode                *TenantModeConfig // nil keeps the stored access mode
	// UnbindDigests maps each pool being unbound to the impact the
	// administrator reviewed. nil skips the check. Otherwise the update is
	// refused if an impact has changed or an unbound pool was not reviewed.
	UnbindDigests map[string]string
	// IsAdmin also grants web Admin Console access with this account's
	// credentials. nil keeps the stored value on update (false on create).
	IsAdmin *bool
	// Insider takes part in trials: releases of the desktop client, and signing in
	// to exclusive cards on their computer. nil keeps it.
	Insider *bool
}

// poolBindings resolves the requested tenant pool bindings, or nil when unchanged.
func (in TenantInput) poolBindings(current map[string]int64) ([]TenantPoolInput, error) {
	var out []TenantPoolInput
	switch {
	case in.Pools != nil:
		out = make([]TenantPoolInput, 0, len(in.Pools))
		for _, p := range in.Pools {
			if p.ExpiresAt < 0 {
				return nil, fmt.Errorf("%w: 号池到期时间无效", ErrInvalid)
			}
			out = append(out, TenantPoolInput{PoolID: strings.TrimSpace(p.PoolID), ExpiresAt: p.ExpiresAt})
		}
	case in.PoolIDs != nil:
		out = make([]TenantPoolInput, 0, len(in.PoolIDs))
		for _, id := range in.PoolIDs {
			id = strings.TrimSpace(id)
			out = append(out, TenantPoolInput{PoolID: id, ExpiresAt: current[id]})
		}
	default:
		return nil, nil
	}
	seen := map[string]bool{}
	for _, p := range out {
		if p.PoolID == "" {
			return nil, fmt.Errorf("%w: 账号池 ID 不能为空", ErrInvalid)
		}
		if seen[p.PoolID] {
			return nil, fmt.Errorf("%w: 账号池重复", ErrInvalid)
		}
		seen[p.PoolID] = true
	}
	return out, nil
}

func replaceTenantPoolsTx(tx *sql.Tx, tenantID string, pools []TenantPoolInput) error {
	if _, err := tx.Exec(`DELETE FROM tenant_pools WHERE tenant_id = ?`, tenantID); err != nil {
		return err
	}
	for _, p := range pools {
		if _, err := tx.Exec(`INSERT INTO tenant_pools(tenant_id, pool_id, expires_at) VALUES(?,?,?)`, tenantID, p.PoolID, p.ExpiresAt); err != nil {
			if isForeignKeyErr(err) {
				return fmt.Errorf("%w: 指定的账号池不存在", ErrInvalid)
			}
			return err
		}
	}
	return nil
}

// CreateTenant creates a tenant whose console login is username + password only.
// The legacy key_hash column is filled with an unusable random placeholder so the
// existing NOT NULL / UNIQUE schema stays compatible with deployed databases.
func (s *Store) CreateTenant(in TenantInput, actor string) (string, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" || len([]rune(name)) > 64 {
		return "", fmt.Errorf("%w: 租户名称需为 1-64 个字符", ErrInvalid)
	}
	username, err := validateUsername(in.Username)
	if err != nil {
		return "", err
	}
	if username == "" {
		return "", fmt.Errorf("%w: 请填写登录账号", ErrInvalid)
	}
	if in.Password == "" {
		return "", fmt.Errorf("%w: 请设置登录密码", ErrInvalid)
	}
	pwHash, err := HashPassword(in.Password)
	if err != nil {
		return "", err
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
	pools, err := in.poolBindings(nil)
	if err != nil {
		return "", err
	}
	id := NewID("ten")
	now := s.now().Unix()

	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	res, err := tx.Exec(
		`INSERT INTO tenants(id, name, username, password_hash, key_hash, status, plan_name, max_devices, max_shared_grants, max_leases, expires_at, is_admin, created_at)
		 VALUES(?,?,?,?,?,'active',?,?,?,?,0,?,?) ON CONFLICT(name) DO NOTHING`,
		id, name, username, pwHash, HashSHA256("disabled:"+NewSecret()), strings.TrimSpace(in.PlanName), in.MaxDevices, in.MaxSharedGrants, in.MaxLeases, in.IsAdmin != nil && *in.IsAdmin, now,
	)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return "", fmt.Errorf("%w: 登录账号已被占用", ErrConflict)
		}
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", fmt.Errorf("%w: 租户名称已存在", ErrConflict)
	}
	if err := s.applyUserKindTx(tx, id, in, UserKindPool, pools, actor, now); err != nil {
		return "", err
	}
	if err := replaceTenantPoolsTx(tx, id, pools); err != nil {
		return "", err
	}
	if err := applyTenantModeTx(tx, id, in.Mode, now); err != nil {
		return "", err
	}
	if err := s.recordAuditTx(tx, id, actor, "创建租户", "tenant", id, fmt.Sprintf("%s (%s)", name, in.PlanName), now); err != nil {
		return "", err
	}
	if err := s.setInsiderTx(tx, id, in.Insider, actor, now); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return id, nil
}

func (s *Store) UpdateTenant(id string, in TenantInput, actor string) error {
	_, err := s.UpdateTenantWithSync(id, in, actor)
	return err
}

// UpdateTenantWithSync updates a tenant and realigns its pool-bound grants with
// the new pool expiries. It returns devices whose grant end time changed.
// Grants left without any valid pool are reclaimed by the next ExpireGrants.
func (s *Store) UpdateTenantWithSync(id string, in TenantInput, actor string) ([]string, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" || len([]rune(name)) > 64 {
		return nil, fmt.Errorf("%w: 租户名称需为 1-64 个字符", ErrInvalid)
	}
	username, err := validateUsername(in.Username)
	if err != nil {
		return nil, err
	}
	var newPWHash string
	if in.Password != "" {
		newPWHash, err = HashPassword(in.Password)
		if err != nil {
			return nil, err
		}
	}
	if in.Status != "active" && in.Status != "suspended" {
		in.Status = "active"
	}
	if in.MaxDevices < 1 {
		return nil, fmt.Errorf("%w: 设备上限至少为 1", ErrInvalid)
	}
	if in.MaxSharedGrants < 0 || in.MaxLeases < 0 {
		return nil, fmt.Errorf("%w: 配额上限不能为负", ErrInvalid)
	}
	now := s.now().Unix()
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var curUser, curPW, oldMode, oldSingle, oldKind string
	var curAdmin bool
	if err := tx.QueryRow(`SELECT username, password_hash, access_mode, single_account_id, is_admin, user_kind FROM tenants WHERE id=?`, id).Scan(&curUser, &curPW, &oldMode, &oldSingle, &curAdmin, &oldKind); errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	current := map[string]int64{}
	rows, err := tx.Query(`SELECT pool_id, expires_at FROM tenant_pools WHERE tenant_id=?`, id)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var pid string
		var exp int64
		if err := rows.Scan(&pid, &exp); err != nil {
			rows.Close()
			return nil, err
		}
		current[pid] = exp
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	pools, err := in.poolBindings(current)
	if err != nil {
		return nil, err
	}
	if in.UnbindDigests != nil && pools != nil {
		var removed []string
		for pool := range current {
			if !slices.ContainsFunc(pools, func(p TenantPoolInput) bool { return p.PoolID == pool }) {
				removed = append(removed, pool)
			}
		}
		slices.Sort(removed)
		for _, pool := range removed {
			if err := confirmUnbindTx(tx, id, pool, in.UnbindDigests[pool], removed, now); err != nil {
				return nil, err
			}
		}
	}
	// A configured login account can never be cleared; an empty input keeps it.
	if username == "" {
		username = curUser
	}
	pwHash := curPW
	if newPWHash != "" {
		if username == "" {
			return nil, fmt.Errorf("%w: 设置密码前请填写登录账号", ErrInvalid)
		}
		pwHash = newPWHash
	} else if username != "" && pwHash == "" {
		return nil, fmt.Errorf("%w: 首次配置登录账号时请同时设置密码", ErrInvalid)
	}

	isAdmin := curAdmin
	if in.IsAdmin != nil {
		isAdmin = *in.IsAdmin
	}
	res, err := tx.Exec(
		`UPDATE tenants SET name=?, username=?, password_hash=?, status=?, plan_name=?, max_devices=?, max_shared_grants=?, max_leases=?, expires_at=0, is_admin=?, key_version=CASE WHEN ?<>'' THEN key_version+1 ELSE key_version END WHERE id=?`,
		name, username, pwHash, in.Status, strings.TrimSpace(in.PlanName), in.MaxDevices, in.MaxSharedGrants, in.MaxLeases, isAdmin, newPWHash, id,
	)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, fmt.Errorf("%w: 租户名称或登录账号已被占用", ErrConflict)
		}
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrNotFound
	}
	// Any credential or privilege change ends every browser session of this
	// user, including user-backed platform sessions.
	if newPWHash != "" {
		if _, err := tx.Exec(`UPDATE tenants SET temp_password_until=0 WHERE id=?`, id); err != nil {
			return nil, err
		}
	}
	if newPWHash != "" || isAdmin != curAdmin {
		if _, err := tx.Exec(`DELETE FROM sessions WHERE tenant_id = ?`, id); err != nil {
			return nil, err
		}
	}
	if err := s.applyUserKindTx(tx, id, in, oldKind, pools, actor, now); err != nil {
		return nil, err
	}
	if pools != nil {
		if err := replaceTenantPoolsTx(tx, id, pools); err != nil {
			return nil, err
		}
	}
	if in.Status == "suspended" {
		if err := cancelBudgetResumesTx(tx, id); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`DELETE FROM sessions WHERE tenant_id = ?`, id); err != nil {
			return nil, err
		}
	}
	if err := applyTenantModeTx(tx, id, in.Mode, now); err != nil {
		return nil, err
	}
	var mixed bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM exclusive_accounts x JOIN tenants t ON x.tenant_id=t.id
		WHERE t.id=? AND x.ends_at>? AND (t.is_admin<>0 OR t.access_mode<>'pool_free' OR EXISTS(
			SELECT 1 FROM tenant_pools p WHERE p.tenant_id=t.id AND (p.expires_at=0 OR p.expires_at>?))))`, id, now, now).Scan(&mixed); err != nil {
		return nil, err
	}
	if mixed {
		return nil, fmt.Errorf("%w: 该用户仍有有效的独享账号，不能设为管理员或同时绑定号池、旧单账号", ErrConflict)
	}
	if err := validateBudgetPools(tx, now); err != nil {
		return nil, err
	}
	if pools != nil {
		if _, err = tx.Exec(`DELETE FROM budget_resumes WHERE rule_id IN (
            SELECT b.id FROM budget_rules b WHERE b.tenant_id=? AND NOT EXISTS (
                SELECT 1 FROM tenant_pools tp WHERE tp.tenant_id=b.tenant_id AND tp.pool_id=b.target_id AND (tp.expires_at=0 OR tp.expires_at>?)))`, id, now); err != nil {
			return nil, err
		}
	}
	var newMode string
	if err := tx.QueryRow(`SELECT access_mode FROM tenants WHERE id=?`, id).Scan(&newMode); err != nil {
		return nil, err
	}
	if oldMode == AccessSingle && oldSingle != "" && newMode != AccessSingle {
		if err := s.retireDisallowedSingleGrantsTx(tx, id, oldSingle, now); err != nil {
			return nil, err
		}
	}
	devices, err := reconcilePoolGrantsTx(tx, id, "", now)
	if err != nil {
		return nil, err
	}
	if newPWHash != "" {
		if err := s.recordAuditTx(tx, id, actor, "重置密码", "tenant", id, "", now); err != nil {
			return nil, err
		}
	}
	if isAdmin != curAdmin {
		role := map[bool]string{true: "管理员", false: "普通用户"}
		if err := s.recordAuditTx(tx, id, actor, "变更管理员权限", "tenant", id, role[curAdmin]+" → "+role[isAdmin], now); err != nil {
			return nil, err
		}
	}
	if err := s.recordAuditTx(tx, id, actor, "更新租户", "tenant", id, fmt.Sprintf("%s [%s]", name, in.Status), now); err != nil {
		return nil, err
	}
	if err := s.setInsiderTx(tx, id, in.Insider, actor, now); err != nil {
		return nil, err
	}
	if oldKind == UserKindExclusive || in.UserKind == UserKindExclusive {
		return devices, s.commitExclusive(tx, id, "", true)
	}
	return devices, tx.Commit()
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
			if isForeignKeyErr(err) || strings.Contains(err.Error(), "exclusive_carrier") {
				return "", fmt.Errorf("%w: 指定的账号不存在", ErrInvalid)
			}
			return "", accountWriteError(err)
		}
	}
	if err := s.recordAuditTx(tx, "", actor, "创建账号池", "pool", id, name, now); err != nil {
		return "", err
	}
	return id, tx.Commit()
}

func (s *Store) UpdatePool(id, name, desc string, accountIDs []string, actor string) error {
	_, err := s.UpdatePoolWithSync(id, name, desc, accountIDs, actor)
	return err
}

// UpdatePoolWithSync updates a pool and realigns pool-bound grants with the
// new membership, returning devices whose grant end time changed.
func (s *Store) UpdatePoolWithSync(id, name, desc string, accountIDs []string, actor string) ([]string, error) {
	return s.updatePool(id, name, desc, accountIDs, actor, 0, nil)
}
func (s *Store) updatePool(id, name, desc string, accountIDs []string, actor string, version int64, digest *string) ([]string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len([]rune(name)) > 64 {
		return nil, fmt.Errorf("%w: 账号池名称需为 1-64 个字符", ErrInvalid)
	}
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if digest != nil {
		p, err := poolImpactTx(tx, id, "membership", "", accountIDs, now)
		if err != nil {
			return nil, err
		}
		if version != p.Version {
			return nil, &PoolConflict{"pool_version", p}
		}
		if err = p.verify(digest); err != nil {
			return nil, err
		}
	}
	res, err := tx.Exec(`UPDATE pools SET name=?, description=? WHERE id=?`, name, strings.TrimSpace(desc), id)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, fmt.Errorf("%w: 账号池名称已存在", ErrConflict)
		}
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrNotFound
	}
	if accountIDs != nil {
		if _, err := tx.Exec(`DELETE FROM pool_accounts WHERE pool_id = ?`, id); err != nil {
			return nil, err
		}
		for _, aid := range accountIDs {
			if _, err := tx.Exec(`INSERT OR IGNORE INTO pool_accounts(pool_id, account_id) VALUES(?,?)`, id, aid); err != nil {
				if isForeignKeyErr(err) || strings.Contains(err.Error(), "exclusive_carrier") {
					return nil, fmt.Errorf("%w: 指定的账号不存在", ErrInvalid)
				}
				return nil, accountWriteError(err)
			}
		}
	}
	if err := validateBudgetPools(tx, now); err != nil {
		return nil, err
	}
	devices, err := reconcilePoolGrantsTx(tx, "", "", now)
	if err != nil {
		return nil, err
	}
	if err := s.recordAuditTx(tx, "", actor, "更新账号池", "pool", id, name, now); err != nil {
		return nil, err
	}
	return devices, tx.Commit()
}

func (s *Store) DeletePool(id, actor string) error {
	_, err := s.DeletePoolWithSync(id, actor)
	return err
}

// DeletePoolWithSync deletes a pool (and its tenant bindings) and realigns the
// grants it covered, returning devices whose grant end time changed.
func (s *Store) DeletePoolWithSync(id, actor string) ([]string, error) {
	return s.deletePool(id, actor, nil)
}
func (s *Store) deletePool(id, actor string, digest *string) ([]string, error) {
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	p, err := poolImpactTx(tx, id, "delete", "", nil, now)
	if err != nil {
		return nil, err
	}
	if err = p.verify(digest); err != nil {
		return nil, err
	}
	var name string
	if err := tx.QueryRow(`SELECT name FROM pools WHERE id=?`, id).Scan(&name); errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`DELETE FROM pools WHERE id=?`, id); err != nil {
		return nil, err
	}
	devices, err := reconcilePoolGrantsTx(tx, "", "", now)
	if err != nil {
		return nil, err
	}
	if err := s.recordAuditTx(tx, "", actor, "删除账号池", "pool", id, name, now); err != nil {
		return nil, err
	}
	return devices, tx.Commit()
}
