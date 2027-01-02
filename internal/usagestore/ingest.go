package usagestore

import (
	"database/sql"
	"errors"
	"strings"

	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

// Rejection reasons returned per event in UsageBatchResponse.Rejected.
const (
	RejectInvalidEvent       = "invalid_event"
	RejectTenantErased       = "tenant_erased"
	RejectBeforeKeyEffective = "before_key_effective"
	RejectOutOfWindow        = "out_of_window"
	RejectUnknownGrant       = "unknown_grant"
	RejectOutsideGrantWindow = "outside_grant_window"
)

const (
	futureSkewMs int64 = 5 * 60 * 1000
	grantGraceMs int64 = 120_000
	retentionMs  int64 = int64(usage.RetentionDays) * 24 * 3600 * 1000
)

// GrantAuth is the authorization snapshot of one grant, looked up by the
// caller from accts.db (grant.device_id == authenticated device) before the
// batch is ingested.
type GrantAuth struct {
	AccountID    string
	Kind         string
	PoolID       string
	ActiveFromMs int64      // actual activation, 0 = never activated
	ActiveToMs   int64      // exclusive, 0 = still active
	ActiveRanges [][2]int64 // optional half-open intervals superseding ActiveFromMs/ActiveToMs
	StartsAt     int64      // unix seconds
	EndsAt       int64      // unix seconds (0 = permanent)
	ClosedAt     int64      // unix seconds (0 = still open)
}

type bucketKey struct {
	hourUTC   int64
	accountID string
	deviceID  string
	model     string
	quality   int
}

type tokenSums struct {
	n, inp, cached, cacheWrite, outp, reasoning int64
}

func (t *tokenSums) add(o tokenSums, sign int64) {
	t.n += sign * o.n
	t.inp += sign * o.inp
	t.cached += sign * o.cached
	t.cacheWrite += sign * o.cacheWrite
	t.outp += sign * o.outp
	t.reasoning += sign * o.reasoning
}

func (t tokenSums) zero() bool { return t == tokenSums{} }

func emptyBatchResponse(keyVersion int) usage.UsageBatchResponse {
	return usage.UsageBatchResponse{
		Accepted:   []string{},
		Duplicate:  []string{},
		Rejected:   []usage.RejectedEvent{},
		KeyVersion: keyVersion,
	}
}

// IngestBatch idempotently records a batch of usage events for an
// authenticated (tenant, device). Every event gets exactly one verdict
// (accepted / duplicate / deferred / rejected). A bad event never fails the batch.
// grants maps grant id to its authorization snapshot; grants not present (or
// not owned by the device) are rejected as unknown_grant.
func (s *Store) IngestBatch(tenantID, deviceID string, req usage.UsageBatchRequest, grants map[string]GrantAuth) (usage.UsageBatchResponse, error) {
	keyVer, effFromMs := s.keyState()
	resp := emptyBatchResponse(keyVer)
	if strings.TrimSpace(tenantID) == "" || strings.TrimSpace(deviceID) == "" {
		return resp, errors.New("usagestore: tenant and device are required")
	}
	if deviceID == usage.ConflictDeviceID {
		return resp, errors.New("usagestore: reserved device id")
	}
	if req.KeyVersion != keyVer {
		resp.StaleKey = true
		return resp, nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return emptyBatchResponse(keyVer), err
	}
	defer tx.Rollback()

	var erasedBeforeMs int64
	err = tx.QueryRow("SELECT erased_before_ms FROM tenant_erasure_tombstones WHERE tenant_id = ?", tenantID).Scan(&erasedBeforeMs)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return emptyBatchResponse(keyVer), err
	}
	nowMs := s.Now().UnixMilli()
	minAllowedMs := nowMs - usage.AcceptWindowSeconds*1000
	maxAllowedMs := nowMs + futureSkewMs

	insert, err := tx.Prepare(`INSERT INTO usage_event(tenant_id, eid, device_id, account_id, grant_id, logged_ms, hour_utc, received_ms,
		model, service_tier, source, quality, semantics, key_version, inp, cached, cache_write, outp, reasoning, reported)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(tenant_id, eid) DO NOTHING RETURNING eid`)
	if err != nil {
		return emptyBatchResponse(keyVer), err
	}
	defer insert.Close()
	attribute, err := tx.Prepare(`INSERT INTO budget_attribution(tenant_id,eid,kind,pool_id,eligible) VALUES(?,?,?,?,?)`)
	if err != nil {
		return emptyBatchResponse(keyVer), err
	}
	defer attribute.Close()
	budgetChanged := false
	formalChanged := false

	// delta only ever holds credits (accepted events and _conflict
	// destinations). Debits of a cross-device migration are applied
	// immediately and guarded, so a credit is only made when its paired debit
	// actually succeeded and no bucket can go negative.
	delta := map[bucketKey]*tokenSums{}
	addDelta := func(k bucketKey, v tokenSums) {
		d := delta[k]
		if d == nil {
			d = &tokenSums{}
			delta[k] = d
		}
		d.add(v, 1)
	}
	flush := func() error {
		if err := flushBuckets(tx, tenantID, delta); err != nil {
			return err
		}
		clear(delta)
		return nil
	}
	reject := func(eid, reason string) {
		resp.Rejected = append(resp.Rejected, usage.RejectedEvent{EID: eid, Reason: reason})
	}

	for _, ev := range req.Events {
		if ev.Validate() != nil {
			reject(ev.EID, RejectInvalidEvent)
			continue
		}
		eid, err := usage.DecodeEID(ev.EID)
		if err != nil {
			reject(ev.EID, RejectInvalidEvent)
			continue
		}
		if erasedBeforeMs > 0 && ev.LoggedMs <= erasedBeforeMs {
			reject(ev.EID, RejectTenantErased)
			continue
		}
		if effFromMs > 0 && ev.LoggedMs < effFromMs {
			reject(ev.EID, RejectBeforeKeyEffective)
			continue
		}
		if ev.LoggedMs < minAllowedMs || ev.LoggedMs > maxAllowedMs {
			reject(ev.EID, RejectOutOfWindow)
			continue
		}
		g, ok := grants[ev.GrantID]
		if !ok || g.AccountID == "" {
			reject(ev.EID, RejectUnknownGrant)
			continue
		}
		if !withinGrant(g, ev.LoggedMs) {
			reject(ev.EID, RejectOutsideGrantWindow)
			continue
		}
		// A slightly fast device must retry when the event can be checked
		// against actual activation boundaries. Accepting it for reporting
		// here would reserve the EID permanently without charging the budget.
		if ev.LoggedMs > nowMs && g.Kind == "share" && ev.Quality == usage.QualityObservedHigh {
			resp.Deferred = append(resp.Deferred, ev.EID)
			continue
		}

		hourUTC := (ev.LoggedMs / 3_600_000) * 3600
		t := ev.Tokens
		vals := tokenSums{n: 1, inp: t.Input, cached: t.CachedInput, cacheWrite: t.CacheWriteInput, outp: t.Output, reasoning: t.ReasoningOutput}
		var returned []byte
		err = insert.QueryRow(tenantID, eid[:], deviceID, g.AccountID, ev.GrantID, ev.LoggedMs, hourUTC, nowMs,
			ev.Model, ev.ServiceTier, ev.Source, ev.Quality, ev.Semantics, keyVer,
			t.Input, t.CachedInput, t.CacheWriteInput, t.Output, t.ReasoningOutput, t.ReportedTotal).Scan(&returned)
		if err == nil {
			eligible := g.chargeable(ev, nowMs)
			if _, err := attribute.Exec(tenantID, eid[:], g.Kind, g.PoolID, eligible); err != nil {
				return emptyBatchResponse(keyVer), err
			}
			budgetChanged = budgetChanged || eligible
			formalChanged = formalChanged || ev.Quality == usage.QualityObservedHigh
			resp.Accepted = append(resp.Accepted, ev.EID)
			addDelta(bucketKey{hourUTC, g.AccountID, deviceID, ev.Model, ev.Quality}, vals)
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return emptyBatchResponse(keyVer), err
		}
		if err := s.handleDuplicate(tx, tenantID, deviceID, eid[:], g, ev, addDelta, flush); err != nil {
			return emptyBatchResponse(keyVer), err
		}
		resp.Duplicate = append(resp.Duplicate, ev.EID)
	}

	if err := flush(); err != nil {
		return emptyBatchResponse(keyVer), err
	}
	if budgetChanged {
		if err := bumpBudgetRevision(tx, tenantID); err != nil {
			return emptyBatchResponse(keyVer), err
		}
	}
	// Only a batch that actually synced something (accepted or already
	// known events) advances last_sync_at; an all-rejected batch does not.
	// The upsert also records the sync when the first batch arrives before
	// the device's first status report.
	if len(resp.Accepted)+len(resp.Duplicate) > 0 {
		nowSec := nowMs / 1000
		if _, err := tx.Exec(`INSERT INTO usage_device_status(device_id, tenant_id, collection_state, last_sync_at, updated_at)
			VALUES(?, ?, ?, ?, ?)
			ON CONFLICT(device_id) DO UPDATE SET last_sync_at = excluded.last_sync_at, updated_at = excluded.updated_at`,
			deviceID, tenantID, usage.StateActive, nowSec, nowSec); err != nil {
			return emptyBatchResponse(keyVer), err
		}
	}
	if err := tx.Commit(); err != nil {
		return emptyBatchResponse(keyVer), err
	}
	if formalChanged {
		s.badgeCache.Delete(tenantID)
	}
	return resp, nil
}

