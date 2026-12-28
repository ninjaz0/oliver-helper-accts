package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/badges"
)

const badgeSchema = `
CREATE TABLE IF NOT EXISTS badge_progress (
 tenant_id TEXT PRIMARY KEY REFERENCES tenants(id) ON DELETE CASCADE,
 checked_at INTEGER NOT NULL DEFAULT 0,
 notify INTEGER NOT NULL DEFAULT 1,
 tokens INTEGER NOT NULL DEFAULT 0,
 days INTEGER NOT NULL DEFAULT 0,
 streak INTEGER NOT NULL DEFAULT 0,
 last_day TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS badge_awards (
 tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
 badge TEXT NOT NULL,
 day TEXT NOT NULL,
 pending INTEGER NOT NULL,
 PRIMARY KEY(tenant_id,badge)
);
`

const badgeModeSQL = "COALESCE((SELECT CAST(value AS TEXT) FROM meta WHERE key='badge_mode'),'off')"
const badgeAudience = "t.id" + customerTenant + " AND t.status='active' AND (" + badgeModeSQL + "='all' OR (" + badgeModeSQL + "='test' AND t.insider=1))"

func (s *Store) BadgeMode() (string, error) {
	var mode string
	err := s.db.QueryRow("SELECT " + badgeModeSQL).Scan(&mode)
	return mode, err
}

