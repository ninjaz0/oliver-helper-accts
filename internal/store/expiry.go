package store

import "database/sql"

// ExpireGrants classifies each grant exactly once under a single write lock.
// A grant expires when its end time passes (ends_at = 0 is permanent), its
// tenant is suspended, or, for pool-bound grants, no unexpired tenant pool
// covers its account any more. Cross-pool grants issued explicitly by the
// platform (via_pool = 0) are not affected by pool changes.
// Undelivered leases are reclaimed locally and need no device notification.
func (s *Store) ExpireGrants(offlineThresholdSec int64) (expiredShares, returningLeases, lostLeases []Grant, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, nil, nil, err
	}
	defer tx.Rollback()
	expiredShares, returningLeases, lostLeases, events, err := s.expireTx(tx, s.now().Unix(), offlineThresholdSec, "")
	if err != nil {
		return nil, nil, nil, err
	}
	if err = s.commitTx(tx, events...); err != nil {
		return nil, nil, nil, err
	}
	return
}

// expireTx is the only expiry decision. A contact limits the scan to its own
// device, before writing any evidence of that contact. events lists the
// closed grants for OnGrantActivity (nil without a hook); the caller reports
// them only after its transaction commits.
func (s *Store) expireTx(tx *sql.Tx, now, offlineThresholdSec int64, deviceID string) (expiredShares, returningLeases, lostLeases []Grant, events []GrantActivityEvent, err error) {
	filter := ""
	args := []any{now, now, offlineThresholdSec, now - offlineThresholdSec, now - offlineThresholdSec}
	if deviceID != "" {
		filter = " AND g.device_id=?"
		args = append(args, deviceID)
	}

	rows, err := tx.Query(`WITH candidates AS (SELECT g.id, g.tenant_id, g.account_id, g.device_id, g.kind, g.status, g.starts_at, g.ends_at,
		g.last_ack_generation, g.last_push_at, g.created_at,
		((g.ends_at>0 AND g.ends_at<=?) OR t.status<>'active' OR (g.via_pool=1 AND NOT `+poolCoverSQL+`)) AS expired,
		(g.kind='lease' AND ?>0 AND g.starts_at<? AND d.last_seen_at<?) AS offline
		FROM grants g JOIN tenants t ON t.id=g.tenant_id JOIN devices d ON d.id=g.device_id
		WHERE g.status IN ('active','standby','returning')`+filter+`)
		SELECT * FROM candidates WHERE expired OR offline OR status='returning'`, args...)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	var affected []Grant
	for rows.Next() {
		var g Grant
		var expired, offline bool
		if err := rows.Scan(&g.ID, &g.TenantID, &g.AccountID, &g.DeviceID, &g.Kind, &g.Status,
			&g.StartsAt, &g.EndsAt, &g.LastAckGeneration, &g.LastPushAt, &g.CreatedAt, &expired, &offline); err != nil {
			rows.Close()
			return nil, nil, nil, nil, err
		}
		g.PreviousStatus = g.Status
		switch {
		case g.Kind == GrantShare:
			g.Status = GrantStatusExpired
			expiredShares = append(expiredShares, g)
		case g.LastAckGeneration == 0 && g.LastPushAt == 0 && (expired || offline):
			g.Status = GrantStatusExpired
		case offline:
			g.Status = GrantStatusRevoked
			lostLeases = append(lostLeases, g)
		default:
			alreadyReturning := g.Status == GrantStatusReturning
			g.Status = GrantStatusReturning
			returningLeases = append(returningLeases, g)
			if alreadyReturning {
				continue
			}
		}
		affected = append(affected, g)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, nil, nil, err
	}
	trackActivity := s.grantActivityEnabled()
	for _, g := range affected {
		if trackActivity && g.Status != GrantStatusReturning {
			// Expired grants and lost (offline) leases are both closed here.
			events = append(events, grantEvent(g, g.Status))
		}
		outcome, closed := g.Status, now
		if g.Status == GrantStatusReturning {
			outcome, closed = "", 0
		} else if g.Status == GrantStatusRevoked {
			outcome = ModeLeaseLost
		}
		if err := requireOne(tx.Exec(`UPDATE grants SET status=?,return_outcome=?,closed_at=? WHERE id=?`, g.Status, outcome, closed, g.ID)); err != nil {
			return nil, nil, nil, nil, err
		}
		if err := bumpDevice(tx, g.DeviceID); err != nil {
			return nil, nil, nil, nil, err
		}
		var action string
		switch {
		case g.Kind == GrantShare:
			action = "共享授权到期、号池失效或租户停用"
			_, err = tx.Exec(`UPDATE accounts SET mode='idle', updated_at=? WHERE id=? AND mode='shared'
				AND NOT EXISTS(SELECT 1 FROM grants WHERE account_id=? AND kind='share' AND status IN ('active','standby'))`, now, g.AccountID, g.AccountID)
		case g.Status == GrantStatusReturning:
			action = "发起租约归还"
		default:
			mode, owner, reason := ModeIdle, RefreshOwnerServer, ""
			action = "未送达租约已收回"
			if g.Status == GrantStatusRevoked {
				action = "租约设备失联告警"
				mode, owner, reason = ModeLeaseLost, RefreshOwnerNone, "租约设备长时间离线失联，请重新登录并吊销旧凭据"
			}
			err = requireOne(tx.Exec(`UPDATE accounts SET mode=?, refresh_owner=?, last_error=?, updated_at=?
				WHERE id=? AND mode='leased' AND refresh_owner=?`, mode, owner, reason, now, g.AccountID, DeviceOwner(g.DeviceID)))
		}
		if err != nil {
			return nil, nil, nil, nil, err
		}
		if err := s.recordAuditTx(tx, g.TenantID, "scheduler", action, "grant", g.ID, g.AccountID, now); err != nil {
			return nil, nil, nil, nil, err
		}
	}
	return expiredShares, returningLeases, lostLeases, events, nil
}
