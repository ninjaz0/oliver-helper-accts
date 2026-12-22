package agentusage

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

func namespace(server, tenant, device string) string {
	if server == "" || tenant == "" || device == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(server + "|" + tenant + "|" + device))
	return hex.EncodeToString(sum[:])
}

// Heartbeats publish a new snapshot without changing ownership.
func sameEvidence(a, b *Evidence) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.RunID == b.RunID && a.Revision == b.Revision && a.Epoch == b.Epoch
}

func (s *session) stillActive(ev *Evidence) bool {
	latest := s.ev.Load()
	return sameEvidence(latest, ev) && latest.valid(s.cfg.Now(), s.cfg.NowMono())
}

func (e *Evidence) valid(wall, mono time.Time) bool {
	return e != nil && e.Active && !e.OpInProgress && e.GrantID != "" && e.AccountID != "" && e.ChatGPTAccountID != "" && e.ChatGPTUserID != "" &&
		namespace(e.ServerURL, e.TenantID, e.DeviceID) != "" && wall.Round(0).Before(e.DeadlineWall) && mono.Before(e.DeadlineMono)
}

func (p ProbeResult) matches(e *Evidence) bool {
	return p.Owned && !p.NonManagedIdentity && p.GrantID == e.GrantID && p.AccountID == e.AccountID &&
		p.ChatGPTAccountID == e.ChatGPTAccountID && p.ChatGPTUserID == e.ChatGPTUserID && (p.Mode == "" || p.Mode == e.Mode)
}

type home struct {
	path, key, identity     string
	coverageID              int64
	initialized, downgraded bool
	from, to, closedAt      int64
}

