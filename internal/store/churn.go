package store

import (
	"context"
	"database/sql"
	"errors"
)

const churnSchema = `
CREATE TABLE IF NOT EXISTS churn_contacts (
 tenant_id TEXT PRIMARY KEY REFERENCES tenants(id) ON DELETE CASCADE,
 mark TEXT NOT NULL,
 contacted_at INTEGER NOT NULL,
 until_at INTEGER NOT NULL
);`

// ChurnFacts contains only the evidence needed to decide whether to follow up.
// Read it again in the audit transaction so a concurrent order or mark wins.
type ChurnFacts struct {
	ID, Name, Order, Plan, Mark                       string
	Contacted, Until, Start, End, Since, Seen, Expiry int64
	First, SignedIn, HasDevice, Blocked, Renewed      bool
	Errors, Renewals                                  int
}

func (s *Store) ChurnIDs(ctx context.Context, after string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM tenants WHERE id`+customerTenant+` AND id>? ORDER BY id LIMIT 64`, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Store) ChurnFacts(ctx context.Context, id string, now int64) (ChurnFacts, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return ChurnFacts{}, err
	}
	defer tx.Rollback()
	return churnFacts(ctx, tx, id, now)
}

type followOrder struct {
	id, parent, plan, card, status string
	paid, start, end, closed       int64
	replaced                       bool
}

func churnFacts(ctx context.Context, tx *sql.Tx, id string, now int64) (f ChurnFacts, err error) {
	err = tx.QueryRowContext(ctx, `SELECT t.id,t.name,t.status!='active' OR t.user_kind!='exclusive',
 coalesce(c.mark,''),coalesce(c.contacted_at,0),coalesce(c.until_at,0)
 FROM tenants t LEFT JOIN churn_contacts c ON c.tenant_id=t.id WHERE t.id=?`, id).Scan(&f.ID, &f.Name, &f.Blocked, &f.Mark, &f.Contacted, &f.Until)
	if errors.Is(err, sql.ErrNoRows) {
		return ChurnFacts{Blocked: true}, nil
	}
	if err != nil {
		return f, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,parent_id,plan,card_id,status,paid_at,started_at,ends_at,closed_at,
 status IN ('queued','aftersale') OR (status='active' AND (paused_at>0 OR reissue=1)) OR help!='',
 effect IN ('exclusive','exclusive_renew'), cash+bonus>refunded_cash+refunded_bonus,
 last_card_id!='' OR auto_replaced=1
 FROM shop_orders WHERE tenant_id=? ORDER BY seq DESC LIMIT 257`, id)
	if err != nil {
		return f, err
	}
	defer rows.Close()
	var orders []followOrder
	var last, active followOrder
	var latestRefundStart int64
	delivered, count := 0, 0
	for rows.Next() {
		var o followOrder
		var block, exclusive, paid bool
		if err = rows.Scan(&o.id, &o.parent, &o.plan, &o.card, &o.status, &o.paid, &o.start, &o.end, &o.closed, &block, &exclusive, &paid, &o.replaced); err != nil {
			return f, err
		}
		count++
		if count > 256 {
			return ChurnFacts{ID: id, Name: f.Name, Blocked: true, Mark: f.Mark, Contacted: f.Contacted, Until: f.Until}, nil
		}
		f.Blocked = f.Blocked || block
		if !exclusive {
			continue
		}
		if o.start > 0 {
			delivered++
			if o.status == OrderRefunded {
				latestRefundStart = max(latestRefundStart, o.start)
			}
		}
		if !paid || o.status == OrderCancelled || o.status == OrderRefunded {
			continue
		}
		orders = append(orders, o)
		if o.status == OrderActive {
			f.Blocked = f.Blocked || active.id != "" || o.end <= now || o.start <= 0
			active = o
		}
		if o.status == OrderEnded && o.end == o.closed && o.end <= now && o.end > last.end && o.start > 0 {
			last = o
		}
	}
	if err = rows.Err(); err != nil {
		return f, err
	}
	if last.id != "" {
		f.Expiry = last.end
		for _, o := range orders {
			// Old renewals extended their parent in place. A queued renewal
			// has no start yet and still counts as paid.
			if o.id == last.id || (o.parent == last.id && o.start > 0 && o.start < last.end) {
				continue
			}
			if o.parent == last.id || o.paid >= last.end {
				f.Renewed = true
			}
			if active.id == "" && o.start > last.start {
				f.Blocked = true
			}
		}
	}
	if f.Blocked || f.Until > now {
		return f, nil
	}
	target := active
	if target.id == "" {
		// Older expiries can still contribute to the month, but don't need
		// a search through later account transfers.
		if last.id == "" || f.Renewed || latestRefundStart > last.start || now-last.end > 30*86400 {
			return f, nil
		}
		target = last
	}
	f.Order, f.Plan, f.Start, f.Since, f.End = target.id, target.plan, target.start, target.start, target.end
	if target.replaced && active.id != "" {
		// Reissues keep the original order start. Restart the grace period,
		// but keep the history for usage and successful sign-ins.
		err = tx.QueryRowContext(ctx, `SELECT coalesce((SELECT service_started_at FROM exclusive_accounts WHERE id=? AND tenant_id=?),0)`, target.card, id).Scan(&f.Start)
		if err != nil {
			return f, err
		}
		if f.Start <= 0 || now-f.Start < 3*86400 {
			f.Blocked = true
			return f, nil
		}
	}
	f.First = delivered == 1 && target.parent == ""
	// Follow only a continuous chain of actually delivered renewals.
	for target.parent != "" {
		var prev followOrder
		for _, o := range orders {
			if o.id == target.parent {
				prev = o
				break
			}
		}
		if prev.start <= 0 || prev.start >= target.start || prev.closed != prev.end || prev.end != target.start {
			break
		}
		f.Since = prev.start
		f.Renewals++
		target = prev
	}
	if active.id == "" {
		// A manually assigned card can outlast the last paid service,
		// even when both have expired by the time this scan runs.
		// Moves preserve the service dates as UTC RFC3339 strings. Restrict
		// the indexed search to moves after expiry and exclude this order's card.
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM exclusive_accounts WHERE tenant_id=?1 AND ends_at>?2
 UNION ALL
 SELECT 1 FROM account_deletions WHERE deleted_at>?2 AND account_id<>?3
 AND json_extract(impact_json,'$.ownerId')=?1 AND json_extract(impact_json,'$.movedTo') IS NOT NULL
 AND json_extract(impact_json,'$.serviceStartedAt')>?4 AND json_extract(impact_json,'$.serviceEndsAt')>?5
)`, id, last.end, last.card, FormatTime(last.start), FormatTime(last.end)).Scan(&f.Blocked)
		return f, err
	}
	var cards int
	var validCard bool
	err = tx.QueryRowContext(ctx, `SELECT count(*),coalesce(max(id=? AND fault='' AND needs_relogin=0 AND ends_at=?),0)
 FROM exclusive_accounts WHERE tenant_id=? AND ends_at>?`, active.card, active.end, id, now).Scan(&cards, &validCard)
	if err != nil {
		return f, err
	}
	f.Blocked = cards != 1 || !validCard
	if f.Blocked {
		return f, nil
	}
	// The first active event after the last pause is the recovery. Later
	// help replies also carry the active status and must not reset the clock.
	err = tx.QueryRowContext(ctx, `SELECT coalesce((
 SELECT at FROM shop_order_events WHERE order_id=?1 AND status='active'
 AND id>(SELECT max(id) FROM shop_order_events WHERE order_id=?1 AND status='aftersale')
 ORDER BY id LIMIT 1), 0)>?2`, active.id, now-3*86400).Scan(&f.Blocked)
	if err != nil || f.Blocked {
		return f, err
	}
	err = tx.QueryRowContext(ctx, `SELECT count(*)>0,coalesce(max(CASE WHEN status='active' THEN max(last_seen_at,last_client_seen_at) ELSE 0 END),0)
 FROM devices WHERE tenant_id=?`, id).Scan(&f.HasDevice, &f.Seen)
	if err != nil || !f.First || !f.HasDevice {
		return f, err
	}
	// A card may have been verified in stock. Only evidence on this customer's
	// computers counts, including an acknowledged delivery on older clients.
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM devices d WHERE d.tenant_id=?1 AND (
 EXISTS(SELECT 1 FROM exclusive_logins l WHERE l.device_id=d.id AND l.tenant_id=?1 AND l.created_at>=?2)
 OR EXISTS(SELECT 1 FROM grants g WHERE g.device_id=d.id AND g.tenant_id=?1 AND g.last_ack_at>=?2)))`, id, f.Since).Scan(&f.SignedIn)
	if err != nil || f.SignedIn {
		return f, err
	}
	err = tx.QueryRowContext(ctx, `SELECT count(*) FROM devices d JOIN client_reports r ON r.device_id=d.id
 WHERE d.tenant_id=?1 AND r.tenant_id=?1 AND r.verified=1 AND r.kind='error' AND r.category='login' AND r.created_at>=?2`, id, f.Start).Scan(&f.Errors)
	return f, err
}

