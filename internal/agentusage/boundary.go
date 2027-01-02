package agentusage

import (
	"slices"
	"time"
)

// A handoff can finish before the worker wakes. Keep the last observation
// in memory only, across repeated cleanup notifications in the same run.
type endObservation struct {
	prior      *Evidence
	at, steady time.Time
	homes      map[string]string
}

func (r *Runtime) observeEnd(prior *Evidence) *endObservation {
	at := r.cfg.Now()
	if !r.valid(prior, at) || r.cfg.Probe == nil {
		return nil
	}
	return &endObservation{prior: prior, at: at, steady: r.cfg.Steady()}
}

func (r *Runtime) confirmEnd(end *endObservation) {
	end.homes = map[string]string{}
	for _, path := range end.prior.Homes {
		id, link, err := DirIdentity(path)
		if err == nil && !link && r.cfg.Probe(path, *end.prior).matches(end.prior) {
			end.homes[path] = id
		}
	}
	if !r.valid(end.prior, r.cfg.Now()) {
		clear(end.homes)
	}
}

// PublishEnd is called before Core releases the files. Only check the
// existing markers here. The worker owns all inventory and database work.
func (r *Runtime) PublishEnd(ev Evidence) {
	if end := r.observeEnd(r.ev.Load()); end != nil {
		r.confirmEnd(end)
		ev.end = end
	}
	r.PublishEvidence(ev)
}

func (s *session) extendEnd(stopped *Evidence) error {
	if stopped == nil || s.prev == nil {
		return nil
	}
	saved := stopped.end
	// A new grant may already have replaced the idle notification.
	if saved == nil {
		saved = s.lastEnd.Load()
	}
	if saved == nil {
		return nil
	}
	end := *saved
	if !sameEvidence(s.prev, end.prior) || s.clockChanged(end.at, end.steady) || end.at.Sub(s.lastProbe) > 2*s.cfg.ProbeInterval || !end.at.After(s.lastProbe) {
		return nil
	}
	if end.homes == nil {
		s.confirmEnd(&end)
	}
	for i := range s.confirmedHomes {
		h := &s.confirmedHomes[i]
		if end.homes[h.path] != h.identity || h.identity == "" {
			continue
		}
		to := end.at.UnixMilli()
		res, err := s.db.Exec(`UPDATE auth_coverage SET to_ms=? WHERE id=? AND target_ns=? AND closed=0 AND to_ms=?`, to, h.coverageID, s.ns, h.to)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 1 {
			h.to = to
		}
	}
	return nil
}

func reconnect(a, b *Evidence) bool {
	return a != nil && b != nil && a.RunID != "" && a.RunID == b.RunID && a.Epoch == b.Epoch && a.Revision+1 == b.Revision &&
		a.DeviceSeq == b.DeviceSeq && a.ServerURL == b.ServerURL && a.DeviceID == b.DeviceID && a.TenantID == b.TenantID &&
		a.GrantID == b.GrantID && a.AccountID == b.AccountID && a.Mode == b.Mode && a.ChatGPTAccountID == b.ChatGPTAccountID &&
		a.ChatGPTUserID == b.ChatGPTUserID && slices.Equal(a.Homes, b.Homes) && b.StartedAt.After(a.StartedAt)
}