// Actual closure supersedes the scheduled end. The grace period applies to
// the event timestamp, independent of when a queued batch reaches the gateway.
func withinGrant(g GrantAuth, loggedMs int64) bool {
	if loggedMs < g.StartsAt*1000 {
		return false
	}
	upperSec := g.ClosedAt
	if upperSec == 0 {
		upperSec = g.EndsAt
	}
	return upperSec <= 0 || loggedMs <= upperSec*1000+grantGraceMs
}

type existingEvent struct {
	deviceID  string
	hourUTC   int64
	accountID string
	model     string
	quality   int
	vals      tokenSums
}

func (s *Store) handleDuplicate(tx *sql.Tx, tenantID, deviceID string, eid []byte, g GrantAuth, ev usage.WireUsageEvent,
	addDelta func(bucketKey, tokenSums), flush func() error) error {
	var ex existingEvent
	var deviceConflict int
	var loggedMs int64
	var tier, kind, pool string
	err := tx.QueryRow(`SELECT device_id, hour_utc, account_id, model, quality, inp, cached, cache_write, outp, reasoning, device_conflict,
		logged_ms, service_tier, COALESCE(a.kind,''), COALESCE(a.pool_id,'')
		FROM usage_event e LEFT JOIN budget_attribution a USING(tenant_id,eid)
		WHERE e.tenant_id = ? AND e.eid = ?`, tenantID, eid).Scan(
		&ex.deviceID, &ex.hourUTC, &ex.accountID, &ex.model, &ex.quality,
		&ex.vals.inp, &ex.vals.cached, &ex.vals.cacheWrite, &ex.vals.outp, &ex.vals.reasoning, &deviceConflict,
		&loggedMs, &tier, &kind, &pool)
	if err != nil {
		return err
	}
	t := ev.Tokens
	payloadMatch := ex.accountID == g.AccountID && ex.model == ev.Model && ex.quality == ev.Quality &&
		loggedMs == ev.LoggedMs && tier == ev.ServiceTier && kind == g.Kind && pool == g.PoolID &&
		ex.vals.inp == t.Input && ex.vals.cached == t.CachedInput && ex.vals.cacheWrite == t.CacheWriteInput &&
		ex.vals.outp == t.Output && ex.vals.reasoning == t.ReasoningOutput

	if ex.deviceID == deviceID {
		if !payloadMatch {
			_, err = tx.Exec("UPDATE usage_event SET payload_conflict = 1 WHERE tenant_id = ? AND eid = ?", tenantID, eid)
		}
		return err
	}
	if !payloadMatch {
		_, err = tx.Exec("UPDATE usage_event SET payload_conflict = 1, xdev_dup_count = xdev_dup_count + 1 WHERE tenant_id = ? AND eid = ?", tenantID, eid)
		return err
	}
	// Same payload from another device (e.g. a synced ~/.codex): migrate the
	// original device's bucket to _conflict exactly once (monotonic update).
	var orig existingEvent
	err = tx.QueryRow(`UPDATE usage_event SET device_conflict = 1, xdev_dup_count = xdev_dup_count + 1
		WHERE tenant_id = ? AND eid = ? AND device_id <> ? AND device_conflict = 0
		RETURNING device_id, hour_utc, account_id, model, quality, inp, cached, cache_write, outp, reasoning`,
		tenantID, eid, deviceID).Scan(&orig.deviceID, &orig.hourUTC, &orig.accountID, &orig.model, &orig.quality,
		&orig.vals.inp, &orig.vals.cached, &orig.vals.cacheWrite, &orig.vals.outp, &orig.vals.reasoning)
	switch {
	case err == nil:
		orig.vals.n = 1
		// The original may have been accepted earlier in this same batch:
		// make pending credits visible before debiting its bucket.
		if err := flush(); err != nil {
			return err
		}
		src := bucketKey{orig.hourUTC, orig.accountID, orig.deviceID, orig.model, orig.quality}
		debited, err := debitBucket(tx, tenantID, src, orig.vals)
		if err != nil {
			return err
		}
		if debited {
			addDelta(bucketKey{orig.hourUTC, orig.accountID, usage.ConflictDeviceID, orig.model, orig.quality}, orig.vals)
		}
		return nil
	case errors.Is(err, sql.ErrNoRows):
		_, err = tx.Exec("UPDATE usage_event SET xdev_dup_count = xdev_dup_count + 1 WHERE tenant_id = ? AND eid = ?", tenantID, eid)
		return err
	default:
		return err
	}
}

