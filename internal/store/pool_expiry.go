package store

import (
	"database/sql"
	"fmt"
)

// Pool entitlement rules
//
// Tenants never expire. Each tenant x pool binding (tenant_pools.expires_at)
// carries its own expiry, 0 meaning permanent. An account is available to a
// tenant while at least one unexpired binding covers it; when several do, the
// widest one wins and any permanent binding makes it permanent.
//
// Grants issued against that entitlement are marked via_pool=1 and end once no
// valid pool covers them any more. follow_pool_expiry=1 grants additionally
// track the covering expiry (renewals extend them, shortening lowers them).
// grants.ends_at = 0 is a permanent grant.

// poolCoverSQL is true when an unexpired tenant pool still covers grant g.
// It takes one parameter: the current unix time.
const poolCoverSQL = `EXISTS(SELECT 1 FROM tenant_pools tp JOIN pool_accounts pa ON pa.pool_id = tp.pool_id
	WHERE tp.tenant_id = g.tenant_id AND pa.account_id = g.account_id AND (tp.expires_at = 0 OR tp.expires_at > ?))`

// grantLiveSQL is true while grant g is within its end time and, when pool
// bound, still covered. It takes two parameters: now, now.
const grantLiveSQL = `((g.ends_at = 0 OR g.ends_at > ?) AND (g.via_pool = 0 OR ` + poolCoverSQL + `))`

type queryRower interface {
	QueryRow(string, ...any) *sql.Row
}

// effectivePoolExpiryTx reports whether any unexpired pool of tenantID covers
// accountID and, if so, the widest expiry among them (0 = permanent).
func effectivePoolExpiryTx(q queryRower, tenantID, accountID string, now int64) (hasActivePool bool, maxExp int64, err error) {
	var n, permanent int64
	err = q.QueryRow(
		`SELECT count(*), COALESCE(MAX(tp.expires_at = 0), 0), COALESCE(MAX(tp.expires_at), 0)
		 FROM tenant_pools tp JOIN pool_accounts pa ON pa.pool_id = tp.pool_id
		 WHERE tp.tenant_id = ? AND pa.account_id = ? AND (tp.expires_at = 0 OR tp.expires_at > ?)`,
		tenantID, accountID, now,
	).Scan(&n, &permanent, &maxExp)
	if err != nil || n == 0 {
		return false, 0, err
	}
	if permanent != 0 {
		return true, 0, nil
	}
	return true, maxExp, nil
}

// GrantTerm describes how long a new grant lasts.
type GrantTerm struct {
	// DispatchAllowed rechecks scheduler authorization after potentially slow
	// upstream rotation, inside the grant transaction. Must not access SQLite.
	DispatchAllowed func(DispatchState) bool
	// Minutes is the custom duration (1..43200), ignored when FollowPoolExpiry is set.
	Minutes int
	// FollowPoolExpiry ends the grant together with the tenant's covering pools.
	FollowPoolExpiry bool
	// ForceDirect creates a standalone grant (via_pool=0) even if the account
	// also appears in a tenant pool (used by single-account access mode).
	ForceDirect bool
}

func (t GrantTerm) checkDispatch(tx *sql.Tx, id string) error {
	if t.DispatchAllowed == nil {
		return nil
	}
	d, err := dispatchState(tx, id)
	if err != nil {
		return err
	}
	if !t.DispatchAllowed(d) {
		return ErrForbidden
	}
	return nil
}

func (t GrantTerm) validate() error {
	if t.FollowPoolExpiry {
		return nil
	}
	if t.Minutes < 1 || t.Minutes > 43200 {
		return fmt.Errorf("%w: 授权时长须为 1 分钟至 30 天", ErrInvalid)
	}
	return nil
}

func (t GrantTerm) label() string {
	if t.FollowPoolExpiry {
		return "跟随号池到期"
	}
	return fmt.Sprintf("%d分钟", t.Minutes)
}

