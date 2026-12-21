package store

import (
	"database/sql"
	"errors"
	"strings"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// Exclusive cards and their carriers share an ID. Legacy accounts use acc_.
func IsExclusiveID(id string) bool { return strings.HasPrefix(id, "exc_") }

// DeliveryAccount is separate from GetAccount so even a direct admin lookup
// cannot pass an exclusive card to the pooled refresh or lease machinery.
func (s *Store) DeliveryAccount(id string) (Account, error) {
	if !IsExclusiveID(id) {
		return s.GetAccount(id)
	}
	a, err := s.Exclusive(id)
	if err != nil {
		return Account{}, err
	}
	if a.Status != "assigned" {
		return Account{}, ErrConflict
	}
	return Account{
		ID: id, Label: a.Email, Email: a.Email, PlanType: a.PlanType,
		ChatGPTAccountID: a.AccountID, ChatGPTUserID: a.UserID,
		Generation: a.Generation, ATExpiresAt: a.ATExpiresAt,
		Mode: ModeShared, RefreshOwner: RefreshOwnerServer, DispatchMode: GrantShare,
	}, nil
}

func (s *Store) DeliveryTokens(id string) (Account, vault.TokenBundle, error) {
	if !IsExclusiveID(id) {
		return s.GetAccountTokens(id)
	}
	a, err := s.DeliveryAccount(id)
	if err != nil {
		return a, vault.TokenBundle{}, err
	}
	if a.ATExpiresAt <= s.Now().Unix() {
		return a, vault.TokenBundle{}, ErrConflict
	}
	b, err := s.ExclusiveTokens(ExclusiveCard{ID: id, Generation: a.Generation})
	b.RefreshToken = ""
	b.IDToken = ""
	return a, b, err
}

type ExclusiveState struct {
	UserKind              string          `json:"userKind"`
	ExclusiveAutoSwitch   bool            `json:"exclusiveAutoSwitch"`
	ExclusiveCurrentID    string          `json:"exclusiveCurrentId"`
	ExclusiveAllExhausted bool            `json:"exclusiveAllExhausted"`
	ExclusiveAccounts     []ExclusiveCard `json:"exclusiveAccounts"`
}

func exclusiveStateTx(tx *sql.Tx, tenant string, now int64) (ExclusiveState, error) {
	var v ExclusiveState
	var active bool
	err := tx.QueryRow(`SELECT user_kind,status='active',exclusive_auto_switch,exclusive_current_id FROM tenants WHERE id=?`, tenant).Scan(&v.UserKind, &active, &v.ExclusiveAutoSwitch, &v.ExclusiveCurrentID)
	if err != nil {
		return v, err
	}
	if v.UserKind != UserKindExclusive || !active {
		v.ExclusiveCurrentID = ""
		return v, nil
	}
	cards, err := listExclusive(tx, false, tenant, now)
	if err != nil {
		return v, err
	}
	ptrs := make([]*ExclusiveCard, len(cards))
	for i := range cards {
		ptrs[i] = &cards[i]
		cards[i].TenantID = ""
	}
	choice := effectiveExclusive(ptrs, v.ExclusiveCurrentID, v.ExclusiveAutoSwitch, now)
	v.ExclusiveCurrentID = choice.current
	v.ExclusiveAllExhausted = v.ExclusiveAutoSwitch && choice.exhausted()
	if cards == nil {
		cards = []ExclusiveCard{}
	}
	v.ExclusiveAccounts = cards
	for i := range v.ExclusiveAccounts {
		a := &v.ExclusiveAccounts[i]
		a.IsCurrent = a.ID == choice.current
	}
	return v, nil
}

func (s *Store) ExclusiveState(tenant string) (ExclusiveState, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return ExclusiveState{}, err
	}
	defer tx.Rollback()
	return exclusiveStateTx(tx, tenant, s.Now().Unix())
}

type ExclusiveDelivery struct {
	DeviceID          string
	Previous, Current Grant
	Refresh           bool
}

func (s *Store) EnsureExclusiveDeviceGrant(tenant, device string) error {
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if device == "" {
		return ErrForbidden
	}
	if err = requireExclusiveActor(tx, tenant, DeviceOwner(device)); err != nil {
		return err
	}
	// A login can race the expiry scan. Select the next eligible card before
	// pinning any fallback, and reconcile all siblings in that transaction.
	if err = s.evaluateExclusiveTx(tx, tenant, s.Now().Unix()); err != nil {
		return err
	}
	return s.commitExclusive(tx, tenant, "", false)
}