func (s *Store) SetBadgeMode(mode, actor string) error {
	label, ok := map[string]string{"off": "关闭", "test": "内测", "all": "全部"}[mode]
	if !ok {
		return ErrInvalid
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	_, err = tx.Exec(`INSERT OR REPLACE INTO meta(key,value) VALUES('badge_mode',?),('badge_since',?)`, mode, now)
	if err != nil {
		return err
	}
	if err = s.recordAuditTx(tx, "", actor, "badges.mode", "badges", "", label, now); err != nil {
		return err
	}
	return tx.Commit()
}

// BadgeBatch walks the tenant index in bounded batches. checked_at and the
// awards commit together, so restarting can safely skip recently finished work.
func (s *Store) BadgeBatch(ctx context.Context, after string) ([]string, error) {
	var mode string
	if err := s.db.QueryRowContext(ctx, "SELECT "+badgeModeSQL).Scan(&mode); err != nil || mode == "off" {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT t.id FROM tenants t LEFT JOIN badge_progress b ON b.tenant_id=t.id
 WHERE t.id>? AND `+badgeAudience+` AND COALESCE(b.checked_at,0)<=? ORDER BY t.id LIMIT 16`, after, s.Now().Add(-time.Minute).Unix())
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

const badgeAck = `EXISTS(SELECT 1 FROM devices d JOIN grants g ON g.device_id=d.id
 WHERE d.tenant_id=t.id AND g.tenant_id=t.id AND last_ack_at>0 AND last_ack_generation>0)`
const badgeRenewal = `COALESCE((SELECT MIN(started_at) FROM shop_orders WHERE tenant_id=t.id AND effect='exclusive_renew'
 AND parent_id<>'' AND started_at>0 AND started_at<=?1 AND status IN ('active','aftersale','ended')),0)`

// Test for changes before taking the main database's immediate write lock.
// The three milestones can become due without a usage event. A new rollout
// also needs one silent pass, even if all the previous awards still match.
func (s *Store) badgeChanged(ctx context.Context, id string, result badges.Result) (bool, error) {
	var progress badges.Progress
	var due bool
	var keys string
	now := s.Now().In(badges.Beijing)
	err := s.db.QueryRowContext(ctx, `SELECT b.tokens,b.days,b.streak,b.last_day,
 COALESCE((SELECT group_concat(badge) FROM badge_awards WHERE tenant_id=t.id),''),
 CASE
 WHEN b.checked_at=0 OR b.checked_at<(SELECT value FROM meta WHERE key='badge_since') THEN 1
 WHEN t.created_at>0 AND t.created_at<=?3 AND NOT EXISTS(SELECT 1 FROM badge_awards WHERE tenant_id=t.id AND badge='rabbit') THEN 1
 WHEN NOT EXISTS(SELECT 1 FROM badge_awards WHERE tenant_id=t.id AND badge='sail') AND `+badgeAck+` THEN 1
 WHEN NOT EXISTS(SELECT 1 FROM badge_awards WHERE tenant_id=t.id AND badge='book') AND `+badgeRenewal+`>0 THEN 1
 ELSE 0 END
 FROM tenants t JOIN badge_progress b ON b.tenant_id=t.id WHERE t.id=?2`,
		now.Unix(), id, now.AddDate(0, 0, -badges.Anniversary).Unix()).
		Scan(&progress.Tokens, &progress.Days, &progress.Streak, &progress.Last, &keys, &due)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil || due || result.Progress != progress {
		return true, err
	}
	earned := strings.Split(keys, ",")
	for _, award := range result.Awards {
		if !slices.Contains(earned, award.ID) {
			return true, nil
		}
	}
	return false, nil
}

// SaveBadges runs after the usage read has finished, never holding both
// databases. Only successful device acknowledgements and started terms count.
func (s *Store) SaveBadges(ctx context.Context, id string, result badges.Result) error {
	if changed, err := s.badgeChanged(ctx, id, result); err != nil || !changed {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var created, since, checked, renewed int64
	var notify, applied bool
	now := s.Now().In(badges.Beijing)
	err = tx.QueryRowContext(ctx, `SELECT t.created_at,(SELECT value FROM meta WHERE key='badge_since'),
 COALESCE(b.checked_at,0),COALESCE(b.notify,1),
 `+badgeAck+`,`+badgeRenewal+`
 FROM tenants t LEFT JOIN badge_progress b ON b.tenant_id=t.id WHERE t.id=?2 AND `+badgeAudience, now.Unix(), id).Scan(&created, &since, &checked, &notify, &applied, &renewed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// The last acknowledgement proves use, but does not date the first one.
	if applied {
		result.Awards = append(result.Awards, badges.Award{ID: "sail"})
	}
	anniversary := time.Unix(created, 0).In(badges.Beijing).AddDate(0, 0, badges.Anniversary)
	if created > 0 && !now.Before(anniversary) {
		result.Awards = append(result.Awards, badges.Award{ID: "rabbit", Date: anniversary.Format(time.DateOnly)})
	}
	if renewed > 0 {
		result.Awards = append(result.Awards, badges.Award{ID: "book", Date: time.Unix(renewed, 0).In(badges.Beijing).Format(time.DateOnly)})
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO badge_progress(tenant_id,checked_at,tokens,days,streak,last_day) VALUES(?,?,?,?,?,?)
 ON CONFLICT(tenant_id) DO UPDATE SET checked_at=excluded.checked_at,tokens=excluded.tokens,
 days=excluded.days,streak=excluded.streak,last_day=excluded.last_day`, id, now.Unix(), result.Tokens, result.Days, result.Streak, result.Last)
	if err != nil {
		return err
	}
	pending := notify && (checked >= since || created > since)
	for _, award := range result.Awards {
		if _, err = tx.ExecContext(ctx, `INSERT INTO badge_awards(tenant_id,badge,day,pending) VALUES(?,?,?,?) ON CONFLICT DO NOTHING`, id, award.ID, award.Date, pending); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type BadgeAlbum struct {
	Enabled   bool           `json:"enabled"`
	Ready     bool           `json:"ready"`
	Notify    bool           `json:"notify"`
	Renewable bool           `json:"renewable"`
	Remaining int            `json:"remaining"`
	Pending   bool           `json:"pending"`
	Awards    []badges.Award `json:"awards"`
	badges.Progress
}

func (s *Store) Badges(id string) (BadgeAlbum, error) {
	var a BadgeAlbum
	now := s.Now().In(badges.Beijing)
	var created int64
	// One snapshot for eligibility, progress and earned pins. No ledger access.
	rows, err := s.db.Query(`SELECT t.created_at,COALESCE(b.checked_at,0)>0,COALESCE(b.notify,1),COALESCE(b.tokens,0),
 COALESCE(b.days,0),COALESCE(b.streak,0),COALESCE(b.last_day,''),COALESCE(w.badge,''),COALESCE(w.day,''),COALESCE(w.pending,0)
 FROM tenants t LEFT JOIN badge_progress b ON b.tenant_id=t.id LEFT JOIN badge_awards w ON w.tenant_id=t.id
 WHERE t.id=? AND `+badgeAudience, id)
	if err != nil {
		return a, err
	}
	defer rows.Close()
	for rows.Next() {
		var w badges.Award
		var pending bool
		if err = rows.Scan(&created, &a.Ready, &a.Notify, &a.Tokens, &a.Days, &a.Streak, &a.Last, &w.ID, &w.Date, &pending); err != nil {
			return BadgeAlbum{}, err
		}
		a.Enabled = true
		if w.ID != "" {
			a.Awards = append(a.Awards, w)
		}
		a.Pending = a.Pending || pending
	}
	if err = rows.Err(); err != nil || !a.Enabled {
		return a, err
	}
	a.Pending = a.Pending && a.Notify && !badges.Night(now)
	if a.Last < now.AddDate(0, 0, -1).Format(time.DateOnly) {
		a.Streak = 0
	}
	a.Remaining = max(0, badges.Anniversary-int((now.Unix()-created)/86400))
	// A paid renewal disappears from RenewableCards until its new term starts.
	// Keep the locked badge visible even if sales have since been paused.
	err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM shop_orders WHERE tenant_id=?
 AND effect='exclusive_renew' AND parent_id<>'' AND
 (status='queued' OR (status IN ('active','aftersale') AND started_at>?)))`, id, now.Unix()).Scan(&a.Renewable)
	if err != nil || a.Renewable {
		return a, err
	}
	cards, err := s.RenewableCards(id)
	if err == nil && len(cards) > 0 {
		var settings ShopSettings
		settings, err = s.ShopSettings()
		a.Renewable = err == nil && !settings.Paused
	}
	return a, err
}

// nil means claim the pending batch. Toggling notifications also discards
// any backlog so re-enabling never replays it, even from another tab.
func (s *Store) UpdateBadgeNotifications(id string, notify *bool) ([]string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var enabled bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM tenants t WHERE t.id=? AND `+badgeAudience+`)`, id).Scan(&enabled); err != nil {
		return nil, err
	}
	if !enabled {
		return nil, ErrForbidden
	}
	if notify != nil {
		if _, err = tx.Exec(`INSERT INTO badge_progress(tenant_id,notify) VALUES(?,?) ON CONFLICT(tenant_id) DO UPDATE SET notify=excluded.notify`, id, *notify); err != nil {
			return nil, err
		}
	} else if badges.Night(s.Now()) {
		return nil, nil
	}
	rows, err := tx.Query(`UPDATE badge_awards SET pending=0 WHERE tenant_id=? AND pending=1 RETURNING badge`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var key string
		if err = rows.Scan(&key); err != nil {
			return nil, err
		}
		if notify == nil {
			ids = append(ids, key)
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return ids, tx.Commit()
}
