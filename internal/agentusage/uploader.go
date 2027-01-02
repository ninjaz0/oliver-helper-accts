package agentusage

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

type uploader struct {
	canReplay                                 bool
	sample                                    clockSample
	ns                                        string
	key                                       []byte
	version, limit                            int
	interval                                  time.Duration
	nextConfig, nextUpload, nextStatus, retry time.Time
	statusRetry, lastStatus                   time.Time
	backoff                                   time.Duration
	reportedOversize, reportedUnknown         int64
	lastState, lastGrant, lastReason          string
}

func (s *session) bind(ns string) error {
	s.uploader = uploader{ns: ns, limit: usage.MaxBatchEvents, interval: s.cfg.UploadInterval}
	s.status = s.initial()
	s.gap, s.compressed = 0, 0
	var paused bool
	if err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM meta WHERE k=? AND v='1')", "paused:"+ns).Scan(&paused); err != nil {
		return err
	}
	s.status.EnabledByServer = !paused
	return nil
}

func decodeKey(k string) []byte {
	if b, err := hex.DecodeString(k); err == nil && len(b) == 32 {
		return b
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(k); err == nil && len(b) == 32 {
			return b
		}
	}
	return nil
}

func (s *session) deferUpload(now time.Time, reason, after string) {
	s.status.LastError = reason
	s.backoff = min(max(s.backoff*2, 30*time.Second), 15*time.Minute)
	s.retry = retryAt(now, after, s.backoff)
}

func retryAt(now time.Time, after string, wait time.Duration) time.Time {
	if seconds, err := strconv.ParseInt(after, 10, 32); err == nil && seconds > 0 {
		wait = time.Duration(seconds) * time.Second
	} else if until, err := http.ParseTime(after); err == nil && until.After(now) {
		wait = until.Sub(now)
	}
	return now.Add(wait)
}

// Restrict redirects to avoid forwarding tenant payloads to a different origin.
func (s *session) request(ctx context.Context, c HTTPClientSnapshot, now time.Time, endpoint string, body []byte, out any) int {
	retry := s.retry
	if endpoint == "status" {
		retry = s.statusRetry
	}
	if now.Before(retry) || !c.OK || c.Client == nil || namespace(c.ServerURL, c.TenantID, c.DeviceID) != s.ns {
		return 0
	}
	fail := func(reason, after string) {
		if endpoint == "status" {
			s.statusRetry = retryAt(now, after, 30*time.Second)
			return
		}
		s.deferUpload(now, reason, after)
	}
	method := http.MethodGet
	if body != nil {
		method = http.MethodPost
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.ServerURL, "/")+"/agent/v1/usage/"+endpoint, bytes.NewReader(body))
	if err != nil {
		fail("invalid_endpoint", "")
		return 0
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := *c.Client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	sent := s.cfg.Steady()
	resp, err := client.Do(req)
	if err != nil {
		fail("network", "")
		return 0
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusNoContent:
		if out != nil {
			b, err := io.ReadAll(io.LimitReader(resp.Body, usage.MaxBatchBytes+1))
			if err != nil || len(b) > usage.MaxBatchBytes || json.Unmarshal(b, out) != nil {
				fail("invalid_reply", "")
				return 0
			}
		}
		if endpoint == "config" {
			// Older servers already return an HTTP Date, at whole-second precision.
			if date, err := http.ParseTime(resp.Header.Get("Date")); err == nil {
				s.syncClock(date, sent, time.Second)
			}
		}
		if endpoint != "status" {
			s.backoff = 0
			s.status.LastError = ""
		}
	case http.StatusRequestEntityTooLarge:
		if endpoint != "batches" {
			fail("request_size", "")
		}
	case http.StatusUnauthorized, http.StatusForbidden:
		fail("unauthorized", resp.Header.Get("Retry-After"))
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		fail("unavailable", resp.Header.Get("Retry-After"))
	default:
		fail("http_error", "")
	}
	return resp.StatusCode
}

