package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Ownership is still tenants.is_admin. The directory remembers which accounts
// were created solely for the console, even after their role is removed.
const administratorSchema = `
CREATE TABLE IF NOT EXISTS administrator_directory (
 tenant_id TEXT PRIMARY KEY REFERENCES tenants(id) ON DELETE CASCADE,
 dedicated INTEGER NOT NULL DEFAULT 0,
 last_login INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS administrator_passkeys (
 credential TEXT PRIMARY KEY,
 tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
 label TEXT NOT NULL,
 public_key BLOB NOT NULL,
 counter INTEGER NOT NULL,
 added INTEGER NOT NULL,
 used INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS administrator_keys_owner ON administrator_passkeys(tenant_id);
`

const customerTenant = ` NOT IN (SELECT tenant_id FROM administrator_directory WHERE dedicated=1) `
const usableAdmin = `is_admin=1 AND status='active' AND password_hash<>'' AND username<>'' AND
 (temp_password_until=0 OR temp_password_until>?) AND
 (totp_ready=1 OR EXISTS(SELECT 1 FROM administrator_passkeys WHERE tenant_id=tenants.id))`

func (s *Store) HasAdministrator() (bool, error) {
	var ready bool
	err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM tenants WHERE "+usableAdmin+")", s.Now().Unix()).Scan(&ready)
	return ready, err
}

// Called before the change while the SQLite immediate write transaction is held.
func guardAdminTx(tx *sql.Tx, id, actor string, now int64, leaving bool) error {
	if leaving && actor == "admin:"+id {
		return conflict("self_lockout", "不能停用自己或撤销自己的管理员权限")
	}
	var last bool
	if err := tx.QueryRow("SELECT count(*)=1 AND coalesce(max(id=?),0) FROM tenants WHERE "+usableAdmin, id, now).Scan(&last); err != nil {
		return err
	}
	if last && (leaving || actor != "platform_key") {
		return conflict("last_admin", "请先让另一位管理员完成登录设置")
	}
	return nil
}

// Report current inventory, independent of past sales and expired bindings.
// The same pool account may be visible through several bindings.
const administratorAccounts = `(
 (SELECT count(*) FROM exclusive_accounts x WHERE x.tenant_id=t.id AND x.ends_at>?1)
 + (SELECT count(*) FROM accounts a WHERE a.deleted_at=0 AND a.exclusive_id IS NULL AND a.id IN (
   SELECT pa.account_id FROM tenant_pools tp JOIN pool_accounts pa ON pa.pool_id=tp.pool_id
   WHERE tp.tenant_id=t.id AND (tp.expires_at=0 OR tp.expires_at>?1)
   UNION SELECT t.single_account_id WHERE t.access_mode='single'
 ))
)`
const administratorDevices = `(SELECT count(*) FROM devices d WHERE d.tenant_id=t.id AND d.status='active')`

// What somebody bought before they became an administrator: a paid order that
// waits, runs or is in after-sales, or a place in a team.
const administratorPurchases = `(EXISTS(SELECT 1 FROM shop_orders o WHERE o.tenant_id=t.id AND o.status IN ('queued','active','aftersale'))
 OR EXISTS(SELECT 1 FROM team_seats s WHERE s.tenant_id=t.id AND s.status='waiting'))`

// Whether somebody is a customer without the role: they were one before, or
// something is theirs. Others only had the console and are suspended.
const administratorStays = "(NOT EXISTS(SELECT 1 FROM administrator_directory own WHERE own.tenant_id=t.id AND own.dedicated=1) OR " +
	administratorDevices + " > 0 OR " + administratorAccounts + " > 0 OR " + administratorPurchases +
	" OR EXISTS(SELECT 1 FROM wallets WHERE tenant_id=t.id AND (cash<>0 OR bonus<>0 OR owed<>0)))"

// An earlier server does not know who only had the console. Somebody it took the
// role from, and who can still sign in, is a customer. Called when a server starts.
func adoptCustomersTx(tx *sql.Tx) error {
	_, err := tx.Exec("UPDATE administrator_directory SET dedicated=0 WHERE dedicated=1 AND tenant_id IN (SELECT id FROM tenants WHERE is_admin=0 AND status='active')")
	return err
}

