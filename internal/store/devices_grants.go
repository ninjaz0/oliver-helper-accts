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
	var maxDev int
	var tenantExp int64
	if err := tx.QueryRow(`SELECT status, max_devices, expires_at FROM tenants WHERE id=?`, tenantID).Scan(&status, &maxDev, &tenantExp); errors.Is(err, sql.ErrNoRows) {
		return "", 0, ErrNotFound
	} else if err != nil {
		return "", 0, err
	}
	if status != "active" || (tenantExp > 0 && tenantExp <= now) {
		return "", 0, fmt.Errorf("%w: 租户已暂停或套餐已过期，无法发放注册码", ErrForbidden)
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
	var tenantExp int64
	if err := tx.QueryRow(`SELECT name, status, max_devices, expires_at FROM tenants WHERE id=?`, tenantID).
		Scan(&tenantName, &tenantStatus, &maxDevices, &tenantExp); err != nil {
		return Device{}, "", err
	}
	if tenantStatus != "active" || (tenantExp > 0 && tenantExp <= now) {
		return Device{}, "", fmt.Errorf("%w: 租户已暂停或已到期", ErrForbidden)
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
	var fp sql.NullString
	err := s.db.QueryRow(
		`SELECT id, tenant_id, name, os, arch, hostname, app_info_json, cert_fingerprint, status, last_seen_at, created_at
		 FROM devices WHERE cert_fingerprint = ? AND status = 'active'`, certFingerprint,
	).Scan(&d.ID, &d.TenantID, &d.Name, &d.OS, &d.Arch, &d.Hostname, &d.AppInfoJSON, &fp, &d.Status, &d.LastSeenAt, &d.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return d, ErrNotFound
	}
	d.CertFingerprint = fp.String
	return d, err
}

// TouchDeviceHeartbeat updates last_seen_at and optional client environment metadata.
func (s *Store) TouchDeviceHeartbeat(deviceID string, appInfo *AppInfo) error {
	now := s.now().Unix()
	if appInfo != nil {
		raw, _ := json.Marshal(appInfo)
		_, err := s.db.Exec(`UPDATE devices SET last_seen_at=?, app_info_json=? WHERE id=? AND status='active'`, now, string(raw), deviceID)
		return err
	}
	_, err := s.db.Exec(`UPDATE devices SET last_seen_at=? WHERE id=? AND status='active'`, now, deviceID)
	return err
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
	if _, err := tx.Exec(`UPDATE devices SET status='revoked', cert_fingerprint=NULL WHERE id=?`, deviceID); err != nil {
		return nil, err
	}

	rows, err := tx.Query(`SELECT id, account_id, kind FROM grants WHERE device_id=? AND status IN ('active','returning')`, deviceID)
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

	for _, g := range affected {
		revokedAccountIDs = append(revokedAccountIDs, g.accID)
		if _, err := tx.Exec(`UPDATE grants SET status='revoked' WHERE id=?`, g.id); err != nil {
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
			// Mode A share: if no more active shares remain, return account to idle.
			var rem int
			if err := tx.QueryRow(`SELECT count(*) FROM grants WHERE account_id=? AND kind='share' AND status='active'`, g.accID).Scan(&rem); err != nil {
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
	return revokedAccountIDs, tx.Commit()
}

// --- Grants & Leases ---

// ValidateGrantPreconditions validates tenant, device, and account constraints before creating a grant.
// For Mode B leases, callers run this BEFORE performing the mandatory pre-lease token refresh so we fail fast.
func (s *Store) ValidateGrantPreconditions(accountID, deviceID, kind, scopeTenantID string, minutes int) (tenantID string, acc Account, err error) {
	if kind != GrantShare && kind != GrantLease {
		return "", acc, fmt.Errorf("%w: 无效的授权模式 (仅支持 share 或 lease)", ErrInvalid)
	}
	if minutes < 1 || minutes > 43200 {
		return "", acc, fmt.Errorf("%w: 授权时长须为 1 分钟至 30 天", ErrInvalid)
	}
	now := s.now().Unix()

	var devStatus string
	err = s.db.QueryRow(`SELECT tenant_id, status FROM devices WHERE id=?`, deviceID).Scan(&tenantID, &devStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return "", acc, fmt.Errorf("%w: 设备不存在", ErrNotFound)
	}
	if err != nil {
		return "", acc, err
	}
	if devStatus != "active" {
		return "", acc, fmt.Errorf("%w: 设备已被吊销", ErrConflict)
	}
	if scopeTenantID != "" && scopeTenantID != tenantID {
		return "", acc, ErrForbidden
	}

	var tStatus string
	var maxShared, maxLeases int
	var tExp int64
	if err := s.db.QueryRow(`SELECT status, max_shared_grants, max_leases, expires_at FROM tenants WHERE id=?`, tenantID).
		Scan(&tStatus, &maxShared, &maxLeases, &tExp); err != nil {
		return "", acc, err
	}
	if tStatus != "active" || (tExp > 0 && tExp <= now) {
		return "", acc, fmt.Errorf("%w: 租户已暂停或套餐已过期", ErrForbidden)
	}

	// Tenant admins may only assign accounts belonging to pools assigned to their tenant.
	if scopeTenantID != "" {
		var allowed bool
		err = s.db.QueryRow(
			`SELECT EXISTS(
				SELECT 1 FROM tenant_pools tp
				JOIN pool_accounts pa ON pa.pool_id = tp.pool_id
				WHERE tp.tenant_id = ? AND pa.account_id = ?
			)`, tenantID, accountID,
		).Scan(&allowed)
		if err != nil {
			return "", acc, err
		}
		if !allowed {
			return "", acc, fmt.Errorf("%w: 该账号不在本租户的可用账号池中", ErrForbidden)
		}
	}

	var devBusy int
	if err := s.db.QueryRow(`SELECT count(*) FROM grants WHERE device_id=? AND status IN ('active','returning')`, deviceID).Scan(&devBusy); err != nil {
		return "", acc, err
	}
	if devBusy > 0 {
		return "", acc, fmt.Errorf("%w: 该设备已有活跃授权，请先归还或收回后再分配", ErrConflict)
	}

	acc, err = s.GetAccount(accountID)
	if err != nil {
		return "", acc, err
	}
	if acc.RefreshOwner != RefreshOwnerServer {
		return "", acc, fmt.Errorf("%w: 账号当前刷新权不在服务端 (%s)", ErrConflict, acc.RefreshOwner)
	}

	if kind == GrantShare {
		if acc.Mode != ModeIdle && acc.Mode != ModeShared {
			return "", acc, fmt.Errorf("%w: 账号当前状态 (%s) 不可发放 A 模式共享授权", ErrConflict, acc.Mode)
		}
		var curAccShares int
		if err := s.db.QueryRow(`SELECT count(*) FROM grants WHERE account_id=? AND status IN ('active','returning')`, accountID).Scan(&curAccShares); err != nil {
			return "", acc, err
		}
		if curAccShares >= acc.MaxShared {
			return "", acc, fmt.Errorf("%w: 该账号已达最大共享设备数上限 (%d)", ErrConflict, acc.MaxShared)
		}
		var curTenantShares int
		if err := s.db.QueryRow(`SELECT count(*) FROM grants WHERE tenant_id=? AND kind='share' AND status IN ('active','returning')`, tenantID).Scan(&curTenantShares); err != nil {
			return "", acc, err
		}
		if curTenantShares >= maxShared {
			return "", acc, fmt.Errorf("%w: 租户已达 A 模式共享授权配额上限 (%d)", ErrConflict, maxShared)
		}
	} else {
		if acc.Mode != ModeIdle {
			return "", acc, fmt.Errorf("%w: B 模式独占租约要求账号处于空闲状态 (当前: %s)", ErrConflict, acc.Mode)
		}
		if !acc.HasRefreshToken {
			return "", acc, fmt.Errorf("%w: 该账号不含 refresh_token，无法发放独占租约", ErrConflict)
		}
		var curAccGrants int
		if err := s.db.QueryRow(`SELECT count(*) FROM grants WHERE account_id=? AND status IN ('active','returning')`, accountID).Scan(&curAccGrants); err != nil {
			return "", acc, err
		}
		if curAccGrants > 0 {
			return "", acc, fmt.Errorf("%w: 账号存在其他活跃授权，与独占租约互斥", ErrConflict)
		}
		var curTenantLeases int
		if err := s.db.QueryRow(`SELECT count(*) FROM grants WHERE tenant_id=? AND kind='lease' AND status IN ('active','returning')`, tenantID).Scan(&curTenantLeases); err != nil {
			return "", acc, err
		}
		if curTenantLeases >= maxLeases {
			return "", acc, fmt.Errorf("%w: 租户已达 B 模式独占租约配额上限 (%d)", ErrConflict, maxLeases)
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
	if _, err := tx.Exec(`UPDATE devices SET cert_fingerprint=?, last_seen_at=? WHERE id=?`, newFP, now, deviceID); err != nil {
		return err
	}
	if err := s.recordAuditTx(tx, tenantID, DeviceOwner(deviceID), "轮换设备证书", "device", deviceID, name, now); err != nil {
		return err
	}
	return tx.Commit()
}

// CreateShareGrant atomically creates a Mode A (share) grant and sets account mode='shared'.
func (s *Store) CreateShareGrant(accountID, deviceID, scopeTenantID string, minutes int, actor string) (Grant, Account, error) {
	if minutes < 1 || minutes > 43200 {
		return Grant{}, Account{}, fmt.Errorf("%w: 授权时长须为 1 分钟至 30 天", ErrInvalid)
	}
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return Grant{}, Account{}, err
	}
	defer tx.Rollback()

	// Verify ALL invariants inside the immediate write transaction (eliminates TOCTOU).
	var tenantID, devName, devStatus string
	err = tx.QueryRow(`SELECT tenant_id, name, status FROM devices WHERE id=?`, deviceID).Scan(&tenantID, &devName, &devStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return Grant{}, Account{}, fmt.Errorf("%w: 设备不存在", ErrNotFound)
	}
	if err != nil {
		return Grant{}, Account{}, err
	}
	if devStatus != "active" {
		return Grant{}, Account{}, fmt.Errorf("%w: 设备已吊销", ErrConflict)
	}
	if scopeTenantID != "" && scopeTenantID != tenantID {
		return Grant{}, Account{}, ErrForbidden
	}

	var tStatus string
	var maxSharedGrants int
	var tExp int64
	if err := tx.QueryRow(`SELECT status, max_shared_grants, expires_at FROM tenants WHERE id=?`, tenantID).
		Scan(&tStatus, &maxSharedGrants, &tExp); err != nil {
		return Grant{}, Account{}, err
	}
	if tStatus != "active" || (tExp > 0 && tExp <= now) {
		return Grant{}, Account{}, fmt.Errorf("%w: 租户已暂停或套餐已过期", ErrForbidden)
	}
	if scopeTenantID != "" {
		var allowed bool
		if err := tx.QueryRow(
			`SELECT EXISTS(
				SELECT 1 FROM tenant_pools tp
				JOIN pool_accounts pa ON pa.pool_id = tp.pool_id
				WHERE tp.tenant_id = ? AND pa.account_id = ?
			)`, tenantID, accountID,
		).Scan(&allowed); err != nil {
			return Grant{}, Account{}, err
		}
		if !allowed {
			return Grant{}, Account{}, fmt.Errorf("%w: 该账号不在本租户的可用账号池中", ErrForbidden)
		}
	}
	var curTenantShares int
	if err := tx.QueryRow(`SELECT count(*) FROM grants WHERE tenant_id=? AND kind='share' AND status IN ('active','returning')`, tenantID).Scan(&curTenantShares); err != nil {
		return Grant{}, Account{}, err
	}
	if curTenantShares >= maxSharedGrants {
		return Grant{}, Account{}, fmt.Errorf("%w: 租户已达 A 模式共享授权配额上限 (%d)", ErrConflict, maxSharedGrants)
	}

	var devBusy int
	if err := tx.QueryRow(`SELECT count(*) FROM grants WHERE device_id=? AND status IN ('active','returning')`, deviceID).Scan(&devBusy); err != nil {
		return Grant{}, Account{}, err
	}
	if devBusy > 0 {
		return Grant{}, Account{}, fmt.Errorf("%w: 设备已有活跃授权", ErrConflict)
	}

	var mode, owner, accLabel string
	var maxShared int
	var gen int64
	err = tx.QueryRow(`SELECT mode, refresh_owner, label, max_shared, generation FROM accounts WHERE id=?`, accountID).
		Scan(&mode, &owner, &accLabel, &maxShared, &gen)
	if errors.Is(err, sql.ErrNoRows) {
		return Grant{}, Account{}, ErrNotFound
	}
	if err != nil {
		return Grant{}, Account{}, err
	}
	if owner != RefreshOwnerServer || (mode != ModeIdle && mode != ModeShared) {
		return Grant{}, Account{}, fmt.Errorf("%w: 账号状态已变更，无法发放共享授权", ErrConflict)
	}
	var curShares int
	if err := tx.QueryRow(`SELECT count(*) FROM grants WHERE account_id=? AND status IN ('active','returning')`, accountID).Scan(&curShares); err != nil {
		return Grant{}, Account{}, err
	}
	if curShares >= maxShared {
		return Grant{}, Account{}, fmt.Errorf("%w: 账号共享名额已满", ErrConflict)
	}

	endsAt := now + int64(minutes)*60
	if tExp > 0 && endsAt > tExp {
		endsAt = tExp
	}
	g := Grant{
		ID:        NewID("grt"),
		TenantID:  tenantID,
		AccountID: accountID,
		DeviceID:  deviceID,
		Kind:      GrantShare,
		Status:    GrantStatusActive,
		StartsAt:  now,
		EndsAt:    endsAt,
		CreatedAt: now,
	}
	if _, err := tx.Exec(
		`INSERT INTO grants(id, tenant_id, account_id, device_id, kind, status, starts_at, ends_at, last_ack_generation, return_uploaded_gen, last_push_at, created_at)
		 VALUES(?,?,?,?,?,?,?,?,0,0,0,?)`,
		g.ID, g.TenantID, g.AccountID, g.DeviceID, g.Kind, g.Status, g.StartsAt, g.EndsAt, g.CreatedAt,
	); err != nil {
		return Grant{}, Account{}, err
	}
	if _, err := tx.Exec(`UPDATE accounts SET mode=?, updated_at=? WHERE id=?`, ModeShared, now, accountID); err != nil {
		return Grant{}, Account{}, err
	}
	if err := s.recordTokenEventTx(tx, accountID, gen, actor, "push", fmt.Sprintf("发放 A 模式共享给 %s (%d 分钟)", devName, minutes), now); err != nil {
		return Grant{}, Account{}, err
	}
	if err := s.recordAuditTx(tx, tenantID, actor, "发放共享授权", "grant", g.ID, fmt.Sprintf("%s -> %s (%d分钟)", accLabel, devName, minutes), now); err != nil {
		return Grant{}, Account{}, err
	}
	if err := tx.Commit(); err != nil {
		return Grant{}, Account{}, err
	}
	acc, err := s.GetAccount(accountID)
	return g, acc, err
}

// CreateLeaseGrant atomically commits the pre-rotated token bundle, transfers refresh_owner
// from server to device:<id>, transitions mode IDLE -> LEASED, and creates the lease grant.
func (s *Store) CreateLeaseGrant(accountID, deviceID, scopeTenantID string, minutes int, expectedGen int64, freshBundle vault.TokenBundle, atExpiresAt int64, actor string) (Grant, Account, error) {
	if minutes < 1 || minutes > 43200 {
		return Grant{}, Account{}, fmt.Errorf("%w: 授权时长须为 1 分钟至 30 天", ErrInvalid)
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

	// Re-verify tenant status, expiry, pool membership, and lease quota inside the immediate write tx.
	var tStatus string
	var maxLeases int
	var tExp int64
	if err := tx.QueryRow(`SELECT status, max_leases, expires_at FROM tenants WHERE id=?`, tenantID).
		Scan(&tStatus, &maxLeases, &tExp); err != nil {
		return Grant{}, Account{}, err
	}
	if tStatus != "active" || (tExp > 0 && tExp <= now) {
		return Grant{}, Account{}, fmt.Errorf("%w: 租户已暂停或套餐已过期", ErrForbidden)
	}
	if scopeTenantID != "" {
		var allowed bool
		if err := tx.QueryRow(
			`SELECT EXISTS(
				SELECT 1 FROM tenant_pools tp
				JOIN pool_accounts pa ON pa.pool_id = tp.pool_id
				WHERE tp.tenant_id = ? AND pa.account_id = ?
			)`, tenantID, accountID,
		).Scan(&allowed); err != nil {
			return Grant{}, Account{}, err
		}
		if !allowed {
			return Grant{}, Account{}, fmt.Errorf("%w: 该账号不在本租户的可用账号池中", ErrForbidden)
		}
	}
	var curTenantLeases int
	if err := tx.QueryRow(`SELECT count(*) FROM grants WHERE tenant_id=? AND kind='lease' AND status IN ('active','returning')`, tenantID).Scan(&curTenantLeases); err != nil {
		return Grant{}, Account{}, err
	}
	if curTenantLeases >= maxLeases {
		return Grant{}, Account{}, fmt.Errorf("%w: 租户已达 B 模式独占租约配额上限 (%d)", ErrConflict, maxLeases)
	}

	var devBusy int
	if err := tx.QueryRow(`SELECT count(*) FROM grants WHERE device_id=? AND status IN ('active','returning')`, deviceID).Scan(&devBusy); err != nil {
		return Grant{}, Account{}, err
	}
	if devBusy > 0 {
		return Grant{}, Account{}, fmt.Errorf("%w: 设备已有活跃授权", ErrConflict)
	}

	var accLabel string
	err = tx.QueryRow(`SELECT label FROM accounts WHERE id=?`, accountID).Scan(&accLabel)
	if errors.Is(err, sql.ErrNoRows) {
		return Grant{}, Account{}, ErrNotFound
	}
	if err != nil {
		return Grant{}, Account{}, err
	}
	var accBusy int
	if err := tx.QueryRow(`SELECT count(*) FROM grants WHERE account_id=? AND status IN ('active','returning')`, accountID).Scan(&accBusy); err != nil {
		return Grant{}, Account{}, err
	}
	if accBusy > 0 {
		return Grant{}, Account{}, fmt.Errorf("%w: 账号已有其他授权", ErrConflict)
	}

	nextGen := expectedGen + 1
	newOwner := DeviceOwner(deviceID)
	res, err := tx.Exec(
		`UPDATE accounts
		 SET mode=?, refresh_owner=?, generation=?, enc_tokens=?, has_refresh_token=1,
		     at_expires_at=?, last_refresh_at=?, last_error='', updated_at=?
		 WHERE id=? AND mode=? AND refresh_owner=? AND generation=?`,
		ModeLeased, newOwner, nextGen, sealed, atExpiresAt, now, now,
		accountID, ModeIdle, RefreshOwnerServer, expectedGen,
	)
	if err != nil {
		return Grant{}, Account{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return Grant{}, Account{}, ErrGenerationConflict
	}

	endsAt := now + int64(minutes)*60
	if tExp > 0 && endsAt > tExp {
		endsAt = tExp
	}
	g := Grant{
		ID:        NewID("grt"),
		TenantID:  tenantID,
		AccountID: accountID,
		DeviceID:  deviceID,
		Kind:      GrantLease,
		Status:    GrantStatusActive,
		StartsAt:  now,
		EndsAt:    endsAt,
		CreatedAt: now,
	}
	if _, err := tx.Exec(
		`INSERT INTO grants(id, tenant_id, account_id, device_id, kind, status, starts_at, ends_at, last_ack_generation, return_uploaded_gen, last_push_at, created_at)
		 VALUES(?,?,?,?,?,?,?,?,0,0,0,?)`,
		g.ID, g.TenantID, g.AccountID, g.DeviceID, g.Kind, g.Status, g.StartsAt, g.EndsAt, g.CreatedAt,
	); err != nil {
		return Grant{}, Account{}, err
	}
	if err := s.recordTokenEventTx(tx, accountID, nextGen, newOwner, "lease_start", fmt.Sprintf("强刷并转交刷新权给 %s (%d 分钟)", devName, minutes), now); err != nil {
		return Grant{}, Account{}, err
	}
	if err := s.recordAuditTx(tx, tenantID, actor, "发放独占租约", "grant", g.ID, fmt.Sprintf("%s -> %s (%d分钟)", accLabel, devName, minutes), now); err != nil {
		return Grant{}, Account{}, err
	}
	if err := tx.Commit(); err != nil {
		return Grant{}, Account{}, err
	}
	acc, err := s.GetAccount(accountID)
	return g, acc, err
}

// GetActiveGrantForDevice returns the active or returning grant bound to deviceID, if any.
func (s *Store) GetActiveGrantForDevice(deviceID string) (*Grant, error) {
	var g Grant
	err := s.db.QueryRow(
		`SELECT id, tenant_id, account_id, device_id, kind, status, starts_at, ends_at, last_ack_generation, last_push_at, created_at
		 FROM grants WHERE device_id=? AND status IN ('active','returning') ORDER BY created_at DESC LIMIT 1`, deviceID,
	).Scan(&g.ID, &g.TenantID, &g.AccountID, &g.DeviceID, &g.Kind, &g.Status, &g.StartsAt, &g.EndsAt, &g.LastAckGeneration, &g.LastPushAt, &g.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &g, nil
}

// ListActiveShareGrantsForAccount returns all active Mode A grants for an account.
func (s *Store) ListActiveShareGrantsForAccount(accountID string) ([]Grant, error) {
	rows, err := s.db.Query(
		`SELECT id, tenant_id, account_id, device_id, kind, status, starts_at, ends_at, last_ack_generation, last_push_at, created_at
		 FROM grants WHERE account_id=? AND kind='share' AND status='active'`, accountID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Grant
	for rows.Next() {
		var g Grant
		if err := rows.Scan(&g.ID, &g.TenantID, &g.AccountID, &g.DeviceID, &g.Kind, &g.Status, &g.StartsAt, &g.EndsAt, &g.LastAckGeneration, &g.LastPushAt, &g.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// RecordGrantPush stamps last_push_at on a grant.
func (s *Store) RecordGrantPush(grantID string) error {
	_, err := s.db.Exec(`UPDATE grants SET last_push_at=? WHERE id=?`, s.now().Unix(), grantID)
	return err
}

// RecordGrantAck updates last_ack_generation if generation is monotonically newer.
func (s *Store) RecordGrantAck(grantID, deviceID string, gen int64) error {
	_, err := s.db.Exec(
		`UPDATE grants SET last_ack_generation = MAX(last_ack_generation, ?) WHERE id=? AND device_id=?`,
		gen, grantID, deviceID,
	)
	return err
}

// ReleaseGrant releases a Mode A grant immediately or initiates/forces Mode B lease return.
// Returns final status ("revoked" | "returning" | "lease_lost"), grant info, and deviceID to notify.
func (s *Store) ReleaseGrant(grantID, scopeTenantID string, force bool, actor string) (status string, g Grant, err error) {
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
	if g.Status != GrantStatusActive && g.Status != GrantStatusReturning {
		return "", g, fmt.Errorf("%w: 授权已结束", ErrConflict)
	}

	var accLabel, devName string
	var gen int64
	_ = tx.QueryRow(`SELECT label, generation FROM accounts WHERE id=?`, g.AccountID).Scan(&accLabel, &gen)
	_ = tx.QueryRow(`SELECT name FROM devices WHERE id=?`, g.DeviceID).Scan(&devName)

	if g.Kind == GrantShare {
		if _, err := tx.Exec(`UPDATE grants SET status='revoked' WHERE id=?`, g.ID); err != nil {
			return "", g, err
		}
		var rem int
		if err := tx.QueryRow(`SELECT count(*) FROM grants WHERE account_id=? AND kind='share' AND status='active'`, g.AccountID).Scan(&rem); err != nil {
			return "", g, err
		}
		if rem == 0 {
			if _, err := tx.Exec(`UPDATE accounts SET mode=?, updated_at=? WHERE id=? AND mode=?`, ModeIdle, now, g.AccountID, ModeShared); err != nil {
				return "", g, err
			}
		}
		if err := s.recordTokenEventTx(tx, g.AccountID, gen, actor, "wipe", "撤销 A 模式共享并下发清除: "+devName, now); err != nil {
			return "", g, err
		}
		if err := s.recordAuditTx(tx, g.TenantID, actor, "收回共享授权", "grant", g.ID, fmt.Sprintf("%s · %s", accLabel, devName), now); err != nil {
			return "", g, err
		}
		g.Status = GrantStatusRevoked
		return GrantStatusRevoked, g, tx.Commit()
	}

	// Mode B lease:
	if force {
		if _, err := tx.Exec(`UPDATE grants SET status='revoked' WHERE id=?`, g.ID); err != nil {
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
		return ModeLeaseLost, g, tx.Commit()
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

// AcceptLeaseTokenUpload records a Mode B rotated RT uploaded by the current lease holder.
// Strictly enforces: account is leased, refresh_owner == device:<deviceID>, and incoming generation > current generation.
func (s *Store) AcceptLeaseTokenUpload(grantID, accountID, deviceID string, generation int64, bundle vault.TokenBundle, atExpiresAt int64) (bool, error) {
	if !bundle.HasRefreshToken() || bundle.AccessToken == "" {
		return false, fmt.Errorf("%w: 回传的 token 不完整", ErrInvalid)
	}
	now := s.now().Unix()
	sealed, err := s.vault.Encrypt(accountID, bundle)
	if err != nil {
		return false, err
	}

	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	owner := DeviceOwner(deviceID)
	res, err := tx.Exec(
		`UPDATE accounts
		 SET enc_tokens=?, generation=?, has_refresh_token=1, at_expires_at=?, last_refresh_at=?, last_error='', updated_at=?
		 WHERE id=? AND mode=? AND refresh_owner=? AND generation < ?`,
		sealed, generation, atExpiresAt, now, now,
		accountID, ModeLeased, owner, generation,
	)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// Stale generation or no longer the refresh owner — safely ignore without overwriting newer state.
		return false, nil
	}
	if _, err := tx.Exec(`UPDATE grants SET last_ack_generation = MAX(last_ack_generation, ?) WHERE id=? AND device_id=?`,
		generation, grantID, deviceID); err != nil {
		return false, err
	}
	if err := s.recordTokenEventTx(tx, accountID, generation, owner, "upload", fmt.Sprintf("租约设备回传新一代 RT (Gen #%d)", generation), now); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// CompleteLeaseReturn processes return_ack from a Mode B device: saves final tokens if newer,
// reclaims refresh_owner='server', transitions account to IDLE, and closes the grant.
func (s *Store) CompleteLeaseReturn(grantID, accountID, deviceID string, generation int64, bundle *vault.TokenBundle, atExpiresAt int64) error {
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var tenantID, gStatus string
	var endsAt int64
	err = tx.QueryRow(
		`SELECT tenant_id, status, ends_at FROM grants WHERE id=? AND account_id=? AND device_id=? AND kind='lease'`,
		grantID, accountID, deviceID,
	).Scan(&tenantID, &gStatus, &endsAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if gStatus != GrantStatusActive && gStatus != GrantStatusReturning {
		return nil // idempotent
	}

	var curGen int64
	var curOwner, accLabel string
	if err := tx.QueryRow(`SELECT generation, refresh_owner, label FROM accounts WHERE id=?`, accountID).Scan(&curGen, &curOwner, &accLabel); err != nil {
		return err
	}
	owner := DeviceOwner(deviceID)
	if curOwner != owner {
		return fmt.Errorf("%w: 该设备不再持有此账号刷新权", ErrConflict)
	}

	finalStatus := GrantStatusRevoked
	if endsAt <= now {
		finalStatus = GrantStatusExpired
	}
	if _, err := tx.Exec(`UPDATE grants SET status=?, last_ack_generation=MAX(last_ack_generation, ?) WHERE id=?`, finalStatus, generation, grantID); err != nil {
		return err
	}

	nextGen := curGen
	if bundle != nil && bundle.HasRefreshToken() && bundle.AccessToken != "" && generation >= curGen {
		sealed, err := s.vault.Encrypt(accountID, *bundle)
		if err != nil {
			return err
		}
		if generation > curGen {
			nextGen = generation
		} else {
			nextGen = curGen + 1
		}
		if _, err := tx.Exec(
			`UPDATE accounts
			 SET mode=?, refresh_owner=?, generation=?, enc_tokens=?, has_refresh_token=1,
			     at_expires_at=CASE WHEN ?>0 THEN ? ELSE at_expires_at END,
			     last_refresh_at=?, last_error='', updated_at=?
			 WHERE id=? AND refresh_owner=?`,
			ModeIdle, RefreshOwnerServer, nextGen, sealed, atExpiresAt, atExpiresAt, now, now, accountID, owner,
		); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec(
			`UPDATE accounts SET mode=?, refresh_owner=?, last_error='', updated_at=? WHERE id=? AND refresh_owner=?`,
			ModeIdle, RefreshOwnerServer, now, accountID, owner,
		); err != nil {
			return err
		}
	}

	var devName string
	_ = tx.QueryRow(`SELECT name FROM devices WHERE id=?`, deviceID).Scan(&devName)
	if err := s.recordTokenEventTx(tx, accountID, nextGen, owner, "lease_return", fmt.Sprintf("%s 已清空本地凭据并归还刷新权 (Gen #%d)", devName, nextGen), now); err != nil {
		return err
	}
	if err := s.recordAuditTx(tx, tenantID, owner, "完成租约归还", "grant", grantID, fmt.Sprintf("%s · %s", accLabel, devName), now); err != nil {
		return err
	}
	return tx.Commit()
}

// ExpireGrants scans grants past ends_at:
// - Mode A expired shares are closed immediately and returned in expiredShares (caller sends wipe).
// - Mode B expired active leases are transitioned to 'returning' and returned in returningLeases (caller sends lease_return).
// - Mode B leases whose device has been offline past offlineThresholdSec are marked lease_lost.
func (s *Store) ExpireGrants(offlineThresholdSec int64) (expiredShares []Grant, returningLeases []Grant, lostLeases []Grant, err error) {
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, nil, nil, err
	}
	defer tx.Rollback()

	// 1. Expire Mode A shares.
	rows, err := tx.Query(
		`SELECT id, tenant_id, account_id, device_id, kind, status, starts_at, ends_at, last_ack_generation, last_push_at, created_at
		 FROM grants WHERE kind='share' AND status='active' AND ends_at <= ?`, now)
	if err != nil {
		return nil, nil, nil, err
	}
	for rows.Next() {
		var g Grant
		if err := rows.Scan(&g.ID, &g.TenantID, &g.AccountID, &g.DeviceID, &g.Kind, &g.Status, &g.StartsAt, &g.EndsAt, &g.LastAckGeneration, &g.LastPushAt, &g.CreatedAt); err != nil {
			rows.Close()
			return nil, nil, nil, err
		}
		expiredShares = append(expiredShares, g)
	}
	rows.Close()

	for _, g := range expiredShares {
		if _, err := tx.Exec(`UPDATE grants SET status='expired' WHERE id=?`, g.ID); err != nil {
			return nil, nil, nil, err
		}
		var rem int
		if err := tx.QueryRow(`SELECT count(*) FROM grants WHERE account_id=? AND kind='share' AND status='active'`, g.AccountID).Scan(&rem); err != nil {
			return nil, nil, nil, err
		}
		if rem == 0 {
			if _, err := tx.Exec(`UPDATE accounts SET mode=?, updated_at=? WHERE id=? AND mode=?`, ModeIdle, now, g.AccountID, ModeShared); err != nil {
				return nil, nil, nil, err
			}
		}
		if err := s.recordAuditTx(tx, g.TenantID, "scheduler", "共享授权到期", "grant", g.ID, g.AccountID, now); err != nil {
			return nil, nil, nil, err
		}
	}

	// 2. Mark expired Mode B leases as 'returning' and collect all 'returning' leases to re-signal online devices.
	if _, err := tx.Exec(`UPDATE grants SET status='returning' WHERE kind='lease' AND status='active' AND ends_at <= ?`, now); err != nil {
		return nil, nil, nil, err
	}
	rows, err = tx.Query(
		`SELECT id, tenant_id, account_id, device_id, kind, status, starts_at, ends_at, last_ack_generation, last_push_at, created_at
		 FROM grants WHERE kind='lease' AND status='returning'`)
	if err != nil {
		return nil, nil, nil, err
	}
	for rows.Next() {
		var g Grant
		if err := rows.Scan(&g.ID, &g.TenantID, &g.AccountID, &g.DeviceID, &g.Kind, &g.Status, &g.StartsAt, &g.EndsAt, &g.LastAckGeneration, &g.LastPushAt, &g.CreatedAt); err != nil {
			rows.Close()
			return nil, nil, nil, err
		}
		returningLeases = append(returningLeases, g)
	}
	rows.Close()

	// 3. Detect LEASE_LOST when a leased device has not heartbeated past offlineThresholdSec.
	if offlineThresholdSec > 0 {
		cutoff := now - offlineThresholdSec
		rows, err = tx.Query(
			`SELECT g.id, g.tenant_id, g.account_id, g.device_id, g.kind, g.status, g.starts_at, g.ends_at, g.last_ack_generation, g.last_push_at, g.created_at
			 FROM grants g JOIN devices d ON d.id = g.device_id
			 WHERE g.kind='lease' AND g.status IN ('active','returning') AND d.last_seen_at < ? AND g.starts_at < ?`,
			cutoff, cutoff,
		)
		if err != nil {
			return nil, nil, nil, err
		}
		for rows.Next() {
			var g Grant
			if err := rows.Scan(&g.ID, &g.TenantID, &g.AccountID, &g.DeviceID, &g.Kind, &g.Status, &g.StartsAt, &g.EndsAt, &g.LastAckGeneration, &g.LastPushAt, &g.CreatedAt); err != nil {
				rows.Close()
				return nil, nil, nil, err
			}
			lostLeases = append(lostLeases, g)
		}
		rows.Close()

		for _, g := range lostLeases {
			if _, err := tx.Exec(`UPDATE grants SET status='revoked' WHERE id=?`, g.ID); err != nil {
				return nil, nil, nil, err
			}
			if _, err := tx.Exec(
				`UPDATE accounts SET mode=?, refresh_owner=?, last_error=?, updated_at=? WHERE id=?`,
				ModeLeaseLost, RefreshOwnerNone, "租约设备长时间离线失联，请重新登录并吊销旧凭据", now, g.AccountID,
			); err != nil {
				return nil, nil, nil, err
			}
			if err := s.recordAuditTx(tx, g.TenantID, "scheduler", "租约设备失联告警", "account", g.AccountID, "设备超过阈值未心跳", now); err != nil {
				return nil, nil, nil, err
			}
		}
	}

	return expiredShares, returningLeases, lostLeases, tx.Commit()
}

// RotateShareGrant atomically swaps an active Mode A share grant to another healthy account
// inside a single immediate transaction, preserving the exact original ends_at and rolling back
// cleanly on any validation or capacity error (never mutating Mode B leases).
func (s *Store) RotateShareGrant(grantID, targetAccountID, scopeTenantID, actor string) (newGrant Grant, newAcc Account, err error) {
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return newGrant, newAcc, err
	}
	defer tx.Rollback()

	var old Grant
	err = tx.QueryRow(
		`SELECT id, tenant_id, account_id, device_id, kind, status, starts_at, ends_at, last_ack_generation, last_push_at, created_at
		 FROM grants WHERE id=?`, grantID,
	).Scan(&old.ID, &old.TenantID, &old.AccountID, &old.DeviceID, &old.Kind, &old.Status, &old.StartsAt, &old.EndsAt, &old.LastAckGeneration, &old.LastPushAt, &old.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return newGrant, newAcc, ErrNotFound
	}
	if err != nil {
		return newGrant, newAcc, err
	}
	if scopeTenantID != "" && scopeTenantID != old.TenantID {
		return newGrant, newAcc, ErrForbidden
	}
	if old.Kind != GrantShare {
		return newGrant, newAcc, fmt.Errorf("%w: 仅 A 模式共享授权支持一键换号", ErrConflict)
	}
	if old.Status != GrantStatusActive || old.EndsAt <= now {
		return newGrant, newAcc, fmt.Errorf("%w: 原授权已失效或已过期", ErrConflict)
	}

	var tStatus string
	var tExp int64
	if err := tx.QueryRow(`SELECT status, expires_at FROM tenants WHERE id=?`, old.TenantID).Scan(&tStatus, &tExp); err != nil {
		return newGrant, newAcc, err
	}
	if tStatus != "active" || (tExp > 0 && tExp <= now) {
		return newGrant, newAcc, fmt.Errorf("%w: 租户已暂停或套餐已过期", ErrForbidden)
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
		target, err = findAlternativeShareAccountTx(tx, old.TenantID, old.AccountID, now)
		if err != nil {
			return newGrant, newAcc, err
		}
	} else {
		if target == old.AccountID {
			return newGrant, newAcc, fmt.Errorf("%w: 目标账号与当前账号相同", ErrInvalid)
		}
		if scopeTenantID != "" {
			var allowed bool
			if err := tx.QueryRow(
				`SELECT EXISTS(
					SELECT 1 FROM tenant_pools tp
					JOIN pool_accounts pa ON pa.pool_id = tp.pool_id
					WHERE tp.tenant_id = ? AND pa.account_id = ?
				)`, old.TenantID, target,
			).Scan(&allowed); err != nil {
				return newGrant, newAcc, err
			}
			if !allowed {
				return newGrant, newAcc, fmt.Errorf("%w: 目标账号不在本租户可用账号池中", ErrForbidden)
			}
		}
	}

	var tMode, tOwner, tLabel string
	var tMaxShared int
	var tGen, tATExp int64
	err = tx.QueryRow(`SELECT mode, refresh_owner, label, max_shared, generation, at_expires_at FROM accounts WHERE id=?`, target).
		Scan(&tMode, &tOwner, &tLabel, &tMaxShared, &tGen, &tATExp)
	if errors.Is(err, sql.ErrNoRows) {
		return newGrant, newAcc, ErrNotFound
	}
	if err != nil {
		return newGrant, newAcc, err
	}
	if tOwner != RefreshOwnerServer || (tMode != ModeIdle && tMode != ModeShared) {
		return newGrant, newAcc, fmt.Errorf("%w: 目标账号当前不可用于 A 模式共享", ErrConflict)
	}
	if tATExp > 0 && tATExp <= now {
		return newGrant, newAcc, fmt.Errorf("%w: 目标账号 AT 已过期", ErrConflict)
	}
	var curShares int
	if err := tx.QueryRow(`SELECT count(*) FROM grants WHERE account_id=? AND status IN ('active','returning')`, target).Scan(&curShares); err != nil {
		return newGrant, newAcc, err
	}
	if curShares >= tMaxShared {
		return newGrant, newAcc, fmt.Errorf("%w: 目标账号共享名额已满", ErrConflict)
	}

	// Atomically revoke old grant, update old account mode if idle, and insert replacement grant with preserved ends_at.
	if _, err := tx.Exec(`UPDATE grants SET status='revoked' WHERE id=?`, old.ID); err != nil {
		return newGrant, newAcc, err
	}
	var oldRem int
	if err := tx.QueryRow(`SELECT count(*) FROM grants WHERE account_id=? AND kind='share' AND status='active'`, old.AccountID).Scan(&oldRem); err != nil {
		return newGrant, newAcc, err
	}
	if oldRem == 0 {
		if _, err := tx.Exec(`UPDATE accounts SET mode=?, updated_at=? WHERE id=? AND mode=?`, ModeIdle, now, old.AccountID, ModeShared); err != nil {
			return newGrant, newAcc, err
		}
	}

	endsAt := old.EndsAt
	if tExp > 0 && endsAt > tExp {
		endsAt = tExp
	}
	newGrant = Grant{
		ID:        NewID("grt"),
		TenantID:  old.TenantID,
		AccountID: target,
		DeviceID:  old.DeviceID,
		Kind:      GrantShare,
		Status:    GrantStatusActive,
		StartsAt:  now,
		EndsAt:    endsAt,
		CreatedAt: now,
	}
	if _, err := tx.Exec(
		`INSERT INTO grants(id, tenant_id, account_id, device_id, kind, status, starts_at, ends_at, last_ack_generation, return_uploaded_gen, last_push_at, created_at)
		 VALUES(?,?,?,?,?,?,?,?,0,0,0,?)`,
		newGrant.ID, newGrant.TenantID, newGrant.AccountID, newGrant.DeviceID, newGrant.Kind, newGrant.Status, newGrant.StartsAt, newGrant.EndsAt, newGrant.CreatedAt,
	); err != nil {
		return newGrant, newAcc, err
	}
	if _, err := tx.Exec(`UPDATE accounts SET mode=?, updated_at=? WHERE id=?`, ModeShared, now, target); err != nil {
		return newGrant, newAcc, err
	}
	if err := s.recordTokenEventTx(tx, target, tGen, actor, "push", fmt.Sprintf("A 模式换号切换至 %s", devName), now); err != nil {
		return newGrant, newAcc, err
	}
	if err := s.recordAuditTx(tx, old.TenantID, actor, "A 模式换号", "grant", newGrant.ID, fmt.Sprintf("%s -> %s", tLabel, devName), now); err != nil {
		return newGrant, newAcc, err
	}
	if err := tx.Commit(); err != nil {
		return newGrant, newAcc, err
	}
	newAcc, err = s.GetAccount(target)
	return newGrant, newAcc, err
}

func findAlternativeShareAccountTx(tx *sql.Tx, tenantID, currentAccountID string, now int64) (string, error) {
	// Strictly intersect the tenant's assigned pools with the original account's pools;
	// if the tenant has no assigned pools, fail closed rather than leaking unrelated platform accounts.
	rows, err := tx.Query(
		`SELECT a.id, a.quota_json, a.max_shared, a.at_expires_at,
		        (SELECT count(*) FROM grants g WHERE g.account_id = a.id AND g.status IN ('active','returning')) AS cur_grants
		 FROM accounts a
		 WHERE a.id <> ?
		   AND a.mode IN ('idle','shared')
		   AND a.refresh_owner = ?
		   AND (a.at_expires_at = 0 OR a.at_expires_at > ?)
		   AND EXISTS(
		     SELECT 1 FROM tenant_pools tp
		     JOIN pool_accounts pa_target ON pa_target.pool_id = tp.pool_id AND pa_target.account_id = a.id
		     WHERE tp.tenant_id = ?
		       AND (
		         NOT EXISTS(SELECT 1 FROM pool_accounts pa_orig WHERE pa_orig.account_id = ? AND pa_orig.pool_id IN (SELECT pool_id FROM tenant_pools WHERE tenant_id = ?))
		         OR EXISTS(SELECT 1 FROM pool_accounts pa_orig WHERE pa_orig.account_id = ? AND pa_orig.pool_id = tp.pool_id)
		       )
		   )
		 ORDER BY cur_grants ASC, a.at_expires_at DESC`,
		currentAccountID, RefreshOwnerServer, now, tenantID, currentAccountID, tenantID, currentAccountID,
	)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	bestID := ""
	bestPct := 101.0
	for rows.Next() {
		var id, qjson string
		var maxShared, cur int
		var atExp int64
		if err := rows.Scan(&id, &qjson, &maxShared, &atExp, &cur); err != nil {
			return "", err
		}
		if cur >= maxShared {
			continue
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
	return findAlternativeShareAccountTx(tx, tenantID, currentAccountID, s.now().Unix())
}