func (s *session) config(ctx context.Context, c HTTPClientSnapshot, now time.Time) error {
	var cfg struct {
		usage.UsageConfigResponse
		Enabled *bool `json:"enabled"`
	}
	sent := s.cfg.Steady()
	if s.request(ctx, c, now, "config", nil, &cfg) != http.StatusOK {
		return nil
	}
	if cfg.ServerTimeMs > 0 {
		s.syncClock(time.UnixMilli(cfg.ServerTimeMs), sent, 0)
	}
	if cfg.Enabled == nil {
		s.deferUpload(now, "invalid_config", "")
		return nil
	}
	key := decodeKey(cfg.DedupKey)
	if *cfg.Enabled && (key == nil || cfg.KeyVersion <= 0) {
		s.deferUpload(now, "invalid_key", "")
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec("INSERT OR REPLACE INTO meta VALUES(?,?)", "paused:"+s.ns, !*cfg.Enabled); err != nil {
		return err
	}
	window := cfg.AcceptWindowSeconds
	if window <= 0 {
		window = usage.AcceptWindowSeconds
	}
	window = min(max(window, 86400), usage.RetentionDays*86400)
	if _, err = tx.Exec(`INSERT INTO ns_stats(target_ns,accept_window_seconds) VALUES(?,?)
 ON CONFLICT(target_ns) DO UPDATE SET accept_window_seconds=excluded.accept_window_seconds`, s.ns, window); err != nil {
		return err
	}
	if *cfg.Enabled {
		if _, err = tx.Exec("INSERT OR IGNORE INTO queue_origins(target_ns,owner,receipt,key_version) VALUES(?,?,?,?)", s.ns, ownerKey(c), "", cfg.KeyVersion); err != nil {
			return err
		}
		if cfg.OriginReceipt != "" {
			if _, err = tx.Exec(`INSERT OR REPLACE INTO queue_origins(target_ns,owner,receipt,key_version) VALUES(?,?,?,?)`, s.ns, ownerKey(c), cfg.OriginReceipt, cfg.KeyVersion); err != nil {
				return err
			}
		}
		if err = s.recordClock(tx); err != nil {
			return err
		}
		if err = drop(tx, "target_ns=? AND key_version<>?", s.ns, cfg.KeyVersion); err != nil {
			return err
		}
	} else {
		if _, err = tx.Exec("UPDATE auth_coverage SET closed=1 WHERE closed=0"); err != nil {
			return err
		}
		key = nil
		s.prev = nil
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.canReplay = cfg.OriginReceipt != ""
	s.status.EnabledByServer = *cfg.Enabled
	s.key, s.version = key, cfg.KeyVersion
	s.limit = usage.MaxBatchEvents
	if cfg.MaxBatchEvents > 0 {
		s.limit = min(s.limit, cfg.MaxBatchEvents)
	}
	s.interval = max(s.cfg.UploadInterval, time.Duration(cfg.MinIntervalSeconds)*time.Second)
	s.nextConfig = now.Add(s.cfg.ConfigInterval)
	return nil
}

func (s *session) batch() (usage.UsageBatchRequest, []byte, error) {
	return s.batchWithOrigin("")
}

func (s *session) batchWithOrigin(receipt string) (usage.UsageBatchRequest, []byte, error) {
	b := usage.UsageBatchRequest{KeyVersion: s.version, OriginReceipt: receipt}
	rows, err := s.db.Query(`SELECT payload FROM usage_outbox WHERE state=0 AND target_ns=? AND key_version=? ORDER BY logged_ms,rowid LIMIT ?`, s.ns, s.version, s.limit)
	if err != nil {
		return b, nil, err
	}
	defer rows.Close()
	grants := map[string]bool{}
	var body []byte
	for rows.Next() {
		var payload []byte
		if err = rows.Scan(&payload); err != nil {
			return b, nil, err
		}
		var e usage.WireUsageEvent
		if err = json.Unmarshal(payload, &e); err != nil {
			return b, nil, err
		}
		grants[e.GrantID] = true
		if len(grants) > usage.MaxBatchGrants {
			break
		}
		b.Events = append(b.Events, e)
		next, err := json.Marshal(b)
		if err != nil {
			return b, nil, err
		}
		if len(next) > usage.MaxBatchBytes {
			if len(b.Events) == 1 {
				return b, nil, nil
			}
			b.Events = b.Events[:len(b.Events)-1]
			break
		}
		body = next
	}
	return b, body, rows.Err()
}

// Cursor and event were committed together. Terminal replies can delete rows
// directly. If an ACK is lost, the same EID is safe to send again.
func (s *session) acknowledge(sent []usage.WireUsageEvent, res usage.UsageBatchResponse) error {
	accepted := map[string]bool{}
	reasons := map[string]string{}
	for _, id := range res.Accepted {
		accepted[id] = true
	}
	for _, id := range res.Duplicate {
		accepted[id] = true
	}
	for _, item := range res.Rejected {
		if !accepted[item.EID] {
			accepted[item.EID] = false
			reasons[item.EID] = item.Reason
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var gaps usage.GapCounts
	for _, e := range sent {
		ok, answered := accepted[e.EID]
		if !answered {
			continue
		}
		if ok {
			_, err = tx.Exec("DELETE FROM usage_outbox WHERE target_ns=? AND eid=?", s.ns, e.EID)
		} else {
			switch reasons[e.EID] {
			case "out_of_window":
				if s.sample.server.IsZero() || e.LoggedMs > s.serverNow(s.cfg.Now()).UnixMilli() {
					continue
				}
				gaps.Clock++
			case "outside_grant_window":
				gaps.UnconfirmedTime++
			case "invalid_event":
				gaps.Format++
			}
			err = drop(tx, "target_ns=? AND eid=?", s.ns, e.EID)
		}
		if err != nil {
			return err
		}
	}
	if err = s.addGaps(tx, gaps); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *session) upload(ctx context.Context, c HTTPClientSnapshot, now time.Time) error {
	for len(s.key) > 0 && !now.Before(s.retry) {
		queue := *s
		b, body, err := queue.batch()
		if err == nil && len(b.Events) == 0 && s.canReplay {
			// The current client authenticates the request, but both the read
			// and the ACK are scoped to the original device's queue.
			var receipt string
			err = s.db.QueryRow(`SELECT o.target_ns,o.receipt FROM queue_origins o
    JOIN usage_outbox q ON q.target_ns=o.target_ns AND q.key_version=o.key_version
    WHERE o.owner=? AND o.receipt<>'' AND o.target_ns<>? AND o.key_version=? AND q.state=0 ORDER BY q.logged_ms LIMIT 1`,
				ownerKey(c), s.ns, s.version).Scan(&queue.ns, &receipt)
			if err == sql.ErrNoRows {
				return nil
			}
			if err != nil {
				return err
			}
			b, body, err = queue.batchWithOrigin(receipt)
		}
		if err != nil || len(b.Events) == 0 {
			return err
		}
		var res usage.UsageBatchResponse
		code := http.StatusRequestEntityTooLarge
		if body != nil {
			code = s.request(ctx, c, now, "batches", body, &res)
		}
		if queue.ns != s.ns && (code == http.StatusBadRequest || code == http.StatusForbidden) {
			// A rollback can make a receipt temporarily unsupported. Retain
			// that queue and negotiate support again at the next config fetch.
			s.retry, s.backoff = queue.retry, queue.backoff
			s.canReplay = false
			s.status.LastError = queue.status.LastError
			return nil
		}
		switch code {
		case http.StatusServiceUnavailable:
			s.nextConfig = s.retry
			return nil
		case http.StatusRequestEntityTooLarge:
			if len(b.Events) > 1 {
				s.limit = len(b.Events) / 2
				continue
			}
			res.Rejected = []usage.RejectedEvent{{EID: b.Events[0].EID}}
		case http.StatusOK:
			if res.StaleKey {
				s.key = nil
				s.nextConfig = time.Time{}
				return s.config(ctx, c, now)
			}
			if len(res.Accepted)+len(res.Duplicate)+len(res.Deferred)+len(res.Rejected) == 0 {
				s.deferUpload(now, "invalid_ack", "")
				return nil
			}
			if queue.ns == s.ns && len(res.Accepted)+len(res.Duplicate) > 0 {
				s.status.LastSyncAt = now.UTC().Format(time.RFC3339)
			}
		default:
			return nil
		}
		s.nextUpload = now.Add(s.interval)
		return queue.acknowledge(b.Events, res)
	}
	return nil
}

func (s *session) sendStatus(ctx context.Context, c HTTPClientSnapshot, now time.Time) {
	st := s.status
	// A replacement can finish between probes. Its first healthy coverage
	// must reach the server even if the last grant also reported "active".
	// The grant ID is local debounce state, never an extra wire identifier.
	grant := ""
	if st.State == usage.StateActive {
		if s.prev == nil || !s.stillActive(s.prev) {
			return
		}
		grant = s.prev.GrantID
	}
	// The last active-to-idle transition has no subsequent periodic tick
	// with a client. Send this final report even within the debounce window.
	stopped := s.prev == nil && s.lastState == usage.StateActive && st.State != usage.StateActive
	if now.Before(s.statusRetry) || !stopped && now.Before(s.lastStatus.Add(min(time.Minute, s.cfg.StatusInterval))) ||
		(s.lastState == st.State && s.lastGrant == grant && s.lastReason == st.PartialReason && now.Before(s.nextStatus)) {
		return
	}
	// Snapshot diagnostics are cumulative. Report only new parse warnings
	// since the last ACK so one damaged line cannot poison future samples.
	report := usage.UsageStatusRequest{State: st.State, CollectorVersion: st.CollectorVersion, CoveredSeconds24h: st.CoveredSeconds24h,
		GapNotManagedMin: int64(s.gap / time.Minute), OversizeLines: st.OversizeLines - s.reportedOversize, UnknownFormat: st.UnknownFormat - s.reportedUnknown, DroppedOutbox: st.DroppedOutbox}
	gaps, err := s.gaps()
	if err != nil {
		return
	}
	report.Gaps = gaps
	report.Days, err = s.dailyObservations(now)
	if err != nil {
		return
	}
	body, _ := json.Marshal(report)
	if !s.canReplay && len(body) > 8192 {
		report.Days = nil
		body, _ = json.Marshal(report)
	}
	ev := s.ev.Load()
	// Failed reports use the independent status retry timer. Treating an
	// attempt as a receipt could lose the full activation grace period.
	switch s.request(ctx, c, now, "status", body, nil) {
	case http.StatusOK, http.StatusNoContent:
		s.reportedOversize, s.reportedUnknown = st.OversizeLines, st.UnknownFormat
		s.lastStatus = now
		s.nextStatus = now.Add(s.cfg.StatusInterval)
		s.lastState, s.lastGrant, s.lastReason = st.State, grant, st.PartialReason
		// A final idle report is useful to the server but must not erase
		// the last collection result when exporting diagnostics after a stop.
		if s.valid(ev, now) && namespace(ev.ServerURL, ev.TenantID, ev.DeviceID) == s.ns {
			s.status.LastManagedState = st.State
			s.status.LastManagedReason = st.PartialReason
			s.status.LastManagedReportAt = now.UTC().Format(time.RFC3339)
		}
	}
}
