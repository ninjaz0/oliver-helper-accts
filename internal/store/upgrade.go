package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// 0.6.0 did not set user_version. A zero alone is never proof of its layout.
const schemaVersion = 700

var ErrUnsupportedSchema = errors.New("数据库结构不受支持")
var errUnknownLayout = fmt.Errorf("%w，请使用完整的 0.6.0 备份（含直接购买版）或匹配此数据库的服务端", ErrUnsupportedSchema)

// Differences from 55f5a52, the last deployed 0.6.0 server.
var tablesAdded070 = map[string]bool{
	"exclusive_logins":  true,
	"exclusive_signins": true,
	"client_devices":    true,
	"client_refused":    true,
}

var columnsAdded070 = strings.Fields(`
	tenants.exclusive_auto_chosen tenants.insider
	devices.client_login
	grants.rental grants.login_id
	shop_orders.auto_replaced
	exclusive_accounts.verified_at exclusive_accounts.fault exclusive_accounts.fault_at
	exclusive_accounts.fault_count exclusive_accounts.login_note exclusive_accounts.has_inbox
	exclusive_accounts.quota_due_at exclusive_accounts.quota_read_ms exclusive_accounts.signin_turn
`)

func installSchema(tx *sql.Tx) error {
	for _, ddl := range []string{schemaSQL, budgetSchema, budgetSwapSchema, accountDeletionSchema, exclusiveLoginSchema, clientUpdateSchema, shopSchema, authSchema} {
		if _, err := tx.Exec(ddl); err != nil {
			return accountWriteError(err)
		}
	}
	return nil
}