// resolveGrantTermTx decides whether a new grant is pool bound and when it ends.
// Tenant self-service requires a valid covering pool. A platform administrator
// assigning an account outside the tenant's valid pools issues an explicit
// cross-pool grant (via_pool=0) that pool changes never reclaim.
func resolveGrantTermTx(q queryRower, tenantID, accountID, scopeTenantID string, term GrantTerm, now int64) (viaPool bool, endsAt int64, err error) {
	if err := term.validate(); err != nil {
		return false, 0, err
	}
	if err := requireActiveTenantTx(q, tenantID); err != nil {
		return false, 0, err
	}
	if term.ForceDirect && scopeTenantID == "" && !term.FollowPoolExpiry {
		return false, now + int64(term.Minutes)*60, nil
	}
	viaPool, effExp, err := effectivePoolExpiryTx(q, tenantID, accountID, now)
	if err != nil {
		return false, 0, err
	}
	if scopeTenantID != "" && !viaPool {
		return false, 0, fmt.Errorf("%w: 该账号不在本租户的有效账号池中或所属号池已过期", ErrForbidden)
	}
	if term.FollowPoolExpiry {
		if !viaPool {
			return false, 0, fmt.Errorf("%w: 该账号不在租户的有效号池中，无法跟随号池到期，请指定授权时长", ErrInvalid)
		}
		return true, effExp, nil
	}
	endsAt = now + int64(term.Minutes)*60
	if viaPool && effExp > 0 && endsAt > effExp {
		endsAt = effExp
	}
	return viaPool, endsAt, nil
}

// grantStillLiveTx reports whether g is within its end time and, when pool
// bound, still covered by a valid tenant pool.
func grantStillLiveTx(q queryRower, g Grant, now int64) (bool, error) {
	if g.EndsAt > 0 && g.EndsAt <= now {
		return false, nil
	}
	if !g.ViaPool {
		return true, nil
	}
	has, _, err := effectivePoolExpiryTx(q, g.TenantID, g.AccountID, now)
	return has, err
}

// reconcilePoolGrantsTx realigns open pool-bound grants with the current pool
// expiries, optionally scoped to a tenant and/or account. Follow grants track
// the covering expiry; custom-duration grants are only lowered to it. It bumps
// grant_seq and returns the devices whose grants changed. Leases already
// returning are left alone. Grants without any
// valid pool are left for ExpireGrants, which reclaims them by protocol
// (Mode A wipe, Mode B two-phase return).
func reconcilePoolGrantsTx(tx *sql.Tx, tenantID, accountID string, now int64) ([]string, error) {
	rows, err := tx.Query(
		`SELECT id, tenant_id, account_id, device_id, ends_at, follow_pool_expiry FROM grants
		 WHERE via_pool = 1 AND status IN ('active','standby')
		   AND (? = '' OR tenant_id = ?) AND (? = '' OR account_id = ?)`,
		tenantID, tenantID, accountID, accountID,
	)
	if err != nil {
		return nil, err
	}
	var open []Grant
	for rows.Next() {
		var g Grant
		if err := rows.Scan(&g.ID, &g.TenantID, &g.AccountID, &g.DeviceID, &g.EndsAt, &g.FollowPoolExpiry); err != nil {
			rows.Close()
			return nil, err
		}
		open = append(open, g)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var devices []string
	seen := map[string]bool{}
	for _, g := range open {
		if g.EndsAt > 0 && g.EndsAt <= now {
			continue
		}
		has, effExp, err := effectivePoolExpiryTx(tx, g.TenantID, g.AccountID, now)
		if err != nil {
			return nil, err
		}
		if !has {
			continue
		}
		endsAt := g.EndsAt
		if g.FollowPoolExpiry {
			endsAt = effExp
		} else if effExp > 0 && (endsAt == 0 || endsAt > effExp) {
			endsAt = effExp
		}
		if endsAt == g.EndsAt {
			continue
		}
		if _, err := tx.Exec(`UPDATE grants SET ends_at=? WHERE id=?`, endsAt, g.ID); err != nil {
			return nil, err
		}
		if err := bumpDevice(tx, g.DeviceID); err != nil {
			return nil, err
		}
		if !seen[g.DeviceID] {
			seen[g.DeviceID] = true
			devices = append(devices, g.DeviceID)
		}
	}
	return devices, nil
}
