package store

import (
	"database/sql"
	"fmt"
	"strings"
)

type Passkey struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Added string `json:"added"`
	Used  string `json:"used"`
}

type LoginMethods struct {
	Username string    `json:"username"`
	TOTP     bool      `json:"totp"`
	Keys     []Passkey `json:"keys"`
	Version  int64     `json:"-"`
}

func (s *Store) LoginMethods(id string) (LoginMethods, error) {
	m := LoginMethods{Keys: []Passkey{}}
	tx, err := s.db.Begin()
	if err != nil {
		return m, err
	}
	defer tx.Rollback()
	if err = tx.QueryRow("SELECT username,totp_ready,key_version FROM tenants WHERE id=? AND is_admin=1 AND status='active'", id).Scan(&m.Username, &m.TOTP, &m.Version); err != nil {
		return m, err
	}
	err = eachRow(tx, "SELECT credential,label,added,used FROM administrator_passkeys WHERE tenant_id=? ORDER BY added,credential", func(r *sql.Rows) error {
		var k Passkey
		var added, used int64
		if err := r.Scan(&k.ID, &k.Label, &added, &used); err != nil {
			return err
		}
		k.Added, k.Used = FormatTime(added), FormatTime(used)
		m.Keys = append(m.Keys, k)
		return nil
	}, id)
	return m, err
}

type PasskeyOwner struct {
	ID, Username string
	Version      int64
	PublicKey    []byte
}

func (s *Store) PasskeyOwner(credential string) (o PasskeyOwner, err error) {
	err = s.db.QueryRow(`SELECT t.id,t.username,t.key_version,k.public_key FROM administrator_passkeys k JOIN tenants t ON t.id=k.tenant_id
 WHERE k.credential=? AND t.status='active' AND t.is_admin=1`, credential).Scan(&o.ID, &o.Username, &o.Version, &o.PublicKey)
	return
}

// Commit usage only if the very same key and owner are still active.
func (s *Store) UsePasskey(o PasskeyOwner, credential string, count uint32) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var old uint32
	if err = tx.QueryRow(`SELECT counter FROM administrator_passkeys k JOIN tenants t ON t.id=k.tenant_id WHERE credential=? AND public_key=? AND tenant_id=? AND t.key_version=? AND t.is_admin=1 AND t.status='active'`, credential, o.PublicKey, o.ID, o.Version).Scan(&old); err != nil {
		return err
	}
	now := s.Now().Unix()
	if old > 0 && count <= old {
		if err = alertTx(tx, "passkey_counter", o.Username, "通行密钥的使用计数未增加，请核对登录记录", now); err != nil {
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		return ErrForbidden
	}
	if _, err = tx.Exec("UPDATE administrator_passkeys SET counter=?,used=? WHERE credential=?", count, now, credential); err != nil {
		return err
	}
	return tx.Commit()
}

// A first enrollment may finish only the exact restricted session that started
// it. Any later changes need a fresh proof, including at the end of a prompt.
func adminSessionTx(tx *sql.Tx, id, session string, now int64) (string, error) {
	var restriction string
	var verified int64
	err := tx.QueryRow(`SELECT restricted,verified_at FROM sessions s JOIN tenants t ON s.tenant_id=t.id WHERE token_hash=? AND t.id=? AND role='platform' AND t.is_admin=1 AND t.status='active' AND expires_at>?`, session, id, now).Scan(&restriction, &verified)
	if err != nil || restriction == RestrictPassword {
		return "", ErrForbidden
	}
	if restriction != RestrictTOTP && !(SessionInfo{VerifiedAt: verified}).Fresh(now) {
		return "", coded(ErrForbidden, "verify_required", "此操作需要重新验证身份")
	}
	return restriction, nil
}

func (s *Store) AddPasskey(id, session, credential, label string, publicKey []byte, count uint32) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	restricted, err := adminSessionTx(tx, id, session, now)
	if err != nil {
		return err
	}
	var n int
	if err = tx.QueryRow("SELECT count(*) FROM administrator_passkeys WHERE tenant_id=?", id).Scan(&n); err != nil {
		return err
	}
	if n >= 10 {
		return conflict("key_limit", "已添加 10 个通行密钥，请先删除一个")
	}
	if restricted != "" && n != 0 {
		return ErrForbidden
	}
	label = strings.TrimSpace(label)
	if label == "" {
		label = fmt.Sprintf("通行密钥 %d", n+1)
	}
	if len([]rune(label)) > 48 {
		return fmt.Errorf("%w: 名字最多 48 个字", ErrInvalid)
	}
	res, err := tx.Exec(`INSERT INTO administrator_passkeys(credential,tenant_id,label,public_key,counter,added) VALUES(?,?,?,?,?,?) ON CONFLICT DO NOTHING`, credential, id, label, publicKey, count, now)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return conflict("key_exists", "这个通行密钥已添加")
	}
	if restricted == RestrictTOTP {
		if _, err = tx.Exec("UPDATE tenants SET key_version=key_version+1,enc_totp=NULL WHERE id=? AND totp_ready=0", id); err != nil {
			return err
		}
		if _, err = tx.Exec("DELETE FROM sessions WHERE tenant_id=? AND token_hash<>?", id, session); err != nil {
			return err
		}
		if _, err = tx.Exec("UPDATE sessions SET restricted='',verified_at=? WHERE token_hash=?", now, session); err != nil {
			return err
		}
		if err = markAdminLogin(tx, id, now); err != nil {
			return err
		}
	}
	if err = s.recordAuditTx(tx, id, "admin:"+id, "添加通行密钥", "tenant", id, label, now); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) EditPasskey(id, session, credential, label string, remove bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	if restricted, err := adminSessionTx(tx, id, session, now); err != nil {
		return err
	} else if restricted != "" {
		return ErrForbidden
	}
	action := "重命名通行密钥"
	if remove {
		action = "删除通行密钥"
		if err = requireOneRow(tx.Exec("DELETE FROM administrator_passkeys WHERE tenant_id=? AND credential=?", id, credential)); err != nil {
			return err
		}
		var ok bool
		if err = tx.QueryRow(`SELECT totp_ready OR EXISTS(SELECT 1 FROM administrator_passkeys WHERE tenant_id=tenants.id) FROM tenants WHERE id=?`, id).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return conflict("last_method", "请先添加另一种登录方式")
		}
		if _, err = tx.Exec("UPDATE tenants SET key_version=key_version+1 WHERE id=?", id); err != nil {
			return err
		}
		if _, err = tx.Exec("DELETE FROM sessions WHERE tenant_id=? AND token_hash<>?", id, session); err != nil {
			return err
		}
		label = ""
	} else {
		label = strings.TrimSpace(label)
		if label == "" || len([]rune(label)) > 48 {
			return fmt.Errorf("%w: 名字需为 1 到 48 个字", ErrInvalid)
		}
		if err = requireOneRow(tx.Exec("UPDATE administrator_passkeys SET label=? WHERE tenant_id=? AND credential=?", label, id, credential)); err != nil {
			return err
		}
	}
	if err = s.recordAuditTx(tx, id, "admin:"+id, action, "tenant", id, label, now); err != nil {
		return err
	}
	return tx.Commit()
}