// Compare names independently of physical column order. An installation that
// reached 0.6.0 through ALTER TABLE can have a different order from a fresh one.
func columns(tx *sql.Tx) (map[string]bool, error) {
	rows, err := tx.Query(`SELECT m.name||'.'||p.name FROM sqlite_schema m JOIN pragma_table_info(m.name) p
        WHERE m.type='table' AND m.name NOT LIKE 'sqlite_%'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	return cols, rows.Err()
}

var currentColumns = sync.OnceValues(func() (map[string]bool, error) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := installSchema(tx); err != nil {
		return nil, err
	}
	return columns(tx)
})

func checkLayout(tx *sql.Tx) (int, error) {
	var version, objects int
	if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return 0, err
	}
	if version != 0 && version != schemaVersion {
		return 0, fmt.Errorf("%w (user_version=%d)", errUnknownLayout, version)
	}
	if err := tx.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name NOT LIKE 'sqlite_%'").Scan(&objects); err != nil {
		return 0, err
	}
	if objects == 0 && version == 0 {
		return 0, nil
	}
	actual, err := columns(tx)
	if err != nil {
		return 0, err
	}
	// 0.6.0 adds these retired columns back without resetting user_version.
	if version == schemaVersion && actual["tenants.exclusive_current_id"] && actual["exclusive_accounts.login_verified"] {
		return 0, fmt.Errorf("%w。这个数据库被旧版服务端打开过，请恢复备份", ErrUnsupportedSchema)
	}
	want, err := currentColumns()
	if err != nil {
		return 0, err
	}
	var missingPurchases bool
	if version == 0 {
		// The v0.6.0 tag predates direct purchase. Only a wholly absent table
		// is optional. A deployed table must have all its columns.
		if err := tx.QueryRow("SELECT NOT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='topup_purchases' COLLATE NOCASE)").Scan(&missingPurchases); err != nil {
			return 0, err
		}
		for col := range actual {
			table, _, _ := strings.Cut(col, ".")
			if tablesAdded070[strings.ToLower(table)] {
				return 0, fmt.Errorf("%w (意外的 %s)", errUnknownLayout, col)
			}
		}
		for _, old := range []string{"tenants.key_hash", "tenants.expires_at", "tenants.exclusive_current_id", "exclusive_accounts.login_verified"} {
			if !actual[old] {
				return 0, fmt.Errorf("%w (缺少 %s)", errUnknownLayout, old)
			}
			delete(actual, old)
		}
		for _, added := range columnsAdded070 {
			if actual[added] {
				return 0, fmt.Errorf("%w (意外的 %s)", errUnknownLayout, added)
			}
			actual[added] = true
		}
		version = 600
	}
	for col := range want {
		table, _, _ := strings.Cut(col, ".")
		if version == 600 && (tablesAdded070[table] || missingPurchases && table == "topup_purchases") {
			continue
		}
		if !actual[col] {
			return 0, fmt.Errorf("%w (缺少 %s)", errUnknownLayout, col)
		}
	}
	// Never discard an unrecognized column while rebuilding tenants.
	for col := range actual {
		if strings.HasPrefix(col, "tenants.") && !want[col] {
			return 0, fmt.Errorf("%w (未知字段 %s)", errUnknownLayout, col)
		}
	}
	var id string
	if err := tx.QueryRow("SELECT value FROM meta WHERE key='installation_id'").Scan(&id); err != nil || strings.TrimSpace(id) == "" {
		return 0, fmt.Errorf("%w (缺少安装标识 meta.installation_id)", errUnknownLayout)
	}
	return version, nil
}

// key_hash had a UNIQUE constraint. Rebuild just tenants, copying named
// columns so that no other table, password or account balance is rewritten.
const tenantColumns060 = `id,name,username,password_hash,key_version,status,plan_name,max_devices,max_shared_grants,max_leases,
user_kind,exclusive_auto_switch,access_mode,single_account_id,current_account_id,swap_policy,swap_auto_triggers,swap_silent_auto,
swap_daily_limit,is_admin,invited_by,invite_code,price_group,temp_password_until,enc_totp,totp_ready,totp_last,created_at`

func (s *Store) upgrade060(tx *sql.Tx) error {
	if _, err := tx.Exec(`
        CREATE TEMP TABLE saved_tenants AS SELECT ` + tenantColumns060 + ` FROM tenants;
        DROP TABLE tenants;
        ALTER TABLE grants ADD COLUMN rental INTEGER NOT NULL DEFAULT 0;
        ALTER TABLE grants ADD COLUMN login_id TEXT NOT NULL DEFAULT '';
        ALTER TABLE devices ADD COLUMN client_login INTEGER NOT NULL DEFAULT 0;
        ALTER TABLE shop_orders ADD COLUMN auto_replaced INTEGER NOT NULL DEFAULT 0;
        ALTER TABLE exclusive_accounts DROP COLUMN login_verified;
        ALTER TABLE exclusive_accounts ADD COLUMN verified_at INTEGER NOT NULL DEFAULT 0;
        ALTER TABLE exclusive_accounts ADD COLUMN fault TEXT NOT NULL DEFAULT '';
        ALTER TABLE exclusive_accounts ADD COLUMN fault_at INTEGER NOT NULL DEFAULT 0;
        ALTER TABLE exclusive_accounts ADD COLUMN fault_count INTEGER NOT NULL DEFAULT 0;
        ALTER TABLE exclusive_accounts ADD COLUMN login_note TEXT NOT NULL DEFAULT '';
        ALTER TABLE exclusive_accounts ADD COLUMN has_inbox INTEGER NOT NULL DEFAULT 0;
        ALTER TABLE exclusive_accounts ADD COLUMN quota_due_at INTEGER NOT NULL DEFAULT 0;
        ALTER TABLE exclusive_accounts ADD COLUMN quota_read_ms INTEGER NOT NULL DEFAULT 0;
        ALTER TABLE exclusive_accounts ADD COLUMN signin_turn INTEGER NOT NULL DEFAULT 0;
        UPDATE exclusive_accounts SET verified_at=authorized_at WHERE generation>0;
    `); err != nil {
		return err
	}
	if err := installSchema(tx); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO tenants(` + tenantColumns060 + `) SELECT * FROM temp.saved_tenants;
        DROP TABLE temp.saved_tenants;`); err != nil {
		return err
	}
	now := s.now().Unix()
	if err := s.migrateExclusiveAuto(tx, now); err != nil {
		return err
	}
	// The old computer may still hold a login. Close both pending and active
	// leases, keeping the grant and audit history, and require a fresh login.
	if _, err := tx.Exec(`UPDATE devices SET device_seq=device_seq+1,grant_seq=grant_seq+1 WHERE id IN
          (SELECT device_id FROM grants WHERE kind='lease' AND status IN ('active','returning'))`); err != nil {
		return err
	}
	for _, stmt := range []string{
		`INSERT INTO audit_logs(id,tenant_id,actor,action,target_type,target_id,detail,at)
          SELECT 'audit_'||lower(hex(randomblob(16))),tenant_id,'upgrade-0.7.0','强制收回租约','grant',id,account_id,?
          FROM grants WHERE kind='lease' AND status IN ('active','returning')`,
		`UPDATE accounts SET mode='lease_lost',refresh_owner='none',last_error='旧版租约已结束，请重新登录',updated_at=?
          WHERE deleted_at=0 AND exclusive_id IS NULL AND id IN
          (SELECT account_id FROM grants WHERE kind='lease' AND status IN ('active','returning'))`,
		`UPDATE grants SET status='revoked',return_outcome='revoked',closed_at=?
          WHERE kind='lease' AND status IN ('active','returning')`,
	} {
		if _, err := tx.Exec(stmt, now); err != nil {
			return err
		}
	}
	return s.endCommandLineDevices(tx, now)
}

// The command line client is gone. Its computers identified themselves with a
// certificate instead of a login, and can never connect again.
func (s *Store) endCommandLineDevices(tx *sql.Tx, now int64) error {
	const theirs = `(SELECT id FROM devices WHERE status='active' AND token_hash IS NULL)`
	for _, stmt := range []string{
		`INSERT INTO audit_logs(id,tenant_id,actor,action,target_type,target_id,detail,at)
          SELECT 'audit_'||lower(hex(randomblob(16))),tenant_id,'upgrade-0.7.0','停用命令行设备','device',id,name,?1
          FROM devices WHERE id IN ` + theirs,
		`UPDATE accounts SET mode='idle',updated_at=?1 WHERE mode='shared'
          AND id IN (SELECT account_id FROM grants WHERE kind='share' AND status IN ('active','standby') AND device_id IN ` + theirs + `)
          AND id NOT IN (SELECT account_id FROM grants WHERE kind='share' AND status IN ('active','standby') AND device_id NOT IN ` + theirs + `)`,
		`UPDATE grants SET status='revoked',return_outcome='revoked',closed_at=?1
          WHERE status IN ('active','standby') AND device_id IN ` + theirs,
	} {
		if _, err := tx.Exec(stmt, now); err != nil {
			return err
		}
	}
	_, err := tx.Exec(`UPDATE devices SET status='revoked',device_seq=device_seq+1,grant_seq=grant_seq+1 WHERE id IN ` + theirs)
	return err
}
