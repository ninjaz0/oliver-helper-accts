package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// LoginGuard binds a browser operation to its original session and, for
// pool re-login, the exact account observed before contacting the provider.
// Exclusive cards use their own generation and identity checks.
type LoginGuard struct {
	session, id, mode, dispatch, owner, proxyHash string
	generation                                    int64
}

func NewLoginGuard(session string, pool Account) LoginGuard {
	return LoginGuard{session: session, id: pool.ID, mode: pool.Mode, dispatch: pool.DispatchMode,
		owner: pool.RefreshOwner, proxyHash: HashSHA256(pool.ProxyURL), generation: pool.Generation}
}

func (s *Store) CheckLogin(g LoginGuard, accountID string) error {
	return g.check(s.db, accountID, s.now().Unix())
}

// Inside a write transaction always use tx. The store has one connection,
// and a separate read would also race session deletion or role changes.
func (g LoginGuard) check(q rowQuerier, accountID string, now int64) error {
	role, _, _, err := lookupSession(q, g.session, now)
	if err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrForbidden) {
		return err
	}
	if g.session == "" || role != "platform" || err != nil {
		return fmt.Errorf("%w: 发起授权的管理员登录已失效，请重新登录", ErrForbidden)
	}
	if accountID != g.id {
		return fmt.Errorf("%w: 授权目标已变更", ErrConflict)
	}
	if accountID == "" {
		return nil
	}
	var a Account
	a.ID = accountID
	err = q.QueryRow(`SELECT generation, mode, dispatch_mode, refresh_owner, proxy_url
		FROM accounts WHERE deleted_at=0 AND exclusive_id IS NULL AND id=?`, accountID).
		Scan(&a.Generation, &a.Mode, &a.DispatchMode, &a.RefreshOwner, &a.ProxyURL)
	if errors.Is(err, sql.ErrNoRows) {
		return deletedOrMissing(q, accountID)
	}
	if err != nil {
		return err
	}
	if g != NewLoginGuard(g.session, a) {
		return fmt.Errorf("%w: 原账号的授权、分发或代理已变更，请刷新后重试", ErrConflict)
	}
	return nil
}