func becomeCustomerTx(tx *sql.Tx, id string) error {
	_, err := tx.Exec("UPDATE administrator_directory SET dedicated=0 WHERE tenant_id=? AND dedicated=1", id)
	return err
}

// This runs under the same write transaction as the role change. Never
// restore a suspended identity as a side effect of removing privileges.
func demoteAdministratorTx(tx *sql.Tx, id string, now int64) (bool, error) {
	var retained bool
	if err := tx.QueryRow("SELECT "+administratorStays+" FROM tenants t WHERE t.id=?2", now, id).Scan(&retained); err != nil {
		return false, err
	}
	if !retained {
		if err := cancelBudgetResumesTx(tx, id); err != nil {
			return false, err
		}
		_, err := tx.Exec("UPDATE tenants SET status='suspended' WHERE id=?", id)
		return false, err
	}
	return true, becomeCustomerTx(tx, id)
}

type Administrator struct {
	Pending bool `json:"pending,omitempty"`
	// Retires: taking the role away also suspends them.
	Retires   bool   `json:"retires,omitempty"`
	Accounts  int    `json:"accounts"`
	Devices   int    `json:"devices"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	Username  string `json:"username"`
	Status    string `json:"status"`
	TOTP      bool   `json:"totp"`
	Passkeys  int    `json:"passkeys"`
	LastLogin string `json:"lastLogin"`
}

func (s *Store) Administrators() ([]Administrator, error) {
	out := []Administrator{}
	err := eachRow(s.db, `SELECT t.id,t.name,t.username,t.status,t.totp_ready,t.temp_password_until>0,`+administratorAccounts+","+administratorDevices+",NOT "+administratorStays+`,
 (SELECT count(*) FROM administrator_passkeys WHERE tenant_id=t.id),
 coalesce(d.last_login,(SELECT max(at) FROM auth_events WHERE tenant_id=t.id AND ok=1 AND kind='web'),0)
 FROM tenants t LEFT JOIN administrator_directory d ON d.tenant_id=t.id WHERE t.is_admin=1 ORDER BY t.created_at,t.id`, func(rows *sql.Rows) error {
		var a Administrator
		var at int64
		if err := rows.Scan(&a.ID, &a.Name, &a.Username, &a.Status, &a.TOTP, &a.Pending, &a.Accounts, &a.Devices, &a.Retires, &a.Passkeys, &at); err != nil {
			return err
		}
		a.LastLogin = FormatTime(at)
		out = append(out, a)
		return nil
	}, s.Now().Unix())
	return out, err
}

func (s *Store) CreateAdministrator(name, username, actor string) (string, string, error) {
	name = strings.TrimSpace(name)
	u, err := validateUsername(username)
	if err != nil {
		return "", "", err
	}
	if name == "" || len([]rune(name)) > 64 || u == "" {
		return "", "", fmt.Errorf("%w: 请填写名字和账号，名字最多 64 个字", ErrInvalid)
	}
	temp, err := temporaryPassword()
	if err != nil {
		return "", "", err
	}
	hash, err := HashPassword(temp)
	if err != nil {
		return "", "", err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return "", "", err
	}
	defer tx.Rollback()
	now, id := s.Now().Unix(), NewID("ten")
	if _, err = tx.Exec(`INSERT INTO tenants(id,name,username,password_hash,temp_password_until,is_admin,user_kind,created_at) VALUES(?,?,?,?,?,1,'exclusive',?)`, id, name, u, hash, now+tempPasswordTTL, now); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return "", "", fmt.Errorf("%w: 名字或账号已被占用", ErrConflict)
		}
		return "", "", err
	}
	if _, err = tx.Exec("INSERT INTO administrator_directory(tenant_id,dedicated) VALUES(?,1)", id); err != nil {
		return "", "", err
	}
	if err = s.recordAuditTx(tx, id, actor, "添加管理员", "tenant", id, name, now); err != nil {
		return "", "", err
	}
	return id, temp, tx.Commit()
}

func clearMethodsTx(tx *sql.Tx, id string) error {
	if _, err := tx.Exec("DELETE FROM administrator_passkeys WHERE tenant_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM auth_limits WHERE key=?", totpKey(id)); err != nil {
		return err
	}
	return requireOneRow(tx.Exec("UPDATE tenants SET totp_ready=0,enc_totp=NULL,totp_last=0,key_version=key_version+1 WHERE id=?", id))
}

// Former console identities stay outside customer reports but remain selectable.
func (s *Store) FormerAdministrators() ([]Administrator, error) {
	out := []Administrator{}
	err := eachRow(s.db, `SELECT id,name,username FROM tenants t JOIN administrator_directory d ON d.tenant_id=t.id
 WHERE t.is_admin=0 AND d.dedicated=1 ORDER BY name`, func(r *sql.Rows) error {
		var a Administrator
		if err := r.Scan(&a.ID, &a.Name, &a.Username); err != nil {
			return err
		}
		out = append(out, a)
		return nil
	})
	return out, err
}

func (s *Store) ChangeAdministrator(id, action, actor string) error {
	_, err := s.ChangeAdministratorWithSync(id, action, actor)
	return err
}

type AdministratorChange struct {
	Devices   []string
	Suspended bool
}

func (s *Store) ChangeAdministratorWithSync(id, action, actor string) (change AdministratorChange, err error) {
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	err = s.updateAdministrator(id, action, actor, &change)
	return
}

func (s *Store) updateAdministrator(id, action, actor string, change *AdministratorChange) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var admin, dedicated, configured bool
	var status, kind string
	err = tx.QueryRow(`SELECT t.is_admin,t.status,t.user_kind,coalesce(d.dedicated,0),t.username<>'' AND t.password_hash<>'' FROM tenants t LEFT JOIN administrator_directory d ON d.tenant_id=t.id WHERE t.id=?`, id).Scan(&admin, &status, &kind, &dedicated, &configured)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	now := s.Now().Unix()
	if admin == (action == "grant") {
		return conflict("role_changed", "管理员权限已变更，请刷新")
	}
	if action == "suspend" || action == "revoke" || action == "reset" {
		if err = guardAdminTx(tx, id, actor, now, action != "reset"); err != nil {
			return err
		}
	}
	var label string
	switch action {
	case "grant":
		if !configured || status != "active" && !dedicated {
			return fmt.Errorf("%w: 请选择已启用并设有密码的用户", ErrInvalid)
		}
		label = "授予管理员权限"
		_, err = tx.Exec("UPDATE tenants SET is_admin=1,status='active',key_version=key_version+1 WHERE id=?", id)
	case "suspend", "restore":
		status, label = "active", "恢复管理员"
		if action == "suspend" {
			status, label = "suspended", "停用管理员"
			if err = cancelBudgetResumesTx(tx, id); err != nil {
				return err
			}
		}
		_, err = tx.Exec("UPDATE tenants SET status=?,key_version=key_version+1 WHERE id=?", status, id)
	case "reset", "revoke":
		label = "重置登录方式"
		if err = clearMethodsTx(tx, id); err != nil {
			return err
		}
		if action == "revoke" {
			label = "撤销管理员权限"
			retained, e := demoteAdministratorTx(tx, id, now)
			if e != nil {
				return e
			}
			if !retained {
				status = "suspended"
			}
			_, err = tx.Exec("UPDATE tenants SET is_admin=0 WHERE id=?", id)
		}
	default:
		return ErrInvalid
	}
	if err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM sessions WHERE tenant_id=?", id); err != nil {
		return err
	}
	if err = s.recordAuditTx(tx, id, actor, label, "tenant", id, "", now); err != nil {
		return err
	}
	if action == "reset" {
		return tx.Commit()
	}
	change.Suspended = status == "suspended" && action != "grant"
	change.Devices, err = reconcilePoolGrantsTx(tx, id, "", now)
	if err != nil {
		return err
	}
	return s.commitTenantChange(tx, id, kind == UserKindExclusive)
}

func markAdminLogin(q interface {
	Exec(string, ...any) (sql.Result, error)
}, id string, now int64) error {
	_, err := q.Exec(`INSERT INTO administrator_directory(tenant_id,last_login) VALUES(?,?) ON CONFLICT(tenant_id) DO UPDATE SET last_login=excluded.last_login`, id, now)
	return err
}