// debitBucket subtracts one event's tokens from bucket k only when the bucket
// still holds at least that much, and reports whether the debit happened. A
// missing or too-small bucket (e.g. already erased) is left untouched so the
// paired _conflict credit is skipped and totals never drift or go negative.
func debitBucket(tx *sql.Tx, tenantID string, k bucketKey, v tokenSums) (bool, error) {
	where := " WHERE tenant_id = ? AND hour_utc = ? AND account_id = ? AND device_id = ? AND model = ? AND quality = ?"
	res, err := tx.Exec(`UPDATE usage_hourly SET event_count = event_count - ?, inp = inp - ?, cached = cached - ?,
		cache_write = cache_write - ?, outp = outp - ?, reasoning = reasoning - ?`+where+`
		AND event_count >= ? AND inp >= ? AND cached >= ? AND cache_write >= ? AND outp >= ? AND reasoning >= ?`,
		v.n, v.inp, v.cached, v.cacheWrite, v.outp, v.reasoning,
		tenantID, k.hourUTC, k.accountID, k.deviceID, k.model, k.quality,
		v.n, v.inp, v.cached, v.cacheWrite, v.outp, v.reasoning)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		return false, err
	}
	if _, err := tx.Exec("DELETE FROM usage_hourly"+where+" AND event_count <= 0",
		tenantID, k.hourUTC, k.accountID, k.deviceID, k.model, k.quality); err != nil {
		return false, err
	}
	return true, nil
}

