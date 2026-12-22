package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// --- Enrollment Codes & Devices ---

// CreateEnrollmentCode creates a 10-minute one-time code for enrolling a device under tenantID.
func (s *Store) CreateEnrollmentCode(tenantID, label, actor string) (rawCode string, expiresAt int64, err error) {
	now := s.now().Unix()
	expiresAt = now + 600
	raw := strings.ToUpper(NewSecret()[:16])
	rawCode = fmt.Sprintf("%s-%s-%s-%s", raw[0:4], raw[4:8], raw[8:12], raw[12:16])

	tx, err := s.db.Begin()
	if err != nil {
		return "", 0, err
	}
	defer tx.Rollback()

	var status string
	if err := tx.QueryRow(`SELECT status FROM tenants WHERE id=?`, tenantID).Scan(&status); errors.Is(err, sql.ErrNoRows) {
		return "", 0, ErrNotFound
	} else if err != nil {
		return "", 0, err
	}
	if status != "active" {
		return "", 0, fmt.Errorf("%w: 租户已暂停，无法发放注册码", ErrForbidden)
	}
	if _, err := tx.Exec(`DELETE FROM enrollment_codes WHERE expires_at <= ?`, now); err != nil {
		return "", 0, err
	}
	if _, err := tx.Exec(
		`INSERT INTO enrollment_codes(code_hash, tenant_id, label, expires_at, created_at) VALUES(?,?,?,?,?)`,
		HashSHA256(normalizeCode(rawCode)), tenantID, strings.TrimSpace(label), expiresAt, now,
	); err != nil {
		return "", 0, err
	}
	if err := s.recordAuditTx(tx, tenantID, actor, "生成设备注册码", "tenant", tenantID, "有效期 10 分钟", now); err != nil {
		return "", 0, err
	}
	return rawCode, expiresAt, tx.Commit()
}

func normalizeCode(code string) string {
	return strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(code), "-", ""))
}

// RegisterDevice consumes a one-time enrollment code and binds a device certificate fingerprint.
func (s *Store) RegisterDevice(code, name, osName, arch, hostname string, appInfo AppInfo, certFingerprint string) (Device, string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len([]rune(name)) > 64 {
		return Device{}, "", fmt.Errorf("%w: 设备名称需为 1-64 个字符", ErrInvalid)
	}
	if certFingerprint == "" {
		return Device{}, "", fmt.Errorf("%w: 缺少设备证书指纹", ErrInvalid)
	}
	now := s.now().Unix()
	appRaw, _ := json.Marshal(appInfo)

	tx, err := s.db.Begin()
	if err != nil {
		return Device{}, "", err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`DELETE FROM enrollment_codes WHERE expires_at <= ?`, now); err != nil {
		return Device{}, "", err
	}
	var revokedCert bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM revoked_certs WHERE fingerprint = ?)`, certFingerprint).Scan(&revokedCert); err != nil {
		return Device{}, "", err
	}
	if revokedCert {
		return Device{}, "", fmt.Errorf("%w: 该设备证书已被永久吊销，请重新生成设备密钥", ErrForbidden)
	}
	var exists bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM devices WHERE cert_fingerprint = ?)`, certFingerprint).Scan(&exists); err != nil {
		return Device{}, "", err
	}
	if exists {
		return Device{}, "", fmt.Errorf("%w: 该设备证书已注册", ErrConflict)
	}

	var tenantID string
	err = tx.QueryRow(`DELETE FROM enrollment_codes WHERE code_hash = ? AND expires_at > ? RETURNING tenant_id`,
		HashSHA256(normalizeCode(code)), now).Scan(&tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return Device{}, "", fmt.Errorf("%w: 注册码无效、已使用或已过期", ErrInvalid)
	}
	if err != nil {
		return Device{}, "", err
	}

	var tenantName, tenantStatus string
	var maxDevices int
	if err := tx.QueryRow(`SELECT name, status, max_devices FROM tenants WHERE id=?`, tenantID).
		Scan(&tenantName, &tenantStatus, &maxDevices); err != nil {
		return Device{}, "", err
	}
	if tenantStatus != "active" {
		return Device{}, "", fmt.Errorf("%w: 租户已暂停", ErrForbidden)
	}
	var activeDevices int
	if err := tx.QueryRow(`SELECT count(*) FROM devices WHERE tenant_id=? AND status='active'`, tenantID).Scan(&activeDevices); err != nil {
		return Device{}, "", err
	}
	if activeDevices >= maxDevices {
		return Device{}, "", fmt.Errorf("%w: 已达到租户最大设备数上限 (%d)", ErrConflict, maxDevices)
	}

	dev := Device{
		ID:              NewID("dev"),
		TenantID:        tenantID,
		Name:            name,
		OS:              strings.TrimSpace(osName),
		Arch:            strings.TrimSpace(arch),
		Hostname:        strings.TrimSpace(hostname),
		AppInfoJSON:     string(appRaw),
		CertFingerprint: certFingerprint,
		Status:          "active",
		ProtocolVersion: 1,
		DispatchEnabled: true,
		LastSeenAt:      now,
		CreatedAt:       now,
	}
	if _, err := tx.Exec(
		`INSERT INTO devices(id, tenant_id, name, os, arch, hostname, app_info_json, cert_fingerprint, status, last_seen_at, created_at)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		dev.ID, dev.TenantID, dev.Name, dev.OS, dev.Arch, dev.Hostname, dev.AppInfoJSON, dev.CertFingerprint, dev.Status, dev.LastSeenAt, dev.CreatedAt,
	); err != nil {
		return Device{}, "", err
	}
	if err := s.recordAuditTx(tx, tenantID, DeviceOwner(dev.ID), "登记设备", "device", dev.ID, fmt.Sprintf("%s (%s/%s)", dev.Name, dev.OS, dev.Arch), now); err != nil {
		return Device{}, "", err
	}
	return dev, tenantName, tx.Commit()
}

// LookupActiveDeviceByCert finds an active (non-revoked) device by its pinned cert fingerprint.
func (s *Store) LookupActiveDeviceByCert(certFingerprint string) (Device, error) {
	var d Device
	var fp, th sql.NullString
	err := s.db.QueryRow(
		`SELECT id, tenant_id, name, os, arch, hostname, app_info_json, cert_fingerprint, token_hash, grant_seq, status, last_seen_at, created_at, protocol_version, device_seq, dispatch_enabled,cert_issued_at,cert_expires_at
		 FROM devices WHERE cert_fingerprint = ? AND status = 'active'`, certFingerprint,
	).Scan(&d.ID, &d.TenantID, &d.Name, &d.OS, &d.Arch, &d.Hostname, &d.AppInfoJSON, &fp, &th, &d.GrantSeq, &d.Status, &d.LastSeenAt, &d.CreatedAt, &d.ProtocolVersion, &d.DeviceSeq, &d.DispatchEnabled, &d.CertIssuedAt, &d.CertExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return d, ErrNotFound
	}
	d.CertFingerprint = fp.String
	d.TokenHash = th.String
	return d, err
}

// LookupActiveDeviceByTokenHash finds an active (non-revoked) device by its Bearer token hash.
func (s *Store) LookupActiveDeviceByTokenHash(tokenHash string) (Device, error) {
	var d Device
	var fp, th sql.NullString
	err := s.db.QueryRow(
		`SELECT id, tenant_id, name, os, arch, hostname, app_info_json, cert_fingerprint, token_hash, grant_seq, status, last_seen_at, created_at, protocol_version, device_seq, dispatch_enabled,cert_issued_at,cert_expires_at
		 FROM devices WHERE token_hash = ? AND status = 'active'`, tokenHash,
	).Scan(&d.ID, &d.TenantID, &d.Name, &d.OS, &d.Arch, &d.Hostname, &d.AppInfoJSON, &fp, &th, &d.GrantSeq, &d.Status, &d.LastSeenAt, &d.CreatedAt, &d.ProtocolVersion, &d.DeviceSeq, &d.DispatchEnabled, &d.CertIssuedAt, &d.CertExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return d, ErrNotFound
	}
	d.CertFingerprint = fp.String
	d.TokenHash = th.String
	return d, err
}

// LoginDevice authenticates a customer/tenant username + password and binds a new device with a revocable Bearer token.
func (s *Store) LoginDevice(username, password, name, osName, arch, hostname string, appInfo AppInfo) (Device, string, string, error) {
	u := normalizeUsername(username)
	if u == "" || password == "" {
		return Device{}, "", "", fmt.Errorf("%w: 请输入账号和密码", ErrInvalid)
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = strings.TrimSpace(hostname)
	}
	if name == "" {
		name = "Mac"
	}
	if len([]rune(name)) > 64 {
		name = string([]rune(name)[:64])
	}
	now := s.now().Unix()
	appRaw, _ := json.Marshal(appInfo)

	// Verify password outside write transaction so PBKDF2 does not hold the SQLite write lock.
	// is_admin is deliberately ignored: desktop devices are always tenant-scoped.
	tenantID, tenantName, tenantStatus, _, _, err := s.LookupTenantByCredentials(u, password)
	if errors.Is(err, ErrNotFound) {
		return Device{}, "", "", fmt.Errorf("%w: 账号或密码错误", ErrForbidden)
	}
	if err != nil {
		return Device{}, "", "", err
	}
	if tenantStatus != "active" {
		return Device{}, "", "", fmt.Errorf("%w: 该账号已被暂停，请联系管理员", ErrForbidden)
	}
	if temp, err := s.tempPassword(tenantID); err != nil {
		return Device{}, "", "", err
	} else if temp {
		return Device{}, "", "", fmt.Errorf("%w: 请先在网页登录并修改临时密码", ErrForbidden)
	}

	rawToken := "accts_d_" + NewSecret()
	tokenHash := HashSHA256(rawToken)

	tx, err := s.db.Begin()
	if err != nil {
		return Device{}, "", "", err
	}
	defer tx.Rollback()

	var maxDevices int
	if err := tx.QueryRow(`SELECT name, status, max_devices FROM tenants WHERE id=?`, tenantID).
		Scan(&tenantName, &tenantStatus, &maxDevices); err != nil {
		return Device{}, "", "", err
	}
	if tenantStatus != "active" {
		return Device{}, "", "", fmt.Errorf("%w: 该账号已被暂停，请联系管理员", ErrForbidden)
	}
	var activeDevices int
	if err := tx.QueryRow(`SELECT count(*) FROM devices WHERE tenant_id=? AND status='active'`, tenantID).Scan(&activeDevices); err != nil {
		return Device{}, "", "", err
	}
	if activeDevices >= maxDevices {
		return Device{}, "", "", fmt.Errorf("%w: 已达到最大设备数上限 (%d)", ErrConflict, maxDevices)
	}

	dev := Device{
		ID:              NewID("dev"),
		TenantID:        tenantID,
		Name:            name,
		OS:              strings.TrimSpace(osName),
		Arch:            strings.TrimSpace(arch),
		Hostname:        strings.TrimSpace(hostname),
		AppInfoJSON:     string(appRaw),
		TokenHash:       tokenHash,
		Status:          "active",
		ProtocolVersion: 1,
		DispatchEnabled: true,
		LastSeenAt:      now,
		CreatedAt:       now,
	}
	if _, err := tx.Exec(
		`INSERT INTO devices(id, tenant_id, name, os, arch, hostname, app_info_json, cert_fingerprint, token_hash, grant_seq, status, last_seen_at, created_at)
		 VALUES(?,?,?,?,?,?,?,NULL,?,0,?,?,?)`,
		dev.ID, dev.TenantID, dev.Name, dev.OS, dev.Arch, dev.Hostname, dev.AppInfoJSON, dev.TokenHash, dev.Status, dev.LastSeenAt, dev.CreatedAt,
	); err != nil {
		return Device{}, "", "", err
	}
	if err := s.recordAuditTx(tx, tenantID, DeviceOwner(dev.ID), "设备账号登录", "device", dev.ID, fmt.Sprintf("%s (%s/%s)", dev.Name, dev.OS, dev.Arch), now); err != nil {
		return Device{}, "", "", err
	}
	return dev, tenantName, rawToken, tx.Commit()
}

// LogoutDevice cleanly logs out a device (freeing its device quota slot and releasing Mode A shares),
// refusing if the device still holds an active/returning Mode B lease.
func (s *Store) LogoutDevice(deviceID string) error {
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var tenantID, name, status string
	var certFP sql.NullString
	err = tx.QueryRow(`SELECT tenant_id, name, status, cert_fingerprint FROM devices WHERE id=?`, deviceID).Scan(&tenantID, &name, &status, &certFP)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if status == "revoked" {
		return nil
	}
	var openLease int
	if err := tx.QueryRow(`SELECT count(*) FROM grants WHERE device_id=? AND kind='lease' AND status IN ('active','returning')`, deviceID).Scan(&openLease); err != nil {
		return err
	}
	if openLease > 0 {
		return fmt.Errorf("%w: 当前存在未归还的独占租约，请先归还后再退出登录", ErrConflict)
	}
	if certFP.Valid && certFP.String != "" {
		if _, err := tx.Exec(
			`INSERT OR REPLACE INTO revoked_certs(fingerprint, device_id, tenant_id, reason, revoked_at) VALUES(?,?,?,?,?)`,
			certFP.String, deviceID, tenantID, "设备主动退出登录", now,
		); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE devices SET status='revoked', cert_fingerprint=NULL,cert_issued_at=0,cert_expires_at=0, token_hash=NULL, grant_seq=grant_seq+1, device_seq=device_seq+1 WHERE id=?`, deviceID); err != nil {
		return err
	}
	rows, err := tx.Query(`SELECT id, account_id FROM grants WHERE device_id=? AND status IN ('active','standby','returning')`, deviceID)
	if err != nil {
		return err
	}
	type shareRow struct{ id, accID string }
	var shares []shareRow
	for rows.Next() {
		var r shareRow
		if err := rows.Scan(&r.id, &r.accID); err != nil {
			rows.Close()
			return err
		}
		shares = append(shares, r)
	}
	rows.Close()
	var events []GrantActivityEvent
	for _, sh := range shares {
		events = append(events, GrantActivityEvent{GrantID: sh.id, TenantID: tenantID, DeviceID: deviceID, AccountID: sh.accID, Action: GrantActivityRevoked})
		if _, err := tx.Exec(`UPDATE grants SET status='revoked',return_outcome='revoked',closed_at=? WHERE id=?`, now, sh.id); err != nil {
			return err
		}
		var rem int
		if err := tx.QueryRow(`SELECT count(*) FROM grants WHERE account_id=? AND kind='share' AND status IN ('active','standby')`, sh.accID).Scan(&rem); err != nil {
			return err
		}
		if rem == 0 {
			if _, err := tx.Exec(`UPDATE accounts SET mode=?, updated_at=? WHERE id=? AND mode=?`, ModeIdle, now, sh.accID, ModeShared); err != nil {
				return err
			}
		}
	}
	if err := s.recordAuditTx(tx, tenantID, DeviceOwner(deviceID), "设备退出登录", "device", deviceID, name, now); err != nil {
		return err
	}
	return s.commitTx(tx, events...)
}

