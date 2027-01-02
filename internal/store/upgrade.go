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
	"exclusive_signin_windows": true,
	"exclusive_aliases":        true,
	"administrator_directory":  true, "administrator_passkeys": true,
	"badge_progress":         true,
	"badge_awards":           true,
	"churn_contacts":         true,
	"announcements":          true,
	"announcement_receipts":  true,
	"openai_status_settings": true,
	"exclusive_logins":       true,
	"exclusive_signins":      true,
	"client_devices":         true,
	"client_refused":         true,
	"shop_auto_reissues":     true,
	"client_requests":        true,
	"ip_holds":               true,
	"ip_changes":             true,
	"ip_passes":              true,
	"ip_clients":             true,
	"ip_waivers":             true,
	"ip_uses":                true,
	"ip_exclusions":          true,
	"exclusive_login_checks": true,
	"member_levels":          true,
	"level_prices":           true,
	"member_users":           true,
	"product_floors":         true,
	"price_quotes":           true,
	"coupon_kinds":           true,
	"coupons":                true,
	"coupon_uses":            true,
	"invite_steps":           true,
	"invite_counts":          true,
	"invite_rewards":         true,
	"invite_quiet":           true,
	"gift_batches":           true,
	"gift_codes":             true,
	"gift_card_reports":      true,
	"team_offers":            true,
	"team_buys":              true,
	"team_seats":             true,
	"team_payments":          true,
	"finance_records":        true,
}

var columnsAdded070 = strings.Fields(`
	tenants.exclusive_auto_chosen tenants.insider
	devices.client_login
	grants.rental grants.login_id
	devices.resume_card_id shop_orders.auto_replaced shop_orders.last_card_id
	shop_products.deleted_at
	topup_purchases.effect topup_purchases.plan topup_purchases.days
	topup_purchases.rebate_bp topup_purchases.group_id topup_purchases.group_name
	exclusive_accounts.verified_at exclusive_accounts.fault exclusive_accounts.fault_at
	exclusive_accounts.fault_count exclusive_accounts.login_note exclusive_accounts.has_inbox
	exclusive_accounts.quota_due_at exclusive_accounts.quota_read_ms exclusive_accounts.signin_turn
	exclusive_accounts.note exclusive_accounts.hide_info
`)

const addVisibilityColumn = `ALTER TABLE exclusive_accounts ADD COLUMN hide_info INTEGER NOT NULL DEFAULT 0;`
const addNoteColumn = `ALTER TABLE exclusive_accounts ADD COLUMN note TEXT NOT NULL DEFAULT '';`

