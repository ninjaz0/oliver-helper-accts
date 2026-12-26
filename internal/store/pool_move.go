package store

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// The administrator can put an expired exclusive account into a pool, with a new
// sign-in. The card ends like a deleted one, with all its history under its own
// ID, and the pool gets a new account. Both happen in one transaction. See
// docs/exclusive/to-pool.md.

// MoveTarget is where the account goes.
type MoveTarget struct {
	PoolID       string
	DispatchMode string // "" means share
}

// PoolMove is a finished sign-in to the account of a card.
type PoolMove struct {
	MoveTarget
	Login AccountUpsertInput
	// Quota was read with this sign-in, along with the plan.
	Quota QuotaSnapshot
}

// unsettledTx lists the cards whose order waits in after-sales, with the card
// or for another one.
func unsettledTx(q reader) (map[string]bool, error) {
	rows, err := q.Query(`SELECT CASE WHEN card_id='' THEN last_card_id ELSE card_id END FROM shop_orders WHERE status='aftersale'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// movable says whether a card may go into a pool, apart from its order. The
// status is 'fault' for a refused account even after the end of its service.
// The server's own verdicts are not faults if no computer was signed in.
func (a *ExclusiveCard) movable() bool {
	return a.Status == "expired" && a.QuotaError != NoteBlocked && a.QuotaError != NoteOtherPlan
}

func movableTx(tx *sql.Tx, cards []ExclusiveCard) error {
	unsettled, err := unsettledTx(tx)
	for i := range cards {
		cards[i].CanMove = err == nil && cards[i].movable() && !unsettled[cards[i].ID]
	}
	return err
}

// movableCardTx loads a card for a move, or says why it cannot be moved.
func movableCardTx(tx *sql.Tx, id string, now int64) (ExclusiveCard, error) {
	a, err := scanExclusive(tx.QueryRow(`SELECT `+exclusiveColumns+` FROM exclusive_accounts WHERE id=?`, id), now)
	if errors.Is(err, ErrNotFound) {
		return a, deletedOrMissing(tx, id)
	}
	if err != nil {
		return a, err
	}
	unsettled, err := unsettledTx(tx)
	switch {
	case err != nil:
		return a, err
	case unsettled[id]:
		return a, fmt.Errorf("%w: 订单还在售后中，处理完才能转入号池", ErrConflict)
	case !a.movable() && a.Status != "expired" && a.Fault == "":
		return a, fmt.Errorf("%w: 账号还没到期，不能转入号池", ErrConflict)
	case !a.movable():
		return a, fmt.Errorf("%w: 账号登录异常，不能转入号池", ErrConflict)
	}
	return a, nil
}

// CheckMovable tells whether a move that has begun can still go on.
func (s *Store) CheckMovable(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = movableCardTx(tx, id, s.Now().Unix())
	return err
}

// RehearseMove does everything that a move does, with a made-up login, and
// takes it back. Whatever stands in the way shows before anybody signs in.
func (s *Store) RehearseMove(id string, to MoveTarget) error {
	a, err := s.Exclusive(id)
	if err != nil {
		return err
	}
	made := NewID("try")
	in := AccountUpsertInput{Email: a.Email, ChatGPTAccountID: cmp.Or(a.AccountID, made), ChatGPTUserID: cmp.Or(a.UserID, made), PlanType: "plus",
		ATExpiresAt: s.Now().Unix() + 3600}
	in.Bundle.AccessToken, in.Bundle.RefreshToken, in.Bundle.ChatGPTAccountID = made, made, in.ChatGPTAccountID
	_, err = s.moveToPool(id, PoolMove{MoveTarget: to, Login: in}, true)
	return err
}

// MoveToPool ends the card and creates the account in the pool, or does
// neither. The caller holds the lock of the card.
func (s *Store) MoveToPool(id string, m PoolMove) (AccountDeletion, error) {
	if m.Login.Login == nil {
		return AccountDeletion{}, fmt.Errorf("%w: 请重新发起授权", ErrInvalid)
	}
	return s.moveToPool(id, m, false)
}

func (s *Store) moveToPool(id string, m PoolMove, rehearsal bool) (AccountDeletion, error) {
	var out AccountDeletion
	in := m.Login
	mode := cmp.Or(m.DispatchMode, GrantShare)
	if mode != GrantShare && mode != GrantLease {
		return out, fmt.Errorf("%w: 分发模式仅支持 share 或 lease", ErrInvalid)
	}
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return out, err
	}
	defer s.rollbackTx(tx)
	now := s.Now().Unix()
	if in.Login != nil {
		if err = in.Login.check(tx, "", now); err != nil {
			return out, err
		}
	}
	a, err := movableCardTx(tx, id, now)
	if err != nil {
		return out, err
	}
	// It has to be the same address, and the same workspace and user if the
	// server has recorded them.
	if in.ChatGPTAccountID == "" || in.ChatGPTUserID == "" || in.ChatGPTAccountID != in.Bundle.ChatGPTAccountID ||
		!strings.EqualFold(a.Email, strings.TrimSpace(in.Email)) || checkReauthIdentity(a.AccountID, a.UserID, in.ChatGPTAccountID, in.ChatGPTUserID) != nil {
		return out, errOtherAccount
	}
	if ExclusivePlan(in.PlanType) == "" {
		return out, fmt.Errorf("%w: 只能转入 Plus 或 Pro 账号", ErrInvalid)
	}
	in.Bundle.RefreshToken = strings.TrimSpace(in.Bundle.RefreshToken)
	in.Bundle.AuthMode = cmp.Or(in.Bundle.AuthMode, "chatgpt")
	if !in.Bundle.HasRefreshToken() || in.Bundle.AccessToken == "" || in.ATExpiresAt <= now {
		return out, fmt.Errorf("%w: 未获得有效的可续签授权，请重新授权", ErrInvalid)
	}
	pool := DeletionMove{PoolID: m.PoolID}
	err = tx.QueryRow(`SELECT name FROM pools WHERE id=?`, m.PoolID).Scan(&pool.PoolName)
	if errors.Is(err, sql.ErrNoRows) {
		return out, fmt.Errorf("%w: 这个号池已经不在了，请另选一个", ErrConflict)
	}
	if err != nil {
		return out, err
	}

	events, err := s.expireCardTx(tx, id, now)
	if err != nil {
		return out, err
	}
	p, src, err := loadDeletionTarget(tx, id, now)
	if err != nil {
		return out, err
	}
	if err = deletionUsers(tx, &p); err != nil {
		return out, err
	}
	if err = deletionReferences(tx, &p, now); err != nil {
		return out, err
	}
	p.MovedTo, p.ServiceStartedAt = &pool, FormatTime(a.startedAt)
	// The card goes first. While it is there, nothing else may have its address.
	if err = detachAccount(tx, p, in.Actor, now); err != nil {
		return out, err
	}
	if err = checkRevocationQ(tx, s.rtFingerprint(in.Bundle)); err != nil {
		return out, err
	}
	// The label is the address, like for any account added without one.
	in.Email, in.MaxShared, in.SourceKind = a.Email, 5, "login"
	if mode == GrantLease {
		in.MaxShared = 1
	}
	if pool.AccountID, err = s.createAccountTx(tx, in, a.Email, mode, now); err != nil {
		return out, err
	}
	if m.Quota.HasPrimaryWindow || m.Quota.HasSecondaryWindow {
		raw, err := json.Marshal(m.Quota)
		if err != nil {
			return out, err
		}
		if err = requireOne(tx.Exec(`UPDATE accounts SET quota_json=?,quota_updated_at=? WHERE id=?`, string(raw), now, pool.AccountID)); err != nil {
			return out, err
		}
	}
	if _, err = tx.Exec(`INSERT INTO pool_accounts(pool_id,account_id) VALUES(?,?)`, m.PoolID, pool.AccountID); err != nil {
		return out, accountWriteError(err)
	}
	out = AccountDeletion{DeletionImpact: p, Actor: in.Actor, Reason: "转入号池", DeletedAt: FormatTime(now)}
	if err = s.recordDeletion(tx, &out, src, true, now); err != nil {
		return AccountDeletion{}, err
	}
	if err = retireAccount(tx, p, now); err != nil {
		return AccountDeletion{}, err
	}
	if rehearsal {
		return AccountDeletion{}, nil
	}
	if err = s.commitTx(tx, events...); err != nil {
		return AccountDeletion{}, err
	}
	s.forgetFailures(id)
	s.checkpointDeletion()
	return out, nil
}

var errOtherAccount = fmt.Errorf("%w: 登录的不是这个账号，请核对邮箱和工作区", ErrConflict)

// expireCardTx closes what is still open of a card in the seconds before the
// regular pass. It ends the way that pass would end it, not like a deletion,
// which stops the computers.
func (s *Store) expireCardTx(tx *sql.Tx, id string, now int64) (events []GrantActivityEvent, err error) {
	rows, err := tx.Query(`SELECT id,tenant_id,device_id,status FROM grants WHERE account_id=? AND status IN ('active','standby','returning')`, id)
	if err != nil {
		return nil, err
	}
	var open []Grant
	for rows.Next() {
		g := Grant{AccountID: id, Kind: GrantShare}
		if err = rows.Scan(&g.ID, &g.TenantID, &g.DeviceID, &g.PreviousStatus); err != nil {
			rows.Close()
			return nil, err
		}
		open = append(open, g)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	for _, g := range open {
		if err = requireOne(tx.Exec(`UPDATE grants SET status='expired',return_outcome='expired',closed_at=? WHERE id=?`, now, g.ID)); err != nil {
			return nil, err
		}
		if err = bumpDevice(tx, g.DeviceID); err != nil {
			return nil, err
		}
		events = append(events, grantEvent(g, GrantStatusExpired))
	}
	return events, nil
}

// unusedLogin is why DropLogin ends a sign-in.
const unusedLogin = "没有转入号池"

// DropLogin has a sign-in revoked that a move did not use. A move whose answer
// got lost may have used it after all, so the database decides.
func (s *Store) DropLogin(card string, in AccountUpsertInput) (bool, error) {
	if in.Bundle.RefreshToken = strings.TrimSpace(in.Bundle.RefreshToken); !in.Bundle.HasRefreshToken() {
		return false, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	fp := s.rtFingerprint(in.Bundle)
	var used bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM accounts WHERE rt_fingerprint=?1) OR EXISTS(SELECT 1 FROM exclusive_accounts WHERE rt_fingerprint=?1)
 OR EXISTS(SELECT 1 FROM exclusive_logins WHERE rt_fingerprint=?1 AND state IN ('active','ending'))`, fp).Scan(&used)
	if err != nil || used {
		return false, err
	}
	now, id := s.Now().Unix(), NewID("lgn")
	sealed, err := s.vault.Encrypt(id, in.Bundle)
	if err != nil {
		return false, err
	}
	// The same queue as for a login of the server, see EndServerLogin.
	if _, err = tx.Exec(`INSERT INTO exclusive_logins(id,card_id,device_id,tenant_id,version,state,enc_tokens,rt_fingerprint,chatgpt_account_id,chatgpt_user_id,at_expires_at,created_at,uploaded_at,ended_at,end_reason,revoke_status,next_attempt_at)
 VALUES(?1,?2,'','',1,'ending',?3,?4,?5,?6,?7,?8,?8,?8,?9,'pending',?8)`, id, card, sealed, fp, in.ChatGPTAccountID, in.ChatGPTUserID, in.ATExpiresAt, now, unusedLogin); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// movedHistoryTx sets HasExclusiveHistory for the owner of a card that is in a
// pool now, as it is for the owner of any other expired card.
func movedHistoryTx(tx *sql.Tx, t *TenantSnapshot) error {
	if t.HasExclusiveHistory || t.UserKind != UserKindExclusive {
		return nil
	}
	return tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM account_deletions WHERE json_extract(impact_json,'$.ownerId')=? AND json_extract(impact_json,'$.movedTo') IS NOT NULL)`, t.ID).Scan(&t.HasExclusiveHistory)
}

// movedCardTx stands in for a card that a computer still has selected although
// it went into a pool. To the choice of the next one it is an expired card.
func movedCardTx(tx *sql.Tx, tenant, stored string) (*ExclusiveCard, error) {
	var moved bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM account_deletions WHERE account_id=? AND json_extract(impact_json,'$.ownerId')=? AND json_extract(impact_json,'$.movedTo') IS NOT NULL)`, stored, tenant).Scan(&moved)
	if err != nil || !moved {
		return nil, err
	}
	return &ExclusiveCard{ID: stored, TenantID: tenant, Status: "expired"}, nil
}
