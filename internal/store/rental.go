package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// A rental gives a pooled account to one computer at a time. It is a share that
// nobody else can join: the computer gets the access token only, and the server
// keeps the refresh token. A rental never waits on standby, because the account
// would then be taken without being used.
//
// Leases (kind 'lease') handed the refresh token to the computer. Only servers
// before 0.7 issued them. Those still out there end through the return protocol.

// quotaKind is the kind that personal budgets go by. They cover shares only.
func (g Grant) quotaKind() string {
	if g.Rental {
		return GrantLease
	}
	return g.Kind
}

// CreateRentalGrantTerm rents an idle account to a computer. Its share, if it
// uses one, goes to standby.
func (s *Store) CreateRentalGrantTerm(accountID, deviceID, scopeTenantID string, term GrantTerm, actor string) (Grant, Account, error) {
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
	var tenantID, devName, devStatus string
	err = tx.QueryRow(`SELECT tenant_id,name,status FROM devices WHERE id=?`, deviceID).Scan(&tenantID, &devName, &devStatus)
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
	acc, err := getAccount(tx, accountID)
	if err != nil {
		return Grant{}, Account{}, err
	}
	if err := rentable(tx, acc, deviceID); err != nil {
		return Grant{}, Account{}, err
	}
	var paused Grant
	err = tx.QueryRow(`UPDATE grants SET status='standby' WHERE device_id=? AND status='active' AND kind='share' RETURNING id,account_id`, deviceID).Scan(&paused.ID, &paused.AccountID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Grant{}, Account{}, err
	}
	g := Grant{
		ID: NewID("grt"), TenantID: tenantID, AccountID: accountID, DeviceID: deviceID, Kind: GrantShare, Rental: true, Status: GrantStatusActive,
		DemotedGrantID: paused.ID, StartsAt: now, EndsAt: endsAt, CreatedAt: now, ViaPool: viaPool, FollowPoolExpiry: term.FollowPoolExpiry,
	}
	if err := insertGrantTx(tx, g); err != nil {
		return Grant{}, Account{}, err
	}
	if err := requireOne(tx.Exec(`UPDATE accounts SET mode='shared',updated_at=? WHERE id=? AND mode='idle' AND refresh_owner='server'`, now, accountID)); err != nil {
		return Grant{}, Account{}, err
	}
	if err := tx.QueryRow(`UPDATE devices SET grant_seq=grant_seq+1,device_seq=device_seq+1,excluded_account_id=CASE WHEN excluded_account_id=? THEN '' ELSE excluded_account_id END
 WHERE id=? RETURNING device_seq`, accountID, deviceID).Scan(&g.DeviceSeq); err != nil {
		return Grant{}, Account{}, err
	}
	if err := s.recordTokenEventTx(tx, accountID, acc.Generation, actor, "push", fmt.Sprintf("租给 %s (%s)", devName, term.label()), now); err != nil {
		return Grant{}, Account{}, err
	}
	if err := s.recordAuditTx(tx, tenantID, actor, "发放单设备租用", "grant", g.ID, fmt.Sprintf("%s -> %s (%s)", acc.Label, devName, term.label()), now); err != nil {
		return Grant{}, Account{}, err
	}
	if acc, err = getAccount(tx, accountID); err != nil {
		return Grant{}, Account{}, err
	}
	events := []GrantActivityEvent{grantEvent(g, GrantActivityActivated)}
	if paused.ID != "" {
		events = append([]GrantActivityEvent{{GrantID: paused.ID, TenantID: tenantID, DeviceID: deviceID, AccountID: paused.AccountID, Action: GrantActivityStandby}}, events...)
	}
	if err := s.commitTx(tx, events...); err != nil {
		return Grant{}, Account{}, err
	}
	return g, acc, nil
}

// rentable reports why an account cannot be rented to a computer right now.
func rentable(tx *sql.Tx, acc Account, deviceID string) error {
	h, err := getAccountHealth(tx, acc.ID)
	if err != nil {
		return err
	}
	if err := checkGrantHealth(h.Status); err != nil {
		return err
	}
	if acc.DispatchMode != GrantLease {
		return conflict("mode_mismatch", "该账号没有设为单设备租用")
	}
	if !acc.HasRefreshToken {
		return fmt.Errorf("%w: 该账号不含 refresh_token，无法租用", ErrConflict)
	}
	var taken, same, other bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM grants WHERE account_id=?1 AND status IN ('active','standby','returning')),
 EXISTS(SELECT 1 FROM grants WHERE account_id=?1 AND device_id=?2 AND status IN ('active','standby','returning')),
 EXISTS(SELECT 1 FROM grants WHERE device_id=?2 AND (kind='lease' AND status IN ('active','returning') OR rental=1 AND status='active'))`, acc.ID, deviceID).Scan(&taken, &same, &other); err != nil {
		return err
	}
	switch {
	case same:
		return conflict("occupied", "该设备已分配此账号")
	case other:
		return conflict("occupied", "该设备已在租用其他账号，请先收回")
	case taken || acc.Mode != ModeIdle || acc.RefreshOwner != RefreshOwnerServer:
		return conflict("occupied", "账号正在使用中，单设备租用要求账号空闲")
	}
	return nil
}

// endRentalTx frees the account of a rental that its computer stopped using.
func (s *Store) endRentalTx(tx *sql.Tx, g Grant, now int64) error {
	if err := requireOne(tx.Exec(`UPDATE grants SET status='revoked',return_outcome='revoked',closed_at=? WHERE id=? AND rental=1 AND status='active'`, now, g.ID)); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE accounts SET mode='idle',updated_at=? WHERE id=? AND mode='shared'`, now, g.AccountID); err != nil {
		return err
	}
	s.queueGrantActivity(tx, grantEvent(g, GrantActivityRevoked))
	return s.recordAuditTx(tx, g.TenantID, DeviceOwner(g.DeviceID), "结束单设备租用", "grant", g.ID, g.AccountID, now)
}
