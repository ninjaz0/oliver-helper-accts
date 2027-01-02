package agentusage

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

// closingWait is how long the end of the program waits for a last local pass.
const closingWait = time.Second

// This private manifest contains only the home roots required after restart,
// physical identities and fixed upper bounds. No rollout paths, event data,
// HTTP credentials or deduplication keys are serialized.
type frozenHome struct {
	Path, Identity       string
	CoverageID, From, To int64
}
type fileLimit struct {
	Home        string
	Size, Mtime int64
}
type closingScan struct {
	Namespace            string
	Version              int
	Homes                []frozenHome
	Files                map[string]fileLimit
	Frozen               bool
	Grant, Account, User string
	Run                  string
	Revision, Epoch      uint64
	Due, Expires         time.Time
	pending, unreadable  bool
	end                  *endObservation
}

func (t *closingScan) matches(ev *Evidence) bool {
	if ev == nil {
		return t.Run == "" && t.Revision == 0 && t.Epoch == 0
	}
	if ev.Active || ev.RunID != t.Run {
		return false
	}
	// Repeated cleanup steps can share the very same end observation.
	return t.end != nil && t.end == ev.end || ev.Revision == t.Revision && ev.Epoch == t.Epoch
}

func (s *session) closing(prior, stopped *Evidence, homes []home, now time.Time) *closingScan {
	t := &closingScan{Namespace: s.ns, Version: s.version, Grant: prior.GrantID, Account: prior.ChatGPTAccountID, User: prior.ChatGPTUserID, Files: map[string]fileLimit{}, Due: now, Expires: now.Add(time.Duration(usage.AcceptWindowSeconds) * time.Second)}
	if stopped != nil {
		t.end = stopped.end
		t.Run, t.Revision, t.Epoch = stopped.RunID, stopped.Revision, stopped.Epoch
	}
	for _, h := range homes {
		if h.from < h.to && h.coverageID != 0 {
			t.Homes = append(t.Homes, frozenHome{h.path, h.identity, h.coverageID, h.from, h.to})
		}
	}
	return t
}

func (s *session) saveClosing(t *closingScan) error {
	if t == nil {
		_, err := s.db.Exec("DELETE FROM meta WHERE k='closing'")
		if err == nil {
			s.settle = nil
		}
		return err
	}
	data, err := json.Marshal(t)
	if err != nil {
		return err
	}
	_, err = s.db.Exec("INSERT OR REPLACE INTO meta VALUES('closing',?)", string(data))
	if err == nil {
		s.settle = t
	}
	return err
}

func (s *session) restoreClosing() error {
	var data []byte
	err := s.db.QueryRow("SELECT v FROM meta WHERE k='closing'").Scan(&data)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	var t closingScan
	if err = json.Unmarshal(data, &t); err != nil {
		return err
	}
	if !t.Frozen {
		return s.saveClosing(nil)
	}
	// A restarted worker begins idle under a new run ID. Only the first
	// inactive generation can inherit the frozen work, never a new grant.
	if ev := s.ev.Load(); ev != nil && !ev.Active && ev.RunID != t.Run {
		t.Run, t.Revision, t.Epoch = ev.RunID, ev.Revision, ev.Epoch
	}
	s.settle = &t
	return nil
}

func (s *session) scanClosed(ctx context.Context, t *closingScan, now time.Time) error {
	if !t.matches(s.ev.Load()) || t.Namespace != s.ns || t.Version != s.version || !now.Before(t.Expires) {
		return s.saveClosing(nil)
	}
	closed := *s
	closed.prev = &Evidence{GrantID: t.Grant, ChatGPTAccountID: t.Account, ChatGPTUserID: t.User}
	var homes []home
	for _, h := range t.Homes {
		homes = append(homes, home{path: h.Path, key: s.homeKey(h.Path), identity: h.Identity, coverageID: h.CoverageID, initialized: true, downgraded: true, from: h.From, closedAt: h.To, to: now.UnixMilli()})
	}
	t.pending = false
	if err := closed.scanRound(ctx, homes, t); err != nil {
		return err
	}
	if !t.matches(s.ev.Load()) {
		return s.saveClosing(nil)
	}
	s.status, s.compressed = closed.status, closed.compressed
	switch {
	case s.status.BacklogFiles > 0:
		// Retry local errors at the normal scan cadence, never spin on an
		// unreadable file. Ordinary budget exhaustion can resume promptly.
		delay := min(time.Second, s.cfg.ScanInterval)
		if t.unreadable {
			delay = s.cfg.ScanInterval
		}
		t.Due = now.Add(delay)
	case t.pending:
		t.Due = now.Add(time.Duration(usage.LegacyPendingIdleMs) * time.Millisecond)
	default:
		return s.saveClosing(nil)
	}
	return s.saveClosing(t)
}

// Shutdown is asynchronous. If handback won the race with cancellation,
// checkpoint one bounded local pass without probing or waiting for HTTP.
// The frozen manifest and queue survive a partially completed pass.
func (s *session) finishIdle(ctx context.Context) {
	ev := s.ev.Load()
	if s.prev == nil || ev == nil || len(s.key) == 0 || !s.status.EnabledByServer {
		return
	}
	if ev.Active {
		if !sameEvidence(s.prev, ev) {
			return
		}
		stopped := &Evidence{RunID: ev.RunID, Revision: ev.Revision + 1, Epoch: ev.Epoch, end: s.observeEnd(ev)}
		if !s.ev.CompareAndSwap(ev, stopped) {
			return
		}
		ev = stopped
	}
	if err := s.extendEnd(ev); err != nil {
		return
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE auth_coverage SET closed=1 WHERE target_ns=? AND closed=0", s.ns); err != nil {
		return
	}
	now := s.cfg.Now()
	t := s.closing(s.prev, ev, s.confirmedHomes, now)
	if err := s.scanClosed(ctx, t, now); err != nil {
		s.status.CoverageGapReason = "closing_incomplete"
	}
	s.status.State, s.status.PartialReason = usage.StatePartial, "inactive"
	s.publish(s.status)
}