// Compare and rotate in the same BEGIN IMMEDIATE transaction as the change
// of owner/current card. No callbacks may run with the DB connection held.
func (s *Store) commitExclusive(tx *sql.Tx, tenant, refresh string, notify bool) error {
	if tenant == "" {
		return tx.Commit()
	}
	now := s.Now().Unix()
	state, err := exclusiveStateTx(tx, tenant, now)
	if err != nil {
		return err
	}
	var target ExclusiveCard
	for _, a := range state.ExclusiveAccounts {
		if a.IsCurrent {
			target = a
			break
		}
	}
	rows, err := tx.Query(`SELECT id,dispatch_enabled FROM devices WHERE tenant_id=? AND status='active'`, tenant)
	if err != nil {
		return err
	}
	type dest struct {
		id      string
		enabled bool
	}
	var devices []dest
	for rows.Next() {
		var d dest
		if err = rows.Scan(&d.id, &d.enabled); err != nil {
			rows.Close()
			return err
		}
		devices = append(devices, d)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	// Pin the initial choice on first delivery so expiry is distinguishable
	// from a user who has never selected an account.
	if target.ID != "" && len(devices) > 0 {
		if _, err = tx.Exec(`UPDATE tenants SET exclusive_current_id=? WHERE id=? AND exclusive_current_id<>?`, target.ID, tenant, target.ID); err != nil {
			return err
		}
	}
	var events []ExclusiveDelivery
	for _, d := range devices {
		ev, err := s.reconcileExclusiveTx(tx, tenant, d.id, d.enabled, target, now)
		if err != nil {
			return err
		}
		ev.Refresh = refresh != "" && target.ID == refresh && d.enabled
		if notify || ev.Previous.ID != "" || ev.Current.ID != "" {
			events = append(events, ev)
		}
	}
	var activity []GrantActivityEvent
	if s.grantActivityEnabled() {
		for _, ev := range events {
			if ev.Previous.ID != "" {
				activity = append(activity, grantEvent(ev.Previous, ev.Previous.Status))
			}
			if ev.Current.ID != "" {
				action := GrantActivityActivated
				if ev.Current.Status == GrantStatusStandby {
					action = GrantActivityStandby
				}
				activity = append(activity, grantEvent(ev.Current, action))
			}
		}
	}
	if err = s.commitTx(tx, activity...); err != nil {
		return err
	}
	if s.OnExclusiveDelivery != nil {
		for _, ev := range events {
			s.OnExclusiveDelivery(ev)
		}
	}
	return nil
}

func (s *Store) reconcileExclusiveTx(tx *sql.Tx, tenant, device string, enabled bool, target ExclusiveCard, now int64) (ExclusiveDelivery, error) {
	ev := ExclusiveDelivery{DeviceID: device}
	old := Grant{TenantID: tenant, DeviceID: device, Kind: GrantShare}
	err := tx.QueryRow(`SELECT g.id,g.account_id,g.status,g.ends_at FROM grants g JOIN accounts a ON a.id=g.account_id
 WHERE g.device_id=? AND g.status IN ('active','standby') AND a.exclusive_id IS NOT NULL`, device).Scan(&old.ID, &old.AccountID, &old.Status, &old.EndsAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return ev, err
	}
	err = nil
	status := GrantStatusActive
	if !enabled {
		status = GrantStatusStandby
	}
	if old.ID != "" {
		if old.AccountID == target.ID && old.EndsAt == target.endsUnix && old.Status == status {
			return ev, nil
		}
		old.PreviousStatus = old.Status
		old.Status = GrantStatusRevoked
		if old.EndsAt <= now {
			old.Status = GrantStatusExpired
		}
		if err = requireOne(tx.Exec(`UPDATE grants SET status=?,return_outcome=?,closed_at=? WHERE id=? AND status=?`, old.Status, old.Status, now, old.ID, old.PreviousStatus)); err != nil {
			return ev, err
		}
		ev.Previous = old
	}
	if target.ID != "" {
		// Migrated owners may still be returning a legacy lease.
		var busy bool
		if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM grants WHERE device_id=? AND status IN ('active','standby','returning'))`, device).Scan(&busy); err != nil {
			return ev, err
		}
		if !busy {
			if err = requireOne(tx.Exec(`INSERT INTO accounts(id,exclusive_id,label,mode,generation,at_expires_at,enc_tokens,created_at,updated_at)
     VALUES(?,?,'','shared',?,?,X'',?,?) ON CONFLICT(id) DO UPDATE SET mode='shared',generation=excluded.generation,at_expires_at=excluded.at_expires_at,updated_at=excluded.updated_at WHERE accounts.exclusive_id=excluded.exclusive_id`, target.ID, target.ID, target.Generation, target.ATExpiresAt, now, now)); err != nil {
				return ev, err
			}
			g := Grant{ID: NewID("grt"), TenantID: tenant, DeviceID: device, AccountID: target.ID, Kind: GrantShare, Status: status, StartsAt: now, EndsAt: target.endsUnix, CreatedAt: now}
			if err = insertGrantTx(tx, g); err != nil {
				return ev, err
			}
			if err = s.recordAuditTx(tx, tenant, "scheduler", "exclusive.deliver", "exclusive", target.ID, "device="+device+" card="+target.ID, now); err != nil {
				return ev, err
			}
			ev.Current = g
		}
	}
	if ev.Previous.ID != "" || ev.Current.ID != "" {
		err = bumpDevice(tx, device)
	}
	return ev, err
}