// IsGrantClosedForDevice reports whether a lease grant already completed return/expiry on this device.
func (s *Store) IsGrantClosedForDevice(grantID, accountID, deviceID string) (bool, error) {
	var closed bool
	err := s.db.QueryRow(
		`SELECT EXISTS(SELECT 1 FROM grants WHERE id=? AND account_id=? AND device_id=? AND kind='lease' AND status IN ('revoked','expired'))`,
		grantID, accountID, deviceID,
	).Scan(&closed)
	return closed, err
}

// RevokeDevice permanently revokes a device, clears its cert fingerprint, and handles active grants.
// If the device held a Mode B lease, that account transitions to lease_lost (requiring admin relogin/revoke).
// If the device held a Mode A share and it was the last share, that account returns to idle.
func (s *Store) RevokeDevice(deviceID, scopeTenantID, reason, actor string) (revokedAccountIDs []string, err error) {
	now := s.now().Unix()
	if strings.TrimSpace(reason) == "" {
		reason = "管理员吊销设备"
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var tenantID, name, status string
	var certFP sql.NullString
	err = tx.QueryRow(`SELECT tenant_id, name, status, cert_fingerprint FROM devices WHERE id=?`, deviceID).Scan(&tenantID, &name, &status, &certFP)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if scopeTenantID != "" && scopeTenantID != tenantID {
		return nil, ErrForbidden
	}
	if status == "revoked" {
		return nil, fmt.Errorf("%w: 设备已被吊销", ErrConflict)
	}

	if certFP.Valid && certFP.String != "" {
		if _, err := tx.Exec(
			`INSERT OR REPLACE INTO revoked_certs(fingerprint, device_id, tenant_id, reason, revoked_at) VALUES(?,?,?,?,?)`,
			certFP.String, deviceID, tenantID, truncateErr(reason), now,
		); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(`UPDATE devices SET status='revoked', cert_fingerprint=NULL,cert_issued_at=0,cert_expires_at=0, token_hash=NULL, grant_seq=grant_seq+1, device_seq=device_seq+1 WHERE id=?`, deviceID); err != nil {
		return nil, err
	}

	rows, err := tx.Query(`SELECT id, account_id, kind FROM grants WHERE device_id=? AND status IN ('active','standby','returning')`, deviceID)
	if err != nil {
		return nil, err
	}
	type gRow struct{ id, accID, kind string }
	var affected []gRow
	for rows.Next() {
		var r gRow
		if err := rows.Scan(&r.id, &r.accID, &r.kind); err != nil {
			rows.Close()
			return nil, err
		}
		affected = append(affected, r)
	}
	rows.Close()

	var events []GrantActivityEvent
	for _, g := range affected {
		revokedAccountIDs = append(revokedAccountIDs, g.accID)
		events = append(events, GrantActivityEvent{GrantID: g.id, TenantID: tenantID, DeviceID: deviceID, AccountID: g.accID, Action: GrantActivityRevoked})
		if _, err := tx.Exec(`UPDATE grants SET status='revoked',return_outcome='revoked',closed_at=? WHERE id=?`, now, g.id); err != nil {
			return nil, err
		}
		if g.kind == GrantLease {
			// Device was revoked while holding the real RT: mark account lease_lost until admin re-logins.
			if _, err := tx.Exec(
				`UPDATE accounts SET mode=?, refresh_owner=?, last_error=?, updated_at=? WHERE id=? AND refresh_owner=?`,
				ModeLeaseLost, RefreshOwnerNone, "租约设备已吊销，请重新登录以吊销旧凭据", now, g.accID, DeviceOwner(deviceID),
			); err != nil {
				return nil, err
			}
			var gen int64
			_ = tx.QueryRow(`SELECT generation FROM accounts WHERE id=?`, g.accID).Scan(&gen)
			if err := s.recordTokenEventTx(tx, g.accID, gen, actor, "revoke", "设备吊销触发租约失联: "+name, now); err != nil {
				return nil, err
			}
		} else {
			// Mode A share: if no more active or standby shares remain, return account to idle.
			var rem int
			if err := tx.QueryRow(`SELECT count(*) FROM grants WHERE account_id=? AND kind='share' AND status IN ('active','standby')`, g.accID).Scan(&rem); err != nil {
				return nil, err
			}
			if rem == 0 {
				if _, err := tx.Exec(`UPDATE accounts SET mode=?, updated_at=? WHERE id=? AND mode=?`, ModeIdle, now, g.accID, ModeShared); err != nil {
					return nil, err
				}
			}
		}
	}

	if err := s.recordAuditTx(tx, tenantID, actor, "吊销设备", "device", deviceID, fmt.Sprintf("%s: %s", name, truncateErr(reason)), now); err != nil {
		return nil, err
	}
	return revokedAccountIDs, s.commitTx(tx, events...)
}

// --- Grants & Leases ---

// ValidateGrantPreconditions validates a custom-duration grant; see ValidateGrantPreconditionsTerm.
func (s *Store) ValidateGrantPreconditions(accountID, deviceID, kind, scopeTenantID string, minutes int) (tenantID string, acc Account, err error) {
	return s.ValidateGrantPreconditionsTerm(accountID, deviceID, kind, scopeTenantID, GrantTerm{Minutes: minutes})
}

// ValidateGrantPreconditionsTerm validates tenant, device, pool, and account constraints before creating a grant.
// For Mode B leases, callers run this BEFORE performing the mandatory pre-lease token refresh so we fail fast.
func (s *Store) ValidateGrantPreconditionsTerm(accountID, deviceID, kind, scopeTenantID string, term GrantTerm) (tenantID string, acc Account, err error) {
	if kind != GrantShare && kind != GrantLease {
		return "", acc, fmt.Errorf("%w: 无效的授权模式 (仅支持 share 或 lease)", ErrInvalid)
	}
	if err := term.validate(); err != nil {
		return "", acc, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return "", acc, err
	}
	defer tx.Rollback()
	now := s.now().Unix()

	var devStatus string
	err = tx.QueryRow(`SELECT tenant_id, status FROM devices WHERE id=?`, deviceID).Scan(&tenantID, &devStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return "", acc, fmt.Errorf("%w: 设备不存在", ErrNotFound)
	}
	if err != nil {
		return "", acc, err
	}
	if scopeTenantID != "" && scopeTenantID != tenantID {
		return "", acc, ErrForbidden
	}
	if devStatus != "active" {
		return "", acc, fmt.Errorf("%w: 设备已被吊销", ErrConflict)
	}

	// Tenant admins may only assign accounts from their tenant's unexpired pools.
	if _, _, err := resolveGrantTermTx(tx, tenantID, accountID, scopeTenantID, term, now); err != nil {
		return "", acc, err
	}
	if err := budgetCheckQ(tx, tenantID, accountID, kind, now); err != nil {
		return "", acc, err
	}

	var dupOpen int
	if err := tx.QueryRow(`SELECT count(*) FROM grants WHERE device_id=? AND account_id=? AND status IN ('active','standby','returning')`, deviceID, accountID).Scan(&dupOpen); err != nil {
		return "", acc, err
	}
	if dupOpen > 0 {
		return "", acc, conflict("occupied", "该设备已分配此账号")
	}

	if kind == GrantLease {
		var devLeaseBusy int
		if err := tx.QueryRow(`SELECT count(*) FROM grants WHERE device_id=? AND kind='lease' AND status IN ('active','returning')`, deviceID).Scan(&devLeaseBusy); err != nil {
			return "", acc, err
		}
		if devLeaseBusy > 0 {
			return "", acc, conflict("occupied", "该设备已有独占租约，请先归还后再分配")
		}
	}

	acc, err = getAccount(tx, accountID)
	if err != nil {
		return "", acc, err
	}
	if acc.RefreshOwner != RefreshOwnerServer {
		return "", acc, conflict("occupied", "账号当前刷新权不在服务端")
	}
	h, err := getAccountHealth(tx, accountID)
	if err != nil {
		return "", acc, err
	}
	if err := checkGrantHealth(h.Status); err != nil {
		return "", acc, err
	}

	if kind == GrantShare {
		if acc.DispatchMode != GrantShare {
			return "", acc, conflict("mode_mismatch", "该账号未配置为 A 模式（共享），不可发放共享授权")
		}
		if acc.Mode != ModeIdle && acc.Mode != ModeShared {
			return "", acc, conflict("occupied", fmt.Sprintf("账号当前状态 (%s) 不可发放 A 模式共享授权", acc.Mode))
		}
	} else {
		if acc.DispatchMode != GrantLease {
			return "", acc, conflict("mode_mismatch", "该账号未配置为 B 模式（独占），不可发放独占租约")
		}
		if acc.Mode != ModeIdle {
			return "", acc, conflict("occupied", fmt.Sprintf("B 模式独占租约要求账号处于空闲状态 (当前: %s)", acc.Mode))
		}
		if !acc.HasRefreshToken {
			return "", acc, fmt.Errorf("%w: 该账号不含 refresh_token，无法发放独占租约", ErrConflict)
		}
		var curAccGrants int
		if err := tx.QueryRow(`SELECT count(*) FROM grants WHERE account_id=? AND status IN ('active','standby','returning')`, accountID).Scan(&curAccGrants); err != nil {
			return "", acc, err
		}
		if curAccGrants > 0 {
			return "", acc, conflict("occupied", "账号存在其他活跃或待命授权，与独占租约互斥")
		}
	}
	return tenantID, acc, nil
}

// RenewDeviceCert atomically rotates an active device's pinned certificate fingerprint
// and retires the previous fingerprint into revoked_certs.
func (s *Store) RenewDeviceCert(deviceID, oldFP, newFP string) error {
	newFP = strings.TrimSpace(newFP)
	if newFP == "" || newFP == oldFP {
		return fmt.Errorf("%w: 新设备证书指纹无效或与当前证书相同", ErrInvalid)
	}
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var tenantID, name string
	err = tx.QueryRow(`SELECT tenant_id, name FROM devices WHERE id=? AND cert_fingerprint=? AND status='active'`, deviceID, oldFP).Scan(&tenantID, &name)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	var usedOrRevoked bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM revoked_certs WHERE fingerprint=?) OR EXISTS(SELECT 1 FROM devices WHERE cert_fingerprint=?)`, newFP, newFP).Scan(&usedOrRevoked); err != nil {
		return err
	}
	if usedOrRevoked {
		return fmt.Errorf("%w: 新证书指纹已被使用或已吊销", ErrConflict)
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO revoked_certs(fingerprint, device_id, tenant_id, reason, revoked_at) VALUES(?,?,?,?,?)`,
		oldFP, deviceID, tenantID, "证书续期轮换", now); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE devices SET cert_fingerprint=?,cert_issued_at=0,cert_expires_at=0 WHERE id=?`, newFP, deviceID); err != nil {
		return err
	}
	if err := s.recordAuditTx(tx, tenantID, DeviceOwner(deviceID), "轮换设备证书", "device", deviceID, name, now); err != nil {
		return err
	}
	return tx.Commit()
}

// CreateShareGrant creates a custom-duration Mode A grant; see CreateShareGrantTerm.
func (s *Store) CreateShareGrant(accountID, deviceID, scopeTenantID string, minutes int, actor string) (Grant, Account, error) {
	return s.CreateShareGrantTerm(accountID, deviceID, scopeTenantID, GrantTerm{Minutes: minutes}, actor)
}

// CreateShareGrantTerm atomically creates a Mode A (share) grant and sets account mode='shared'.
func (s *Store) CreateShareGrantTerm(accountID, deviceID, scopeTenantID string, term GrantTerm, actor string) (Grant, Account, error) {
	if err := term.validate(); err != nil {
		return Grant{}, Account{}, err
	}
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return Grant{}, Account{}, err
	}
	defer tx.Rollback()
	if err := term.checkDispatch(tx, deviceID); err != nil {
		return Grant{}, Account{}, err
	}

	// Verify ALL invariants inside the immediate write transaction (eliminates TOCTOU).
	var tenantID, devName, devStatus string
	err = tx.QueryRow(`SELECT tenant_id, name, status FROM devices WHERE id=?`, deviceID).Scan(&tenantID, &devName, &devStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return Grant{}, Account{}, fmt.Errorf("%w: 设备不存在", ErrNotFound)
	}
	if err != nil {
		return Grant{}, Account{}, err
	}
	if scopeTenantID != "" && scopeTenantID != tenantID {
		return Grant{}, Account{}, ErrForbidden
	}
	if devStatus != "active" {
		return Grant{}, Account{}, fmt.Errorf("%w: 设备已吊销", ErrConflict)
	}

	viaPool, endsAt, err := resolveGrantTermTx(tx, tenantID, accountID, scopeTenantID, term, now)
	if err != nil {
		return Grant{}, Account{}, err
	}
	if err := budgetCheckQ(tx, tenantID, accountID, GrantShare, now); err != nil {
		return Grant{}, Account{}, err
	}

	var dupOpen int
	if err := tx.QueryRow(`SELECT count(*) FROM grants WHERE device_id=? AND account_id=? AND status IN ('active','standby','returning')`, deviceID, accountID).Scan(&dupOpen); err != nil {
		return Grant{}, Account{}, err
	}
	if dupOpen > 0 {
		return Grant{}, Account{}, conflict("occupied", "该设备已分配此账号")
	}

	var devBusy int
	if err := tx.QueryRow(`SELECT count(*) FROM grants WHERE device_id=? AND status IN ('active','returning')`, deviceID).Scan(&devBusy); err != nil {
		return Grant{}, Account{}, err
	}
	grantStatus := GrantStatusActive
	if devBusy > 0 {
		grantStatus = GrantStatusStandby
	}

	var mode, dispatchMode, owner, accLabel, health string
	var gen int64
	err = tx.QueryRow(`SELECT mode, dispatch_mode, refresh_owner, label, generation, health_status FROM accounts WHERE deleted_at=0 AND exclusive_id IS NULL AND id=?`, accountID).
		Scan(&mode, &dispatchMode, &owner, &accLabel, &gen, &health)
	if errors.Is(err, sql.ErrNoRows) {
		return Grant{}, Account{}, deletedOrMissing(tx, accountID)
	}
	if err != nil {
		return Grant{}, Account{}, err
	}
	if err := checkGrantHealth(health); err != nil {
		return Grant{}, Account{}, err
	}
	if dispatchMode != GrantShare {
		return Grant{}, Account{}, conflict("mode_mismatch", "该账号未配置为 A 模式（共享），不可发放共享授权")
	}
	if owner != RefreshOwnerServer || (mode != ModeIdle && mode != ModeShared) {
		return Grant{}, Account{}, conflict("occupied", "账号状态已变更，无法发放共享授权")
	}

	g := Grant{
		ID:               NewID("grt"),
		TenantID:         tenantID,
		AccountID:        accountID,
		DeviceID:         deviceID,
		Kind:             GrantShare,
		Status:           grantStatus,
		StartsAt:         now,
		EndsAt:           endsAt,
		CreatedAt:        now,
		ViaPool:          viaPool,
		FollowPoolExpiry: term.FollowPoolExpiry,
	}
	if err := insertGrantTx(tx, g); err != nil {
		return Grant{}, Account{}, err
	}
	if _, err := tx.Exec(`UPDATE accounts SET mode=?, updated_at=? WHERE id=?`, ModeShared, now, accountID); err != nil {
		return Grant{}, Account{}, err
	}
	if err := tx.QueryRow(`UPDATE devices SET grant_seq = grant_seq + 1, device_seq=device_seq+1, excluded_account_id=CASE WHEN excluded_account_id=? THEN '' ELSE excluded_account_id END WHERE id=? RETURNING device_seq`, g.AccountID, deviceID).Scan(&g.DeviceSeq); err != nil {
		return Grant{}, Account{}, err
	}
	if err := s.recordTokenEventTx(tx, accountID, gen, actor, "push", fmt.Sprintf("发放 A 模式共享给 %s (%s)", devName, term.label()), now); err != nil {
		return Grant{}, Account{}, err
	}
	if err := s.recordAuditTx(tx, tenantID, actor, "发放共享授权", "grant", g.ID, fmt.Sprintf("%s -> %s (%s)", accLabel, devName, term.label()), now); err != nil {
		return Grant{}, Account{}, err
	}
	acc, err := getAccount(tx, accountID)
	if err != nil {
		return Grant{}, Account{}, err
	}
	action := GrantActivityActivated
	if g.Status == GrantStatusStandby {
		action = GrantActivityStandby
	}
	if err := s.commitTx(tx, grantEvent(g, action)); err != nil {
		return Grant{}, Account{}, err
	}
	return g, acc, nil
}

// CreateLeaseGrant creates a custom-duration Mode B lease; see CreateLeaseGrantTerm.
func (s *Store) CreateLeaseGrant(accountID, deviceID, scopeTenantID string, minutes int, expectedGen int64, freshBundle vault.TokenBundle, atExpiresAt int64, actor string) (Grant, Account, error) {
	return s.CreateLeaseGrantTerm(accountID, deviceID, scopeTenantID, GrantTerm{Minutes: minutes}, expectedGen, freshBundle, atExpiresAt, actor)
}

// CreateLeaseGrantTerm atomically commits the pre-rotated token bundle, transfers refresh_owner
// from server to device:<id>, transitions mode IDLE -> LEASED, and creates the lease grant.
func (s *Store) CreateLeaseGrantTerm(accountID, deviceID, scopeTenantID string, term GrantTerm, expectedGen int64, freshBundle vault.TokenBundle, atExpiresAt int64, actor string) (Grant, Account, error) {
	if err := term.validate(); err != nil {
		return Grant{}, Account{}, err
	}
	if !freshBundle.HasRefreshToken() {
		return Grant{}, Account{}, fmt.Errorf("%w: 独占租约需要有效的 refresh_token", ErrConflict)
	}
	now := s.now().Unix()
	sealed, err := s.vault.Encrypt(accountID, freshBundle)
	if err != nil {
		return Grant{}, Account{}, err
	}

	tx, err := s.db.Begin()
	if err != nil {
		return Grant{}, Account{}, err
	}
	defer tx.Rollback()
	if err := term.checkDispatch(tx, deviceID); err != nil {
		return Grant{}, Account{}, err
	}

	var tenantID, devName, devStatus string
	err = tx.QueryRow(`SELECT tenant_id, name, status FROM devices WHERE id=?`, deviceID).Scan(&tenantID, &devName, &devStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return Grant{}, Account{}, fmt.Errorf("%w: 设备不存在", ErrNotFound)
	}
	if err != nil {
		return Grant{}, Account{}, err
	}
	if devStatus != "active" || (scopeTenantID != "" && scopeTenantID != tenantID) {
		return Grant{}, Account{}, ErrForbidden
	}

	// Re-verify tenant status and pool entitlement inside the immediate write tx.
	viaPool, endsAt, err := resolveGrantTermTx(tx, tenantID, accountID, scopeTenantID, term, now)
	if err != nil {
		return Grant{}, Account{}, err
	}

	var devLeaseBusy int
	if err := tx.QueryRow(`SELECT count(*) FROM grants WHERE device_id=? AND kind='lease' AND status IN ('active','returning')`, deviceID).Scan(&devLeaseBusy); err != nil {
		return Grant{}, Account{}, err
	}
	if devLeaseBusy > 0 {
		return Grant{}, Account{}, conflict("occupied", "设备已有独占租约，请先归还后再分配")
	}

	var accLabel, currentFP, dispatchMode, health string
	err = tx.QueryRow(`SELECT label, rt_fingerprint, dispatch_mode, health_status FROM accounts WHERE deleted_at=0 AND exclusive_id IS NULL AND id=?`, accountID).Scan(&accLabel, &currentFP, &dispatchMode, &health)
	if errors.Is(err, sql.ErrNoRows) {
		return Grant{}, Account{}, deletedOrMissing(tx, accountID)
	}
	if err != nil {
		return Grant{}, Account{}, err
	}
	if err := checkGrantHealth(health); err != nil {
		return Grant{}, Account{}, err
	}
	if dispatchMode != GrantLease {
		return Grant{}, Account{}, conflict("mode_mismatch", "该账号未配置为 B 模式（独占），不可发放独占租约")
	}
	var accBusy int
	if err := tx.QueryRow(`SELECT count(*) FROM grants WHERE account_id=? AND status IN ('active','standby','returning')`, accountID).Scan(&accBusy); err != nil {
		return Grant{}, Account{}, err
	}
	if accBusy > 0 {
		return Grant{}, Account{}, conflict("occupied", "账号已有其他授权")
	}
	// If the device currently has an active Mode A share grant, demote it to standby
	// so the newly issued Mode B lease becomes the sole active grant on the device.
	var demotedShareID, demotedAccountID string
	_ = tx.QueryRow(`SELECT id, account_id FROM grants WHERE device_id=? AND kind='share' AND status='active' LIMIT 1`, deviceID).Scan(&demotedShareID, &demotedAccountID)
	if demotedShareID != "" {
		if _, err := tx.Exec(`UPDATE grants SET status='standby' WHERE id=?`, demotedShareID); err != nil {
			return Grant{}, Account{}, err
		}
	}

	// A preceding CommitServerRefresh has already counted this rotation.
	// Direct callers supplying a newly rotated bundle still advance once.
	fp := s.rtFingerprint(freshBundle)
	nextGen := expectedGen
	if currentFP != fp {
		nextGen++
	}
	newOwner := DeviceOwner(deviceID)
	res, err := tx.Exec(
		`UPDATE accounts
		 SET mode=?, refresh_owner=?, generation=?, enc_tokens=?, rt_fingerprint=?, has_refresh_token=1,
		     at_expires_at=?, last_refresh_at=?, last_error='', updated_at=?
		 WHERE id=? AND mode=? AND refresh_owner=? AND generation=?`,
		ModeLeased, newOwner, nextGen, sealed, fp, atExpiresAt, now, now,
		accountID, ModeIdle, RefreshOwnerServer, expectedGen,
	)
	if err := requireOne(res, err); err != nil {
		return Grant{}, Account{}, err
	}

	g := Grant{
		ID:               NewID("grt"),
		TenantID:         tenantID,
		AccountID:        accountID,
		DeviceID:         deviceID,
		Kind:             GrantLease,
		Status:           GrantStatusActive,
		DemotedGrantID:   demotedShareID,
		StartsAt:         now,
		EndsAt:           endsAt,
		CreatedAt:        now,
		ViaPool:          viaPool,
		FollowPoolExpiry: term.FollowPoolExpiry,
	}
	if err := insertGrantTx(tx, g); err != nil {
		return Grant{}, Account{}, err
	}
	if err := tx.QueryRow(`UPDATE devices SET grant_seq = grant_seq + 1, device_seq=device_seq+1, excluded_account_id=CASE WHEN excluded_account_id=? THEN '' ELSE excluded_account_id END WHERE id=? RETURNING device_seq`, g.AccountID, deviceID).Scan(&g.DeviceSeq); err != nil {
		return Grant{}, Account{}, err
	}
	if err := s.recordTokenEventTx(tx, accountID, nextGen, newOwner, "lease_start", fmt.Sprintf("强刷并转交刷新权给 %s (%s)", devName, term.label()), now); err != nil {
		return Grant{}, Account{}, err
	}
	if err := s.recordAuditTx(tx, tenantID, actor, "发放独占租约", "grant", g.ID, fmt.Sprintf("%s -> %s (%s)", accLabel, devName, term.label()), now); err != nil {
		return Grant{}, Account{}, err
	}
	acc, err := getAccount(tx, accountID)
	if err != nil {
		return Grant{}, Account{}, err
	}
	var events []GrantActivityEvent
	if demotedShareID != "" {
		events = append(events, GrantActivityEvent{GrantID: demotedShareID, TenantID: tenantID, DeviceID: deviceID, AccountID: demotedAccountID, Action: GrantActivityStandby})
	}
	if err := s.commitTx(tx, append(events, grantEvent(g, GrantActivityActivated))...); err != nil {
		return Grant{}, Account{}, err
	}
	return g, acc, nil
}

func insertGrantTx(tx *sql.Tx, g Grant) error {
	_, err := tx.Exec(
		`INSERT INTO grants(id, tenant_id, account_id, device_id, kind, status, starts_at, ends_at, last_ack_generation, return_uploaded_gen, last_push_at, via_pool, follow_pool_expiry, created_at)
		 VALUES(?,?,?,?,?,?,?,?,0,0,0,?,?,?)`,
		g.ID, g.TenantID, g.AccountID, g.DeviceID, g.Kind, g.Status, g.StartsAt, g.EndsAt, boolToInt(g.ViaPool), boolToInt(g.FollowPoolExpiry), g.CreatedAt,
	)
	return err
}

// Grant creation, rotation and selection require an active pool user.
func requireActiveTenantTx(q queryRower, tenantID string) error {
	var status, kind string
	if err := q.QueryRow(`SELECT status,user_kind FROM tenants WHERE id=?`, tenantID).Scan(&status, &kind); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	if status != "active" {
		return fmt.Errorf("%w: 租户已暂停", ErrForbidden)
	}
	if kind == UserKindExclusive {
		return fmt.Errorf("%w: 独享用户不能使用旧设备授权", ErrConflict)
	}
	return nil
}

// LatestRevokedGrantID scopes asynchronous cleanup to a closed grant. Skip
// the wipe if the device has already picked up another authorization.
func (s *Store) LatestRevokedGrantID(accountID, deviceID string) (string, error) {
	var id string
	err := s.db.QueryRow(`SELECT id FROM grants WHERE account_id=? AND device_id=? AND status='revoked'
		AND NOT EXISTS (SELECT 1 FROM grants WHERE device_id=? AND status IN ('active','returning'))
		ORDER BY rowid DESC LIMIT 1`, accountID, deviceID, deviceID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// GetActiveGrantForDevice also includes expired or suspended grants awaiting return.
func (s *Store) GetActiveGrantForDevice(deviceID string) (*Grant, error) {
	g, _, err := s.CheckActiveGrantValid(deviceID)
	return g, err
}

// CheckActiveGrantValid reads the grant and its live device/tenant eligibility
// in a single statement. Invalid grants can still receive return commands.
func (s *Store) CheckActiveGrantValid(deviceID string) (*Grant, bool, error) {
	var g Grant
	var valid bool
	now := s.now().Unix()
	err := s.db.QueryRow(
		`SELECT g.id, g.tenant_id, g.account_id, g.device_id, g.kind, g.status, d.device_seq, g.starts_at, g.ends_at,
		        g.last_ack_generation, g.last_push_at, g.created_at, g.via_pool, g.follow_pool_expiry,
		        (`+grantLiveSQL+` AND t.status='active' AND d.status='active' AND `+exclusiveOwnedSQL+`)
		 FROM grants g JOIN tenants t ON t.id=g.tenant_id JOIN devices d ON d.id=g.device_id AND d.tenant_id=t.id
		 WHERE g.device_id=? AND g.status IN ('active','returning')`, now, now, deviceID,
	).Scan(&g.ID, &g.TenantID, &g.AccountID, &g.DeviceID, &g.Kind, &g.Status, &g.DeviceSeq, &g.StartsAt, &g.EndsAt, &g.LastAckGeneration, &g.LastPushAt, &g.CreatedAt, &g.ViaPool, &g.FollowPoolExpiry, &valid)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return &g, valid, nil
}

// ListActiveShareGrantsForAccount returns all active Mode A grants for an account.
func (s *Store) ListActiveShareGrantsForAccount(accountID string) ([]Grant, error) {
	rows, err := s.db.Query(
		`SELECT g.id, g.tenant_id, g.account_id, g.device_id, g.kind, g.status, d.device_seq, g.starts_at, g.ends_at, g.last_ack_generation, g.last_push_at, g.created_at
		 FROM grants g JOIN devices d ON d.id = g.device_id
		 WHERE g.account_id=? AND g.kind='share' AND g.status='active'`, accountID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Grant
	for rows.Next() {
		var g Grant
		if err := rows.Scan(&g.ID, &g.TenantID, &g.AccountID, &g.DeviceID, &g.Kind, &g.Status, &g.DeviceSeq, &g.StartsAt, &g.EndsAt, &g.LastAckGeneration, &g.LastPushAt, &g.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// ReleaseGrant releases a Mode A grant immediately or initiates/forces Mode B lease return.
// Returns final status ("revoked" | "returning" | "lease_lost"), grant info, and deviceID to notify.
func (s *Store) ReleaseGrant(grantID, scopeTenantID string, force bool, actor string) (status string, g Grant, err error) {
	return s.releaseGrant(grantID, scopeTenantID, force, actor, "", "")
}

// ReleaseForTarget refuses a stale reconciliation, e.g. when the intended
// target was deleted while a check was in progress.
func (s *Store) ReleaseForTarget(grantID, tenantID, target, actor string) (string, Grant, error) {
	if target == "" || tenantID == "" {
		return "", Grant{}, ErrInvalid
	}
	return s.releaseGrant(grantID, tenantID, false, actor, target, "")
}

// ReleaseGrantExpected performs ReleaseGrant while atomically verifying that the
// grant still has expectedStatus (when non-empty) inside the write transaction.
func (s *Store) ReleaseGrantExpected(grantID, scopeTenantID string, force bool, expectedStatus, actor string) (status string, g Grant, err error) {
	return s.releaseGrant(grantID, scopeTenantID, force, actor, "", expectedStatus)
}

func (s *Store) releaseGrant(grantID, scopeTenantID string, force bool, actor, target, expectedStatus string) (status string, g Grant, err error) {
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return "", g, err
	}
	defer tx.Rollback()

	err = tx.QueryRow(
		`SELECT id, tenant_id, account_id, device_id, kind, status, starts_at, ends_at, last_ack_generation, last_push_at, created_at
		 FROM grants WHERE id=?`, grantID,
	).Scan(&g.ID, &g.TenantID, &g.AccountID, &g.DeviceID, &g.Kind, &g.Status, &g.StartsAt, &g.EndsAt, &g.LastAckGeneration, &g.LastPushAt, &g.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", g, ErrNotFound
	}
	if err != nil {
		return "", g, err
	}
	if scopeTenantID != "" && scopeTenantID != g.TenantID {
		return "", g, ErrForbidden
	}
	if target != "" {
		t, err := scanTenantAccess(tx.QueryRow(`SELECT `+tenantAccessCols+` FROM tenants WHERE id=?`, g.TenantID))
		if err != nil {
			return "", g, err
		}
		if t.TargetAccountID() != target {
			return "", g, ErrCurrentChanged
		}
	}
	if IsExclusiveID(g.AccountID) && actor != DeviceOwner(g.DeviceID) {
		return "", g, fmt.Errorf("%w: 请通过独享账号管理调整授权", ErrConflict)
	}
	if g.Status != GrantStatusActive && g.Status != GrantStatusStandby && g.Status != GrantStatusReturning {
		return "", g, fmt.Errorf("%w: 授权已结束", ErrConflict)
	}
	if expectedStatus != "" && g.Status != expectedStatus {
		return "", g, conflict("grant_status_changed", "授权状态已变化，请刷新后重新确认")
	}
	g.PreviousStatus = g.Status

	var accLabel, devName string
	var gen int64
	_ = tx.QueryRow(`SELECT label, generation FROM accounts WHERE id=?`, g.AccountID).Scan(&accLabel, &gen)
	_ = tx.QueryRow(`SELECT name FROM devices WHERE id=?`, g.DeviceID).Scan(&devName)

	if g.Kind == GrantShare {
		if actor == DeviceOwner(g.DeviceID) {
			if _, err := tx.Exec(`UPDATE devices SET excluded_account_id=? WHERE id=?`, g.AccountID, g.DeviceID); err != nil {
				return "", g, err
			}
		}
		if _, err := tx.Exec(`UPDATE grants SET status='revoked',return_outcome='revoked',closed_at=? WHERE id=?`, now, g.ID); err != nil {
			return "", g, err
		}
		if err := bumpDevice(tx, g.DeviceID); err != nil {
			return "", g, err
		}
		var rem int
		if err := tx.QueryRow(`SELECT count(*) FROM grants WHERE account_id=? AND kind='share' AND status IN ('active','standby')`, g.AccountID).Scan(&rem); err != nil {
			return "", g, err
		}
		if rem == 0 {
			if _, err := tx.Exec(`UPDATE accounts SET mode=?, updated_at=? WHERE id=? AND mode=?`, ModeIdle, now, g.AccountID, ModeShared); err != nil {
				return "", g, err
			}
		}
		// An exclusive carrier has no credential history. The audit record suffices.
		if !IsExclusiveID(g.AccountID) {
			kind, detail := "wipe", "撤销 A 模式共享并请求清除"
			if g.Status == GrantStatusStandby {
				kind, detail = "revoke_standby", "撤销待命共享授权"
			}
			if err := s.recordTokenEventTx(tx, g.AccountID, gen, actor, kind, detail+": "+devName, now); err != nil {
				return "", g, err
			}
		}
		if err := s.recordAuditTx(tx, g.TenantID, actor, "收回共享授权", "grant", g.ID, fmt.Sprintf("%s · %s", accLabel, devName), now); err != nil {
			return "", g, err
		}
		g.Status = GrantStatusRevoked
		return GrantStatusRevoked, g, s.commitTx(tx, grantEvent(g, GrantActivityRevoked))
	}

	// Mode B lease:
	if force {
		if _, err := tx.Exec(`UPDATE grants SET status='revoked',return_outcome='revoked',closed_at=? WHERE id=?`, now, g.ID); err != nil {
			return "", g, err
		}
		if err := bumpDevice(tx, g.DeviceID); err != nil {
			return "", g, err
		}
		if _, err := tx.Exec(
			`UPDATE accounts SET mode=?, refresh_owner=?, last_error=?, updated_at=? WHERE id=?`,
			ModeLeaseLost, RefreshOwnerNone, "租约被强制收回，请重新登录以作废旧 RT", now, g.AccountID,
		); err != nil {
			return "", g, err
		}
		if err := s.recordTokenEventTx(tx, g.AccountID, gen, actor, "revoke", "强制收回独占租约 (标记 lease_lost): "+devName, now); err != nil {
			return "", g, err
		}
		if err := s.recordAuditTx(tx, g.TenantID, actor, "强制收回租约", "grant", g.ID, fmt.Sprintf("%s · %s", accLabel, devName), now); err != nil {
			return "", g, err
		}
		g.Status = GrantStatusRevoked
		return ModeLeaseLost, g, s.commitTx(tx, grantEvent(g, GrantActivityRevoked))
	}

	if g.Status == GrantStatusReturning {
		return g.Status, g, tx.Commit()
	}
	if err := bumpDevice(tx, g.DeviceID); err != nil {
		return "", g, err
	}
	// Graceful lease return: wait for device to upload latest RT & wipe local auth.json.
	if _, err := tx.Exec(`UPDATE grants SET status='returning' WHERE id=?`, g.ID); err != nil {
		return "", g, err
	}
	if err := s.recordAuditTx(tx, g.TenantID, actor, "发起租约归还", "grant", g.ID, fmt.Sprintf("%s · %s", accLabel, devName), now); err != nil {
		return "", g, err
	}
	g.Status = GrantStatusReturning
	return GrantStatusReturning, g, tx.Commit()
}

// RotateShareGrant atomically swaps an active Mode A share grant to another healthy account
// inside a single immediate transaction, rolling back cleanly on any validation or capacity
// error (never mutating Mode B leases). The replacement inherits the pool binding: a
// follow-pool grant tracks the target's pool expiry, otherwise the original ends_at is
// preserved and capped by the target's pool expiry.
func (s *Store) RotateShareGrant(grantID, targetAccountID, scopeTenantID, actor string) (newGrant Grant, newAcc Account, err error) {
	return s.RotateShareGrantExpected(grantID, targetAccountID, scopeTenantID, "", actor)
}

func (s *Store) RotateShareGrantExpected(grantID, targetAccountID, scopeTenantID, expectedStatus, actor string) (newGrant Grant, newAcc Account, err error) {
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return newGrant, newAcc, err
	}
	defer tx.Rollback()

	var old Grant
	err = tx.QueryRow(
		`SELECT id, tenant_id, account_id, device_id, kind, status, starts_at, ends_at, last_ack_generation, last_push_at, created_at, via_pool, follow_pool_expiry
		 FROM grants WHERE id=?`, grantID,
	).Scan(&old.ID, &old.TenantID, &old.AccountID, &old.DeviceID, &old.Kind, &old.Status, &old.StartsAt, &old.EndsAt, &old.LastAckGeneration, &old.LastPushAt, &old.CreatedAt, &old.ViaPool, &old.FollowPoolExpiry)
	if errors.Is(err, sql.ErrNoRows) {
		return newGrant, newAcc, ErrNotFound
	}
	if err != nil {
		return newGrant, newAcc, err
	}
	if scopeTenantID != "" && scopeTenantID != old.TenantID {
		return newGrant, newAcc, ErrForbidden
	}
	if old.Kind != GrantShare || IsExclusiveID(old.AccountID) {
		return newGrant, newAcc, fmt.Errorf("%w: 仅 A 模式共享授权支持一键换号", ErrConflict)
	}
	if expectedStatus != "" && old.Status != expectedStatus {
		return Grant{Status: old.Status}, newAcc, conflict("grant_status_changed", "授权状态已变化，请刷新后重新确认")
	}
	live, err := grantStillLiveTx(tx, old, now)
	if err != nil {
		return newGrant, newAcc, err
	}
	if (old.Status != GrantStatusActive && old.Status != GrantStatusStandby) || !live {
		return newGrant, newAcc, fmt.Errorf("%w: 原授权已失效或已过期", ErrConflict)
	}
	if err := requireActiveTenantTx(tx, old.TenantID); err != nil {
		return newGrant, newAcc, err
	}

	var devName, devStatus string
	if err := tx.QueryRow(`SELECT name, status FROM devices WHERE id=?`, old.DeviceID).Scan(&devName, &devStatus); err != nil {
		return newGrant, newAcc, err
	}
	if devStatus != "active" {
		return newGrant, newAcc, fmt.Errorf("%w: 设备已吊销", ErrConflict)
	}

	target := strings.TrimSpace(targetAccountID)
	if target == "" {
		target, err = findAlternativeShareAccountTx(tx, old.TenantID, old.AccountID, old.DeviceID, now)
		if err != nil {
			return newGrant, newAcc, err
		}
	} else {
		if target == old.AccountID {
			return newGrant, newAcc, fmt.Errorf("%w: 目标账号与当前账号相同", ErrInvalid)
		}
		var dupTarget int
		if err := tx.QueryRow(`SELECT count(*) FROM grants WHERE device_id=? AND account_id=? AND status IN ('active','standby','returning')`, old.DeviceID, target).Scan(&dupTarget); err != nil {
			return newGrant, newAcc, err
		}
		if dupTarget > 0 {
			return newGrant, newAcc, fmt.Errorf("%w: 该设备已分配目标账号", ErrConflict)
		}
	}
	if err := budgetCheckQ(tx, old.TenantID, target, GrantShare, now); err != nil {
		return newGrant, newAcc, err
	}
	// Tenant-chosen accounts are always pool bound; otherwise inherit the original binding.
	viaPool := old.ViaPool || scopeTenantID != ""
	targetCovered, targetExp, err := effectivePoolExpiryTx(tx, old.TenantID, target, now)
	if err != nil {
		return newGrant, newAcc, err
	}
	if viaPool && !targetCovered {
		if scopeTenantID != "" {
			return newGrant, newAcc, fmt.Errorf("%w: 目标账号不在本租户的有效账号池中或所属号池已过期", ErrForbidden)
		}
		return newGrant, newAcc, fmt.Errorf("%w: 目标账号不在该租户的有效账号池中", ErrConflict)
	}

	var tMode, tDispatch, tOwner, tLabel, tHealth string
	var tGen, tATExp int64
	err = tx.QueryRow(`SELECT mode, dispatch_mode, refresh_owner, label, generation, at_expires_at, health_status FROM accounts WHERE deleted_at=0 AND exclusive_id IS NULL AND id=?`, target).
		Scan(&tMode, &tDispatch, &tOwner, &tLabel, &tGen, &tATExp, &tHealth)
	if errors.Is(err, sql.ErrNoRows) {
		return newGrant, newAcc, deletedOrMissing(tx, target)
	}
	if err != nil {
		return newGrant, newAcc, err
	}
	if tHealth == HealthBanned || tHealth == HealthAuthInvalid {
		return newGrant, newAcc, fmt.Errorf("%w: 目标账号当前处于异常状态", ErrConflict)
	}
	if tDispatch != GrantShare || tOwner != RefreshOwnerServer || (tMode != ModeIdle && tMode != ModeShared) {
		return newGrant, newAcc, fmt.Errorf("%w: 目标账号当前不可用于 A 模式共享", ErrConflict)
	}
	if tATExp > 0 && tATExp <= now {
		return newGrant, newAcc, fmt.Errorf("%w: 目标账号 AT 已过期", ErrConflict)
	}

	// Atomically revoke old grant, update old account mode if idle, and insert replacement grant with preserved ends_at.
	if _, err := tx.Exec(`UPDATE grants SET status='revoked',return_outcome='revoked',closed_at=? WHERE id=?`, now, old.ID); err != nil {
		return newGrant, newAcc, err
	}
	var oldRem int
	if err := tx.QueryRow(`SELECT count(*) FROM grants WHERE account_id=? AND kind='share' AND status IN ('active','standby')`, old.AccountID).Scan(&oldRem); err != nil {
		return newGrant, newAcc, err
	}
	if oldRem == 0 {
		if _, err := tx.Exec(`UPDATE accounts SET mode=?, updated_at=? WHERE id=? AND mode=?`, ModeIdle, now, old.AccountID, ModeShared); err != nil {
			return newGrant, newAcc, err
		}
	}

	follow := viaPool && old.FollowPoolExpiry
	endsAt := old.EndsAt
	switch {
	case follow:
		endsAt = targetExp
	case viaPool && targetExp > 0 && (endsAt == 0 || endsAt > targetExp):
		endsAt = targetExp
	}
	newGrant = Grant{
		ID:               NewID("grt"),
		TenantID:         old.TenantID,
		AccountID:        target,
		DeviceID:         old.DeviceID,
		Kind:             GrantShare,
		Status:           old.Status,
		StartsAt:         now,
		EndsAt:           endsAt,
		CreatedAt:        now,
		ViaPool:          viaPool,
		FollowPoolExpiry: follow,
	}
	if err := insertGrantTx(tx, newGrant); err != nil {
		return newGrant, newAcc, err
	}
	if _, err := tx.Exec(`UPDATE accounts SET mode=?, updated_at=? WHERE id=?`, ModeShared, now, target); err != nil {
		return newGrant, newAcc, err
	}
	if err := tx.QueryRow(`UPDATE devices SET grant_seq = grant_seq + 1, device_seq=device_seq+1 WHERE id=? RETURNING device_seq`, old.DeviceID).Scan(&newGrant.DeviceSeq); err != nil {
		return newGrant, newAcc, err
	}
	if err := s.recordTokenEventTx(tx, target, tGen, actor, "push", fmt.Sprintf("A 模式换号切换至 %s", devName), now); err != nil {
		return newGrant, newAcc, err
	}
	if err := s.recordAuditTx(tx, old.TenantID, actor, "A 模式换号", "grant", newGrant.ID, fmt.Sprintf("%s -> %s", tLabel, devName), now); err != nil {
		return newGrant, newAcc, err
	}
	action := GrantActivityActivated
	if newGrant.Status == GrantStatusStandby {
		action = GrantActivityStandby
	}
	if err := s.commitTx(tx, grantEvent(old, GrantActivityRevoked), grantEvent(newGrant, action)); err != nil {
		return newGrant, newAcc, err
	}
	newAcc, err = s.GetAccount(target)
	return newGrant, newAcc, err
}

func findAlternativeShareAccountTx(tx *sql.Tx, tenantID, currentAccountID, deviceID string, now int64) (string, error) {
	// Strictly intersect the tenant's unexpired pools with the original account's pools;
	// if the tenant has no valid pools, fail closed rather than leaking unrelated platform accounts.
	rows, err := tx.Query(
		`SELECT a.id, a.quota_json, a.at_expires_at,
		        (SELECT count(*) FROM grants g WHERE g.account_id = a.id AND g.status IN ('active','standby','returning')) AS cur_grants
		 FROM accounts a
		 WHERE a.id <> ?
		   AND a.dispatch_mode = 'share'
		   AND a.mode IN ('idle','shared')
		   AND a.refresh_owner = ?
		   AND (a.at_expires_at = 0 OR a.at_expires_at > ?)
		   AND NOT `+unhealthySQL+`
		   AND (? = '' OR NOT EXISTS(SELECT 1 FROM grants g2 WHERE g2.device_id = ? AND g2.account_id = a.id AND g2.status IN ('active','standby','returning')))
		   AND EXISTS(
		     SELECT 1 FROM tenant_pools tp
		     JOIN pool_accounts pa_target ON pa_target.pool_id = tp.pool_id AND pa_target.account_id = a.id
		     WHERE tp.tenant_id = ? AND (tp.expires_at = 0 OR tp.expires_at > ?)
		       AND (
		         NOT EXISTS(SELECT 1 FROM pool_accounts pa_orig WHERE pa_orig.account_id = ? AND pa_orig.pool_id IN (
		           SELECT pool_id FROM tenant_pools WHERE tenant_id = ? AND (expires_at = 0 OR expires_at > ?)))
		         OR EXISTS(SELECT 1 FROM pool_accounts pa_orig WHERE pa_orig.account_id = ? AND pa_orig.pool_id = tp.pool_id)
		       )
		   )
		 ORDER BY CASE a.health_status WHEN 'healthy' THEN 0 ELSE 1 END, cur_grants ASC, a.at_expires_at DESC`,
		currentAccountID, RefreshOwnerServer, now, now, deviceID, deviceID, tenantID, now, currentAccountID, tenantID, now, currentAccountID,
	)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	bestID := ""
	bestPct := 101.0
	for rows.Next() {
		var id, qjson string
		var cur int
		var atExp int64
		if err := rows.Scan(&id, &qjson, &atExp, &cur); err != nil {
			return "", err
		}
		pct := 50.0
		if qjson != "" {
			var q QuotaSnapshot
			if json.Unmarshal([]byte(qjson), &q) == nil {
				if !q.Allowed || q.LimitReached {
					continue
				}
				pct = q.PrimaryUsedPercent
			}
		}
		if bestID == "" || pct < bestPct {
			bestID = id
			bestPct = pct
		}
	}
	if bestID == "" {
		return "", fmt.Errorf("%w: 同池内没有可切换的健康共享账号", ErrConflict)
	}
	return bestID, rows.Err()
}

// FindAlternativeShareAccount selects a healthy account in the same pools for Mode A grant rotation.
func (s *Store) FindAlternativeShareAccount(tenantID, currentAccountID string) (string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	return findAlternativeShareAccountTx(tx, tenantID, currentAccountID, "", s.now().Unix())
}

// DeviceGrantView is the non-sensitive grant entry returned to an Agent for multi-account switching.
type DeviceGrantView struct {
	ID               string `json:"id"`
	AccountID        string `json:"accountId"`
	Label            string `json:"label"`
	Email            string `json:"email"`
	ChatGPTAccountID string `json:"chatgptAccountId"`
	ChatGPTUserID    string `json:"chatgptUserId"`
	PlanType         string `json:"planType"`
	Kind             string `json:"kind"`   // share | lease
	Status           string `json:"status"` // active | standby | returning
	Generation       int64  `json:"generation"`
	ATExpiresAt      string `json:"atExpiresAt"`
	StartsAt         string `json:"startsAt"`
	EndsAt           string `json:"endsAt"`
}

// ListOpenGrantsForDevice lists all open grants (active, returning, and valid standby shares)
// assigned to deviceID, ordered with active/returning first.
func (s *Store) ListOpenGrantsForDevice(deviceID string) ([]DeviceGrantView, error) {
	now := s.now().Unix()
	rows, err := s.db.Query(
		`SELECT g.id, g.account_id, a.label, coalesce(x.email,a.email), coalesce(x.chatgpt_account_id,a.chatgpt_account_id), coalesce(x.chatgpt_user_id,a.chatgpt_user_id), coalesce(x.plan_type,a.plan_type),
		        g.kind, g.status, a.generation, a.at_expires_at, g.starts_at, g.ends_at,
		        (`+grantLiveSQL+` AND t.status='active' AND d.status='active') AS valid
		 FROM grants g
		 JOIN accounts a ON a.id = g.account_id LEFT JOIN exclusive_accounts x ON x.id=a.exclusive_id AND x.tenant_id=g.tenant_id
		 JOIN tenants t ON t.id = g.tenant_id
		 JOIN devices d ON d.id = g.device_id AND d.tenant_id = t.id
		 WHERE g.device_id = ? AND g.status IN ('active','standby','returning') AND (a.exclusive_id IS NULL OR x.id IS NOT NULL)
		 ORDER BY CASE g.status WHEN 'active' THEN 0 WHEN 'returning' THEN 1 ELSE 2 END, g.created_at ASC`,
		now, now, deviceID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DeviceGrantView{}
	for rows.Next() {
		var v DeviceGrantView
		var atExp, startsAt, endsAt int64
		var valid bool
		if err := rows.Scan(
			&v.ID, &v.AccountID, &v.Label, &v.Email, &v.ChatGPTAccountID, &v.ChatGPTUserID, &v.PlanType,
			&v.Kind, &v.Status, &v.Generation, &atExp, &startsAt, &endsAt, &valid,
		); err != nil {
			return nil, err
		}
		if !valid {
			if v.Kind == GrantLease {
				v.Status = GrantStatusReturning
			} else {
				continue
			}
		}
		v.Label = TenantAccountName(v.Email) // devices never see the admin label
		v.ATExpiresAt = FormatTime(atExp)
		v.StartsAt = FormatTime(startsAt)
		v.EndsAt = FormatTime(endsAt)
		out = append(out, v)
	}
	return out, rows.Err()
}

// SwitchActiveGrant atomically switches a device's active Mode A grant to targetGrantID,
// or pauses an active Mode A grant to standby when targetGrantID is empty (e.g. switching to a local personal login).
// It refuses to leave an active/returning Mode B lease without completing two-phase lease return first.
func (s *Store) SwitchActiveGrant(deviceID, targetGrantID string, reasons ...string) (activated *Grant, previousGrantID string, err error) {
	return s.switchGrant(deviceID, targetGrantID, nil, reasons)
}

// SelectGrant enables dispatch and selects a share or a never-delivered lease
// already held by this device. An invalid selection rolls back both changes.
func (s *Store) SelectGrant(id, gid string, seq int64) error {
	if strings.TrimSpace(gid) == "" {
		return ErrInvalid
	}
	_, _, err := s.switchGrant(id, gid, &seq, nil)
	return err
}

func (s *Store) switchGrant(deviceID, targetGrantID string, seq *int64, reasons []string) (activated *Grant, previousGrantID string, err error) {
	targetGrantID = strings.TrimSpace(targetGrantID)
	tx, now, err := s.beginContact(deviceID)
	if err != nil {
		return nil, "", err
	}
	defer s.rollbackTx(tx)
	if seq != nil {
		if err = s.enableDispatchTx(tx, deviceID, *seq); err != nil {
			return nil, "", err
		}
	}
	var tenantID, devName, devStatus string
	err = tx.QueryRow(`SELECT tenant_id, name, status FROM devices WHERE id=?`, deviceID).Scan(&tenantID, &devName, &devStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", ErrNotFound
	}
	if err != nil {
		return nil, "", err
	}
	if devStatus != "active" {
		return nil, "", fmt.Errorf("%w: 设备已被吊销", ErrForbidden)
	}

	if err := requireActiveTenantTx(tx, tenantID); err != nil {
		// An exclusive device can pause or resume only its server-selected share.
		var allowed bool
		if check := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM grants g JOIN accounts a ON a.id=g.account_id
 JOIN tenants t ON t.id=g.tenant_id WHERE g.device_id=? AND t.id=? AND t.status='active'
 AND t.user_kind='exclusive' AND g.kind='share' AND a.exclusive_id IS NOT NULL
 AND g.status IN ('standby','active') AND (?='' OR g.id=?))`, deviceID, tenantID, targetGrantID, targetGrantID).Scan(&allowed); check != nil {
			return nil, "", check
		}
		if !allowed {
			return nil, "", err
		}
	}

	// Inspect current active/returning grant if any.
	var cur Grant
	hasCur := false
	err = tx.QueryRow(
		`SELECT id, tenant_id, account_id, device_id, kind, status, starts_at, ends_at, last_ack_generation, last_push_at, created_at, via_pool, follow_pool_expiry
		 FROM grants WHERE device_id=? AND status IN ('active','returning')`, deviceID,
	).Scan(&cur.ID, &cur.TenantID, &cur.AccountID, &cur.DeviceID, &cur.Kind, &cur.Status, &cur.StartsAt, &cur.EndsAt, &cur.LastAckGeneration, &cur.LastPushAt, &cur.CreatedAt, &cur.ViaPool, &cur.FollowPoolExpiry)
	if err == nil {
		hasCur = true
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, "", err
	}

	if hasCur {
		curLive, err := grantStillLiveTx(tx, cur, now)
		if err != nil {
			return nil, "", err
		}
		if cur.Kind == GrantLease {
			if targetGrantID == cur.ID && cur.TenantID == tenantID && cur.Status == GrantStatusActive && curLive {
				if seq != nil {
					// The interactive path has no local generation to reconcile.
					// Even an unacknowledged push may already have been applied.
					if cur.LastPushAt != 0 || cur.LastAckGeneration != 0 {
						return nil, "", fmt.Errorf("%w: 此账号已交付，请先恢复原登录或联系管理员", ErrConflict)
					}
					ta, err := scanTenantAccess(tx.QueryRow(`SELECT `+tenantAccessCols+` FROM tenants WHERE id=?`, tenantID))
					if err != nil {
						return nil, "", err
					}
					if ta.AccessMode != AccessPoolFree && ta.TargetAccountID() != cur.AccountID {
						return nil, "", ErrForbidden
					}
				}
				return &cur, "", s.commitTx(tx)
			}
			return nil, "", fmt.Errorf("%w: 当前为独占租约，请先完成归还后再切换账号", ErrConflict)
		}
		if targetGrantID == cur.ID {
			if err := budgetCheckQ(tx, tenantID, cur.AccountID, cur.Kind, now); err != nil {
				return nil, "", err
			}
			if !curLive {
				return nil, "", fmt.Errorf("%w: 目标授权已到期", ErrConflict)
			}
			return &cur, "", s.commitTx(tx)
		}
		// Demote active share grant to standby so the unique active index opens cleanly.
		if _, err := tx.Exec(`UPDATE grants SET status='standby' WHERE id=?`, cur.ID); err != nil {
			return nil, "", err
		}
		previousGrantID = cur.ID
		s.queueGrantActivity(tx, grantEvent(cur, GrantActivityStandby))
	}

	if targetGrantID == "" {
		reason, err := returnReason(reasons)
		if err != nil {
			return nil, "", err
		}
		if reason == "stop" {
			if err = stopTx(tx, deviceID); err != nil {
				return nil, "", err
			}
		}
		if previousGrantID != "" {
			if _, err := tx.Exec(`UPDATE devices SET grant_seq = grant_seq + 1, device_seq=device_seq+1,excluded_account_id=? WHERE id=?`, cur.AccountID, deviceID); err != nil {
				return nil, "", err
			}
			if err := s.recordAuditTx(tx, tenantID, DeviceOwner(deviceID), "暂停云端授权", "grant", previousGrantID, fmt.Sprintf("%s 切换至本机账号", devName), now); err != nil {
				return nil, "", err
			}
		}
		return nil, previousGrantID, s.commitTx(tx)
	}

	var target Grant
	err = tx.QueryRow(
		`SELECT id, tenant_id, account_id, device_id, kind, status, starts_at, ends_at, last_ack_generation, last_push_at, created_at, via_pool, follow_pool_expiry
		 FROM grants WHERE id=? AND device_id=?`, targetGrantID, deviceID,
	).Scan(&target.ID, &target.TenantID, &target.AccountID, &target.DeviceID, &target.Kind, &target.Status, &target.StartsAt, &target.EndsAt, &target.LastAckGeneration, &target.LastPushAt, &target.CreatedAt, &target.ViaPool, &target.FollowPoolExpiry)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", fmt.Errorf("%w: 目标授权不存在", ErrNotFound)
	}
	if err != nil {
		return nil, "", err
	}
	if target.Kind != GrantShare || (target.Status != GrantStatusStandby && target.Status != GrantStatusActive) {
		return nil, "", fmt.Errorf("%w: 该授权不可切换激活", ErrConflict)
	}
	if err := budgetCheckQ(tx, tenantID, target.AccountID, target.Kind, now); err != nil {
		return nil, "", err
	}
	if live, err := grantStillLiveTx(tx, target, now); err != nil {
		return nil, "", err
	} else if !live {
		return nil, "", fmt.Errorf("%w: 目标授权已到期", ErrConflict)
	}
	if ta, err := scanTenantAccess(tx.QueryRow(`SELECT `+tenantAccessCols+` FROM tenants WHERE id=?`, tenantID)); err == nil && ta.AccessMode != AccessPoolFree {
		if want := ta.TargetAccountID(); want == "" || target.AccountID != want {
			return nil, "", fmt.Errorf("%w: 当前使用模式仅允许使用平台指定的账号", ErrForbidden)
		}
	}

	var accMode, accOwner, accLabel string
	var accATExp int64
	if err := tx.QueryRow(`SELECT mode, refresh_owner, label, at_expires_at FROM accounts WHERE id=?`, target.AccountID).Scan(&accMode, &accOwner, &accLabel, &accATExp); err != nil {
		return nil, "", err
	}
	if accMode != ModeShared || accOwner != RefreshOwnerServer {
		return nil, "", fmt.Errorf("%w: 目标账号当前不可用", ErrConflict)
	}
	if accATExp > 0 && accATExp <= now {
		return nil, "", fmt.Errorf("%w: 目标账号令牌已过期，请等待服务端刷新", ErrConflict)
	}

	if _, err := tx.Exec(`UPDATE grants SET status='active' WHERE id=?`, target.ID); err != nil {
		return nil, "", err
	}
	if err := tx.QueryRow(`UPDATE devices SET grant_seq = grant_seq + 1, device_seq=device_seq+1,excluded_account_id='' WHERE id=? RETURNING device_seq`, deviceID).Scan(&target.DeviceSeq); err != nil {
		return nil, "", err
	}
	target.Status = GrantStatusActive
	if err := s.recordAuditTx(tx, tenantID, DeviceOwner(deviceID), "切换云端账号", "grant", target.ID, fmt.Sprintf("%s -> %s", devName, accLabel), now); err != nil {
		return nil, "", err
	}
	if err := s.commitTx(tx, grantEvent(target, GrantActivityActivated)); err != nil {
		return nil, "", err
	}
	return &target, previousGrantID, nil
}

// RecordDeviceCertValidity stores metadata from a verified certificate only
// while the exact fingerprint is still pinned. Never guess dates for old pins.
func (s *Store) RecordDeviceCertValidity(id, fingerprint string, issued, expires int64) error {
	if fingerprint == "" || issued <= 0 || expires <= issued {
		return ErrInvalid
	}
	return requireOneRow(s.db.Exec(`UPDATE devices SET cert_issued_at=?,cert_expires_at=?
  WHERE id=? AND status='active' AND cert_fingerprint=?`, issued, expires, id, fingerprint))
}