func installSchema(tx *sql.Tx) error {
	for _, ddl := range []string{schemaSQL, exclusiveAliasSchema, budgetSchema, budgetSwapSchema, accountDeletionSchema, exclusiveLoginSchema, signinWindowSchema, clientUpdateSchema, shopSchema, authSchema, clientShopSchema, ipPauseSchema, statusSchema, announcementSchema, churnSchema, badgeSchema, exclusiveCheckSchema, levelsSchema, couponsSchema, inviteGoalSchema, giftsSchema, teamsSchema, financeSchema, administratorSchema} {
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

const addDeletedColumn = `ALTER TABLE shop_products ADD COLUMN deleted_at INTEGER NOT NULL DEFAULT 0;`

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
	if version == schemaVersion {
		// Added after 0.7.1 without a new version, because earlier servers do
		// not mind these tables. Not in an empty database: that would look like
		// an old one.
		if _, err := tx.Exec(signinWindowSchema + exclusiveAliasSchema + clientShopSchema + ipPauseSchema + statusSchema + announcementSchema + churnSchema + badgeSchema + exclusiveCheckSchema + levelsSchema + couponsSchema + inviteGoalSchema + giftsSchema + teamsSchema + financeSchema + administratorSchema); err != nil {
			return 0, err
		}
	}
	actual, err := columns(tx)
	if err != nil {
		return 0, err
	}
	// Added after 0.7.3 without a new version: earlier servers name the columns
	// that they read and write, so they neither mind it nor lose what is in it.
	if version == schemaVersion && actual["exclusive_accounts.id"] && !actual["exclusive_accounts.note"] {
		if _, err := tx.Exec(addNoteColumn); err != nil {
			return 0, err
		}
		actual["exclusive_accounts.note"] = true
	}
	if version == schemaVersion && actual["exclusive_accounts.id"] && !actual["exclusive_accounts.hide_info"] {
		if _, err := tx.Exec(addVisibilityColumn); err != nil {
			return 0, err
		}
		actual["exclusive_accounts.hide_info"] = true
	}
	// 0.6.0 adds these retired columns back without resetting user_version.
	if version == schemaVersion && actual["tenants.exclusive_current_id"] && actual["exclusive_accounts.login_verified"] {
		return 0, fmt.Errorf("%w。这个数据库被旧版服务端打开过，请恢复备份", ErrUnsupportedSchema)
	}
	// Added after 0.7.3 without a new version: earlier servers name the columns
	// that they read and write, so they neither mind it nor lose what is in it.
	if version == schemaVersion && actual["shop_products.id"] && !actual["shop_products.deleted_at"] {
		if _, err := tx.Exec(addDeletedColumn); err != nil {
			return 0, err
		}
		actual["shop_products.deleted_at"] = true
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
	if err := s.checkQueuedRenewals(tx, s.now().Unix()); err != nil {
		return err
	}
	var purchases bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='topup_purchases')`).Scan(&purchases); err != nil {
		return err
	}
	if purchases {
		if _, err := tx.Exec(`ALTER TABLE topup_purchases ADD COLUMN effect TEXT NOT NULL DEFAULT '';
        ALTER TABLE topup_purchases ADD COLUMN plan TEXT NOT NULL DEFAULT '';
        ALTER TABLE topup_purchases ADD COLUMN days INTEGER NOT NULL DEFAULT 0;
        ALTER TABLE topup_purchases ADD COLUMN rebate_bp INTEGER NOT NULL DEFAULT 0;
        ALTER TABLE topup_purchases ADD COLUMN group_id TEXT NOT NULL DEFAULT '';
        ALTER TABLE topup_purchases ADD COLUMN group_name TEXT NOT NULL DEFAULT '';`); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`
        CREATE TEMP TABLE saved_tenants AS SELECT ` + tenantColumns060 + ` FROM tenants;
        DROP TABLE tenants;
        ALTER TABLE grants ADD COLUMN rental INTEGER NOT NULL DEFAULT 0;
        ALTER TABLE grants ADD COLUMN login_id TEXT NOT NULL DEFAULT '';
        ALTER TABLE devices ADD COLUMN client_login INTEGER NOT NULL DEFAULT 0;
        ALTER TABLE shop_orders ADD COLUMN auto_replaced INTEGER NOT NULL DEFAULT 0;
        ALTER TABLE devices ADD COLUMN resume_card_id TEXT NOT NULL DEFAULT '';
        ALTER TABLE shop_orders ADD COLUMN last_card_id TEXT NOT NULL DEFAULT '';
        ` + addDeletedColumn + `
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
        ` + addNoteColumn + addVisibilityColumn + `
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
	// Older servers left purchases waiting even after a refund was requested.
	// A refused refund restores the balance, never the purchase.
	if _, err := tx.Exec(`UPDATE topup_purchases SET status='failed',reason='这笔充值已申请退款'
 WHERE status='waiting' AND (topup_no IN (SELECT no FROM topups WHERE status IN ('refunding','refunded'))
 OR topup_no IN (SELECT ref FROM wallet_entries WHERE kind='topup_refund'))`); err != nil {
		return err
	}
	// What the open payments are for, as far as the product is still the same.
	if _, err := tx.Exec(`UPDATE topup_purchases SET (effect,plan,days,rebate_bp)=(SELECT p.effect,p.plan,p.days,
 CASE WHEN p.rebate_bp<0 THEN COALESCE((SELECT value FROM shop_settings WHERE key='rebate_bp'),1000) ELSE p.rebate_bp END FROM shop_products p WHERE p.id=product_id)
 WHERE status='waiting' AND EXISTS(SELECT 1 FROM shop_products p JOIN topups u ON u.no=topup_no WHERE p.id=product_id AND p.updated_at<u.created_at)`); err != nil {
		return err
	}
	if err := s.unlistOddTerms(tx, now); err != nil {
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

// Older servers normally left no queued renewals. Only the earliest one
// with a matching parent can survive. A dangling reference would otherwise
// block the queue, or displace a later valid payment for the same order.
func (s *Store) checkQueuedRenewals(tx *sql.Tx, now int64) error {
	rows, err := tx.Query(`SELECT o.id,o.tenant_id,o.name,o.cash-o.refunded_cash,o.bonus-o.refunded_bonus,o.parent_id,p.id IS NOT NULL
 FROM shop_orders o LEFT JOIN shop_orders p ON p.id=o.parent_id AND p.tenant_id=o.tenant_id AND p.plan=o.plan
 AND p.effect='exclusive' AND p.status IN ('active','aftersale','ended')
 WHERE o.status='queued' AND o.effect='exclusive_renew' ORDER BY o.paid_at,o.seq`)
	if err != nil {
		return err
	}
	seen := make(map[string]bool)
	var extra []Order
	for rows.Next() {
		var o Order
		var valid bool
		if err = rows.Scan(&o.ID, &o.TenantID, &o.Name, &o.Cash, &o.Bonus, &o.ParentID, &valid); err != nil {
			rows.Close()
			return err
		}
		if valid && !seen[o.ParentID] {
			seen[o.ParentID] = true
			continue
		}
		extra = append(extra, o)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, o := range extra {
		// Before there are tables for coupons, so none of these has one.
		if err = s.payBackTx(tx, o, "重复续费或原订单不匹配，已取消并退回余额", "upgrade-0.7.0", now); err != nil {
			return err
		}
	}
	// A partially applied old renewal can already have a pending rebate.
	// Start its seven days only when the retained order actually takes effect.
	_, err = tx.Exec(`UPDATE rebates SET status='void',amount=0 WHERE status='pending'
 AND order_id IN (SELECT id FROM shop_orders WHERE effect='exclusive_renew' AND status='queued')`)
	return err
}

// Every card is sold for 28 days now. A product with another term leaves the
// shop as it is, because its price belongs to that term. Orders keep theirs.
func (s *Store) unlistOddTerms(tx *sql.Tx, now int64) error {
	rows, err := tx.Query(`UPDATE shop_products SET listed=0,version=version+1,updated_at=?
 WHERE listed=1 AND effect IN ('exclusive','exclusive_renew') AND days<>? RETURNING id,name,days`, now, DefaultServiceDays)
	if err != nil {
		return err
	}
	type product struct {
		id, name string
		days     int64
	}
	var odd []product
	for rows.Next() {
		var p product
		if err = rows.Scan(&p.id, &p.name, &p.days); err != nil {
			rows.Close()
			return err
		}
		odd = append(odd, p)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, p := range odd {
		detail := fmt.Sprintf("「%s」原来是 %d 天，已下架。服务期现在固定为 %d 天，请核对价格后重新上架", p.name, p.days, DefaultServiceDays)
		if err = alertTx(tx, "product_unlisted", p.id, clip(detail, 300), now); err != nil {
			return err
		}
		if err = s.recordAuditTx(tx, "", "upgrade-0.7.0", "shop.product_update", "product", p.id, detail, now); err != nil {
			return err
		}
	}
	return nil
}
