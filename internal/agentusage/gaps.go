package agentusage

import (
	"database/sql"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

// Store only aggregate observations. Commit with the cursor (or ACK) so
// interrupted work doesn't advance the counters independently.
func (s *session) addGaps(tx *sql.Tx, g usage.GapCounts) error {
	if g == (usage.GapCounts{}) {
		return nil
	}
	_, err := tx.Exec(`INSERT INTO gap_counts(target_ns,previous_account,unconfirmed_time,clock,format) VALUES(?,?,?,?,?)
 ON CONFLICT(target_ns) DO UPDATE SET previous_account=previous_account+excluded.previous_account,
 unconfirmed_time=unconfirmed_time+excluded.unconfirmed_time,clock=clock+excluded.clock,format=format+excluded.format`,
		s.ns, g.PreviousAccount, g.UnconfirmedTime, g.Clock, g.Format)
	return err
}

func (s *session) gaps() (*usage.GapCounts, error) {
	g := usage.GapCounts{Reason: s.status.PartialReason, PendingUpload: int64(s.status.PendingOutbox)}
	if ev := s.ev.Load(); s.valid(ev, s.cfg.Now()) && namespace(ev.ServerURL, ev.TenantID, ev.DeviceID) == s.ns {
		g.UnconfirmedHomes = int64(max(0, len(ev.Homes)-len(s.confirmedHomes)))
	}
	err := s.db.QueryRow(`SELECT previous_account,unconfirmed_time,clock,format FROM gap_counts WHERE target_ns=?`, s.ns).Scan(&g.PreviousAccount, &g.UnconfirmedTime, &g.Clock, &g.Format)
	if err != nil && err != sql.ErrNoRows {
		return nil, err
	}
	return &g, nil
}

type observation int

const (
	matched observation = iota
	previous
	other
	unconfirmed
)

// The tenant-keyed digest is local only. Store totals separately so that
// individual requests cannot be joined to token counts in this index.
func (s *session) observeReply(tx *sql.Tx, id [32]byte, e usage.ParsedEvent, offset int64, kind observation, g *usage.GapCounts) error {
	if e.Model == "codex-auto-review" {
		return nil
	}
	stamp := e.LoggedMs + offset
	day := stamp / usage.DayMs
	now := s.serverNow(s.cfg.Now()).UnixMilli()
	if stamp <= 0 || day < usage.FirstGapDay(now) || day > now/usage.DayMs {
		return nil
	}
	result, err := tx.Exec("INSERT OR IGNORE INTO observation_seen(eid,day) VALUES(?,?)", id[:], day)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return err
	}
	switch kind {
	case previous:
		g.PreviousAccount++
	case unconfirmed:
		g.UnconfirmedTime++
	}
	_, err = tx.Exec(`INSERT INTO observation_days(target_ns,day,kind,start_ms,replies,tokens) VALUES(?,?,?,?,1,?)
 ON CONFLICT(target_ns,day,kind) DO UPDATE SET start_ms=min(start_ms,excluded.start_ms),replies=replies+1,tokens=tokens+excluded.tokens`, s.ns, day, kind, stamp, e.Tokens.ObservedTotal())
	return err
}

func (s *session) dailyObservations(now time.Time) ([]usage.UsageDay, error) {
	ms := s.serverNow(now).UnixMilli()
	rows, err := s.db.Query(`SELECT day,kind,start_ms,replies,tokens FROM observation_days WHERE target_ns=? AND day BETWEEN ? AND ? ORDER BY day`, s.ns, usage.FirstGapDay(ms), ms/usage.DayMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var days []usage.UsageDay
	for rows.Next() {
		var day, start, n, tokens int64
		var kind observation
		if err := rows.Scan(&day, &kind, &start, &n, &tokens); err != nil {
			return nil, err
		}
		if len(days) == 0 || days[len(days)-1].StartMs/usage.DayMs != day {
			days = append(days, usage.UsageDay{StartMs: start})
		}
		d := &days[len(days)-1]
		d.StartMs = min(start, d.StartMs)
		switch kind {
		case matched:
			d.Matched, d.MatchedTokens = n, tokens
		case previous:
			d.PreviousAccount, d.PreviousTokens = n, tokens
		case other:
			d.Other, d.OtherTokens = n, tokens
		case unconfirmed:
			d.UnconfirmedTime, d.UnconfirmedTokens = n, tokens
		}
	}
	return days, rows.Err()
}