func (s *Store) ChurnDevice(ctx context.Context, id, device string, since int64) (bool, error) {
	var ok bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM devices WHERE id=? AND tenant_id=? AND status='active' AND dispatch_enabled=1 AND max(last_seen_at,last_client_seen_at)>=?)`, device, id, since).Scan(&ok)
	return ok, err
}

// Contact and audit entries commit together. A unique mark prevents an old
// undo from clearing a second contact, even within the same second.
func (s *Store) ChurnAction(ctx context.Context, f ChurnFacts, actor, action string) (ChurnFacts, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return f, err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	current, err := churnFacts(ctx, tx, f.ID, now)
	if err != nil {
		return f, err
	}
	if current != f || f.ID == "" {
		return f, ErrConflict
	}
	switch action {
	case "undo":
		if f.Until <= now || f.Mark == "" {
			return f, ErrConflict
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM churn_contacts WHERE tenant_id=? AND mark=?", f.ID, f.Mark)
		f.Mark, f.Contacted, f.Until = "", 0, 0
	case "mark":
		if f.Blocked || f.Order == "" || f.Until > now {
			return f, ErrConflict
		}
		f.Mark, f.Contacted, f.Until = NewID("visit"), now, now+14*86400
		_, err = tx.ExecContext(ctx, `INSERT INTO churn_contacts(tenant_id,mark,contacted_at,until_at) VALUES(?,?,?,?)
 ON CONFLICT(tenant_id) DO UPDATE SET mark=excluded.mark,contacted_at=excluded.contacted_at,until_at=excluded.until_at`, f.ID, f.Mark, f.Contacted, f.Until)
	default:
		return f, ErrInvalid
	}
	if err != nil {
		return f, err
	}
	if err = s.recordAuditTx(tx, "", actor, "churn."+action, "tenant", f.ID, "", now); err != nil {
		return f, err
	}
	return f, tx.Commit()
}