// flushBuckets applies accumulated (non-negative) credits to usage_hourly.
func flushBuckets(tx *sql.Tx, tenantID string, delta map[bucketKey]*tokenSums) error {
	for k, d := range delta {
		if d.zero() {
			continue
		}
		if d.n > 0 {
			if _, err := tx.Exec(`INSERT INTO usage_hourly(tenant_id, hour_utc, account_id, device_id, model, quality,
				event_count, inp, cached, cache_write, outp, reasoning) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)
				ON CONFLICT(tenant_id, hour_utc, account_id, device_id, model, quality) DO UPDATE SET
				event_count = event_count + excluded.event_count, inp = inp + excluded.inp, cached = cached + excluded.cached,
				cache_write = cache_write + excluded.cache_write, outp = outp + excluded.outp, reasoning = reasoning + excluded.reasoning`,
				tenantID, k.hourUTC, k.accountID, k.deviceID, k.model, k.quality,
				d.n, d.inp, d.cached, d.cacheWrite, d.outp, d.reasoning); err != nil {
				return err
			}
		}
	}
	return nil
}

// UpsertDeviceStatus records the coarse collection health of a device. When
// synced is true last_sync_at is set to now; otherwise it is preserved.
func (s *Store) UpsertDeviceStatus(tenantID, deviceID string, req usage.UsageStatusRequest, synced bool) error {
	if strings.TrimSpace(tenantID) == "" || strings.TrimSpace(deviceID) == "" {
		return errors.New("usagestore: tenant and device are required")
	}
	if deviceID == usage.ConflictDeviceID {
		return errors.New("usagestore: reserved device id")
	}
	if err := req.Validate(); err != nil {
		return err
	}
	nowMs := s.Now().UnixMilli()
	nowSec := nowMs / 1000
	var syncAt int64
	if synced {
		syncAt = nowSec
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`INSERT INTO usage_device_status(device_id, tenant_id, collection_state, collector_version, last_sync_at,
		covered_seconds_24h, gap_not_managed_min, gap_agent_down_min, oversize_lines, unknown_format, dropped_outbox, updated_at, status_reported_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(device_id) DO UPDATE SET tenant_id = excluded.tenant_id, collection_state = excluded.collection_state,
		collector_version = excluded.collector_version, status_reported_at = excluded.status_reported_at,
		last_sync_at = CASE WHEN excluded.last_sync_at > 0 THEN excluded.last_sync_at ELSE usage_device_status.last_sync_at END,
		covered_seconds_24h = excluded.covered_seconds_24h, gap_not_managed_min = excluded.gap_not_managed_min,
		gap_agent_down_min = excluded.gap_agent_down_min, oversize_lines = excluded.oversize_lines,
		unknown_format = excluded.unknown_format, dropped_outbox = excluded.dropped_outbox, updated_at = excluded.updated_at`,
		deviceID, tenantID, req.State, req.CollectorVersion, syncAt,
		req.CoveredSeconds24h, req.GapNotManagedMin, req.GapAgentDownMin, req.OversizeLines, req.UnknownFormat, req.DroppedOutbox, nowSec, nowSec)
	if err != nil {
		return err
	}
	if err = saveGapDays(tx, tenantID, deviceID, req.Days, nowMs); err != nil {
		return err
	}
	if g := req.Gaps; g != nil {
		_, err = tx.Exec(`INSERT OR REPLACE INTO usage_device_gaps
  (device_id,tenant_id,reason,previous_account,unconfirmed_time,clock,format,unconfirmed_homes,pending_upload,reported_at)
  VALUES(?,?,?,?,?,?,?,?,?,?)`, deviceID, tenantID, g.Reason, g.PreviousAccount, g.UnconfirmedTime, g.Clock, g.Format, g.UnconfirmedHomes, g.PendingUpload, nowSec)
		if err != nil {
			return err
		}
	}
	// Only explicit collector reports are coverage evidence. A batch arriving
	// after the fact must never stand in for live collection at event time.
	valid := req.State == usage.StateActive && req.CoveredSeconds24h > 0 && req.OversizeLines == 0 && req.UnknownFormat == 0 && req.DroppedOutbox == 0
	_, err = tx.Exec(`INSERT INTO budget_coverage(tenant_id,device_id,at_ms,healthy,gap_managed,gap_agent)
		VALUES(?,?,?,?,?,?) ON CONFLICT(tenant_id,device_id,at_ms) DO UPDATE SET healthy=healthy AND excluded.healthy`,
		tenantID, deviceID, nowMs, valid, req.GapNotManagedMin, req.GapAgentDownMin)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// TouchDeviceSync updates last_sync_at for an existing device status row.
func (s *Store) TouchDeviceSync(tenantID, deviceID string) error {
	if strings.TrimSpace(tenantID) == "" || strings.TrimSpace(deviceID) == "" {
		return errors.New("usagestore: tenant and device are required")
	}
	nowSec := s.Now().Unix()
	_, err := s.db.Exec("UPDATE usage_device_status SET last_sync_at = ?, updated_at = ? WHERE device_id = ? AND tenant_id = ?",
		nowSec, nowSec, deviceID, tenantID)
	return err
}

// Each device sends a cumulative snapshot per UTC day. Accept retries and
// late delivery without rolling any category back or adding a snapshot twice.
func saveGapDays(tx *sql.Tx, tenant, device string, days []usage.UsageDay, now int64) error {
	first := usage.FirstGapDay(now)
	if _, err := tx.Exec("DELETE FROM usage_gap_day WHERE day<?", first); err != nil {
		return err
	}
	if len(days) == 0 {
		return nil
	}
	var erased int64
	if err := tx.QueryRow("SELECT coalesce((SELECT erased_before_ms FROM tenant_erasure_tombstones WHERE tenant_id=?),0)", tenant).Scan(&erased); err != nil {
		return err
	}
	for _, d := range days {
		day := d.StartMs / usage.DayMs
		if day < first || d.StartMs > now+futureSkewMs || day > now/usage.DayMs || d.StartMs <= erased {
			continue
		}
		_, err := tx.Exec(`INSERT INTO usage_gap_day(day,device_id,tenant_id,start_ms,matched,matched_tokens,previous_account,previous_tokens,other,other_tokens,unconfirmed_time,unconfirmed_tokens)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?)
 ON CONFLICT(day,device_id) DO UPDATE SET
 start_ms=min(start_ms,excluded.start_ms),matched=max(matched,excluded.matched),matched_tokens=max(matched_tokens,excluded.matched_tokens),
 previous_account=max(previous_account,excluded.previous_account),previous_tokens=max(previous_tokens,excluded.previous_tokens),
 other=max(other,excluded.other),other_tokens=max(other_tokens,excluded.other_tokens),
 unconfirmed_time=max(unconfirmed_time,excluded.unconfirmed_time),unconfirmed_tokens=max(unconfirmed_tokens,excluded.unconfirmed_tokens)
 WHERE tenant_id=excluded.tenant_id`, day, device, tenant, d.StartMs, d.Matched, d.MatchedTokens, d.PreviousAccount, d.PreviousTokens, d.Other, d.OtherTokens, d.UnconfirmedTime, d.UnconfirmedTokens)
		if err != nil {
			return err
		}
	}
	return nil
}

// PlatformGapDays returns only totals, never device or account identifiers.
func (s *Store) PlatformGapDays() ([]usage.UsageDay, error) {
	now := s.Now().UnixMilli()
	rows, err := s.db.Query(`SELECT min(start_ms),sum(matched),sum(matched_tokens),sum(previous_account),sum(previous_tokens),sum(other),sum(other_tokens),sum(unconfirmed_time),sum(unconfirmed_tokens)
 FROM usage_gap_day WHERE day BETWEEN ? AND ? GROUP BY day ORDER BY day`, usage.FirstGapDay(now), now/usage.DayMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	days := make([]usage.UsageDay, 0, usage.GapDays)
	for rows.Next() {
		var d usage.UsageDay
		if err := rows.Scan(&d.StartMs, &d.Matched, &d.MatchedTokens, &d.PreviousAccount, &d.PreviousTokens, &d.Other, &d.OtherTokens, &d.UnconfirmedTime, &d.UnconfirmedTokens); err != nil {
			return nil, err
		}
		days = append(days, d)
	}
	return days, rows.Err()
}
