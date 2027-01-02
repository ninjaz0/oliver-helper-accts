package agentusage

import (
	"database/sql"
	"time"
)

// File timestamps and ownership checks use the same local clock. Translate
// only at the outbox boundary, with the sample for that interval. A retry
// must not reinterpret an older event using the current computer clock.
type clockSample struct {
	server, steady time.Time
}

func (s *session) serverNow(local time.Time) time.Time {
	if s.sample.server.IsZero() {
		return local
	}
	return s.sample.server.Add(s.cfg.Steady().Sub(s.sample.steady))
}

func (s *session) clockChanged(now, steady time.Time) bool {
	if s.lastSteady.IsZero() {
		return false
	}
	wall := now.Round(0).Sub(s.lastProbe.Round(0))
	elapsed := steady.Sub(s.lastSteady)
	return wall < 0 || elapsed < 0 || (wall-elapsed).Abs() > time.Second
}

func (s *session) resetTimers(now time.Time) {
	// Rebase scheduled work, including the remaining Retry-After delays.
	elapsed := s.cfg.Steady().Sub(s.lastSteady)
	for _, deadline := range []*time.Time{&s.retry, &s.statusRetry, &s.lastStatus, &s.nextStatus} {
		if !deadline.IsZero() {
			*deadline = now.Add(deadline.Sub(s.lastProbe) - elapsed)
		}
	}
	s.nextConfig, s.nextScan, s.nextUpload = time.Time{}, time.Time{}, time.Time{}
	s.processSafeSince = time.Time{}
}

func (s *session) recordClock(tx *sql.Tx) error {
	if s.sample.server.IsZero() || s.lastSteady.IsZero() {
		return nil
	}
	// Use the pair observed at the probe. The local time may have
	// changed again while the configuration request was in flight.
	offset := s.sample.server.Add(s.lastSteady.Sub(s.sample.steady)).UnixMilli() - s.lastProbe.UnixMilli()
	// Keep near-synchronous timestamps stable across computers.
	if offset >= -250 && offset <= 250 {
		offset = 0
	}
	_, err := tx.Exec(`INSERT OR IGNORE INTO coverage_clock(coverage_id,offset_ms)
 SELECT id,? FROM auth_coverage WHERE target_ns=? AND closed=0`, offset, s.ns)
	return err
}

// Approximate the return trip by half the elapsed request time. Preserve
// the wall timestamp when the measured difference is within uncertainty.
func (s *session) syncClock(server, sent time.Time, precision time.Duration) {
	received := s.cfg.Steady()
	half := max(0, received.Sub(sent)) / 2
	server = server.Add(half)
	local := s.cfg.Now()
	if server.Sub(local).Abs() <= max(250*time.Millisecond, half+precision) {
		server = local
	}
	s.sample = clockSample{server, received}
}