// Never extend an interval through a missed probe, an expired prior deadline,
// a restart, or a change of the immutable evidence generation.
func (s *session) probe(now time.Time, enrolled string) ([]home, error) {
	ev := s.ev.Load()
	mono := s.cfg.NowMono()
	active := ev.valid(now, mono) && s.cfg.Probe != nil
	ns := ""
	if active {
		ns = namespace(ev.ServerURL, ev.TenantID, ev.DeviceID)
		if enrolled != "" && enrolled != ns {
			active, ns = false, ""
		}
	}
	if ns != "" && ns != s.ns {
		if err := s.bind(ns); err != nil {
			return nil, err
		}
	}
	if ev != nil && len(ev.Homes) > 0 {
		s.lastHomes = ev.Homes // immutable copy made by PublishEvidence
	}
	active = active && s.status.EnabledByServer
	prior := s.prev
	continuous := active && prior.valid(now, mono) && sameEvidence(prior, ev) &&
		prior.Mode == ev.Mode && prior.StartedAt.Equal(ev.StartedAt) && !now.Before(s.lastProbe) && now.Sub(s.lastProbe) <= 2*s.cfg.ProbeInterval
	last := s.lastProbe
	s.lastProbe = now
	s.prev = nil
	var homes []home
	if active {
		seen := map[string]bool{}
		for _, path := range ev.Homes {
			if path == "" {
				continue
			}
			h := home{path: path, key: s.homeKey(path), from: now.UnixMilli(), to: now.UnixMilli()}
			if seen[h.key] {
				continue
			}
			seen[h.key] = true
			if !s.stillActive(ev) {
				break
			}
			id, link, err := DirIdentity(path)
			if err != nil || link {
				continue
			}
			h.identity = id
			result := s.cfg.Probe(path, *ev)
			if _, err := s.db.Exec(`INSERT INTO home_flags(home_key,downgraded) VALUES(?,?)
 ON CONFLICT(home_key) DO UPDATE SET downgraded=max(downgraded,excluded.downgraded)`, h.key, result.NonManagedIdentity); err != nil {
				return nil, err
			}
			if !result.matches(ev) || !s.stillActive(ev) {
				continue
			}
			if err := s.db.QueryRow("SELECT initialized,downgraded FROM home_flags WHERE home_key=?", h.key).Scan(&h.initialized, &h.downgraded); err != nil {
				return nil, err
			}
			homes = append(homes, h)
		}
	}
	if opts := s.opts.Load(); !active && opts != nil && s.cfg.Probe != nil {
		paths := opts.DedicatedHomes
		if opts.LegacyEstimation {
			paths = slices.Concat(paths, s.lastHomes)
		}
		seen := map[string]bool{}
		for _, path := range paths {
			if path == "" || seen[path] {
				continue
			}
			seen[path] = true
			if _, link, err := DirIdentity(path); err != nil || link {
				continue
			}
			if s.cfg.Probe(path, Evidence{}).NonManagedIdentity {
				if _, err := s.db.Exec(`INSERT INTO home_flags(home_key,downgraded) VALUES(?,1)
 ON CONFLICT(home_key) DO UPDATE SET downgraded=1 WHERE downgraded=0`, s.homeKey(path)); err != nil {
					return nil, err
				}
			}
		}
	}
	if active && !s.stillActive(ev) {
		active = false
		homes = nil
	}
	if len(homes) == 0 && !last.IsZero() && now.After(last) {
		s.gap += now.Sub(last)
	}
	if !active {
		var open bool
		if err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM auth_coverage WHERE closed=0)").Scan(&open); err != nil {
			return nil, err
		}
		if !open {
			return nil, nil
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// Close all, then reopen only the rows from the immediately preceding
	// successful observation. Removed homes and failed probes stay closed.
	open := map[string]int64{}
	if continuous {
		rows, err := tx.Query("SELECT home_key,id FROM auth_coverage WHERE closed=0 AND target_ns=?", ns)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var key string
			var id int64
			if err = rows.Scan(&key, &id); err != nil {
				return nil, err
			}
			open[key] = id
		}
		if err = rows.Err(); err != nil {
			return nil, err
		}
	}
	if _, err = tx.Exec("UPDATE auth_coverage SET closed=1 WHERE closed=0"); err != nil {
		return nil, err
	}
	for i := range homes {
		h := &homes[i]
		id := open[h.key]
		if id != 0 && slices.ContainsFunc(s.confirmedHomes, func(old home) bool { return old.key == h.key && old.identity == h.identity }) && prior.GrantID == ev.GrantID && prior.AccountID == ev.AccountID && prior.ChatGPTAccountID == ev.ChatGPTAccountID && prior.ChatGPTUserID == ev.ChatGPTUserID {
			h.coverageID = id
			err = tx.QueryRow("UPDATE auth_coverage SET closed=0,to_ms=? WHERE id=? RETURNING from_ms", h.to, id).Scan(&h.from)
		} else {
			err = tx.QueryRow(`INSERT INTO auth_coverage(target_ns,home_key,revision,grant_id,account_id,cg_account_id,cg_user_id,from_ms,to_ms)
 VALUES(?,?,?,?,?,?,?,?,?) RETURNING id`, ns, h.key, strconv.FormatUint(ev.Revision, 10), ev.GrantID, ev.AccountID, ev.ChatGPTAccountID, ev.ChatGPTUserID, h.from, h.to).Scan(&h.coverageID)
		}
		if err != nil {
			return nil, err
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	if len(homes) > 0 {
		s.prev = ev
	}
	s.observeProcesses(homes, now)
	return homes, nil
}

func dedicated(opts *LocalOptions, path string) bool {
	if opts == nil {
		return false
	}
	for _, p := range opts.DedicatedHomes {
		if p != "" && filepath.Clean(p) == filepath.Clean(path) {
			return true
		}
	}
	return false
}

// Legacy records have no creator. Only consider events after this grant
// was observed with no pre-takeover process still running. An unsafe or
// unknown result ends that interval, even when no new files were scanned.
func (s *session) observeProcesses(homes []home, now time.Time) {
	opts := s.opts.Load()
	if !sameEvidence(s.processEvidence, s.prev) {
		s.processSafeSince = time.Time{}
		s.processEvidence = s.prev
	}
	if s.prev != nil && !s.prev.StartedAt.IsZero() && s.cfg.HasStaleProcess != nil && opts != nil &&
		slices.ContainsFunc(homes, func(h home) bool {
			return !h.downgraded && (opts.LegacyEstimation || dedicated(opts, h.path))
		}) {
		if stale, known := s.cfg.HasStaleProcess(s.prev.StartedAt); known && !stale {
			if s.processSafeSince.IsZero() {
				s.processSafeSince = now
			}
			return
		}
	}
	s.processSafeSince = time.Time{}
}

func (s *session) estimate(h home, e usage.ParsedEvent) bool {
	opts := s.opts.Load()
	if h.closedAt != 0 || h.downgraded || opts == nil || (!opts.LegacyEstimation && !dedicated(opts, h.path)) ||
		e.IsDerived || !usage.IsFirstPartyOriginator(e.Originator) || s.cfg.HasStaleProcess == nil ||
		s.prev == nil || s.prev.StartedAt.IsZero() || e.LoggedMs < h.from {
		return false
	}
	for _, dir := range []string{h.path, filepath.Join(h.path, "sessions"), filepath.Join(h.path, "archived_sessions")} {
		if _, link, err := DirIdentity(dir); link || (err != nil && (dir == h.path || !os.IsNotExist(err))) {
			return false
		}
	}
	return sameEvidence(s.processEvidence, s.prev) && !s.processSafeSince.IsZero() && e.LoggedMs >= s.processSafeSince.UnixMilli()
}

// A nil event without an error is a local exclusion. No exclusion counters
// or raw response/thread identifiers are passed to the uploader.
func (s *session) attributeEvent(tx *sql.Tx, h home, e usage.ParsedEvent) (*usage.WireUsageEvent, error) {
	if e.LoggedMs < s.horizon || e.LoggedMs > h.to || h.closedAt != 0 && (e.LoggedMs < h.from || e.LoggedMs > h.closedAt) {
		return nil, nil
	}
	var grant, account, user string
	err := tx.QueryRow(`SELECT grant_id,cg_account_id,cg_user_id FROM auth_coverage
 WHERE target_ns=? AND home_key=? AND to_ms>from_ms AND from_ms<=? AND to_ms>=? AND (?=0 OR (id=? AND closed=1 AND from_ms=? AND to_ms=?)) ORDER BY id DESC LIMIT 1`,
		s.ns, h.key, e.LoggedMs, e.LoggedMs, h.closedAt, h.coverageID, h.from, h.closedAt).Scan(&grant, &account, &user)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if h.closedAt != 0 && (s.prev == nil || grant != s.prev.GrantID || account != s.prev.ChatGPTAccountID || user != s.prev.ChatGPTUserID) {
		return nil, nil
	}
	tracking := s.prev != nil && s.prev.Mode == "share" && s.prev.GrantID == grant && h.closedAt == 0
	gap := &s.identityGap
	if tracking && gap.grant != grant {
		gap.grant, gap.mismatch, gap.matched = grant, 0, 0
	}
	if (e.CreatorAccountID != "" && e.CreatorAccountID != account) || (e.CreatorUserID != "" && e.CreatorUserID != user) {
		// A conversation kept open through a managed replacement can still
		// carry its original creator. Only signal a previously confirmed
		// managed identity in this home. Ignore private sessions silently.
		if tracking && e.CreatorAccountID != "" && e.CreatorUserID != "" && e.LoggedMs > gap.mismatch {
			var known bool
			if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM auth_coverage
				WHERE target_ns=? AND home_key=? AND closed=1 AND to_ms>from_ms AND to_ms<=?
				AND cg_account_id=? AND cg_user_id=?)`, s.ns, h.key, e.LoggedMs, e.CreatorAccountID, e.CreatorUserID).Scan(&known); err != nil {
				return nil, err
			}
			if known {
				gap.mismatch = e.LoggedMs
			}
		}
		return nil, nil
	}
	quality := usage.QualityObservedHigh
	if (e.CreatorAccountID == "") != (e.CreatorUserID == "") {
		return nil, nil
	}
	if e.CreatorAccountID == "" && e.CreatorUserID == "" {
		if !s.estimate(h, e) {
			return nil, nil
		}
		quality = usage.QualityObservedEstimated
	}
	var id [32]byte
	if e.ResponseID != "" {
		id, err = usage.EventIDForResponse(s.key, e.ResponseID)
	} else if e.TotalTokens != nil {
		id, err = usage.EventIDForLegacy(s.key, e.ThreadID, *e.TotalTokens, e.Tokens)
	} else {
		return nil, nil
	}
	if err != nil {
		return nil, nil
	}
	w := usage.WireUsageEvent{EID: usage.EncodeEID(id), GrantID: grant, LoggedMs: e.LoggedMs, Semantics: usage.SemanticsV1, Source: e.Source, Quality: quality, Model: e.Model, ServiceTier: e.ServiceTier, Tokens: e.Tokens}
	if w.Validate() != nil || strings.Contains(w.Model, "/") {
		return nil, nil
	}
	if tracking && quality == usage.QualityObservedHigh {
		gap.matched = max(gap.matched, e.LoggedMs)
	}
	return &w, nil
}
