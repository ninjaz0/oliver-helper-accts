package agent

import (
	"slices"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

// GrantExpiry is for display only. Diagnostics record how the term was
// resolved without exposing dates or account identifiers.
type GrantExpiry struct {
	EndsAt            string `json:"-"`
	Source            string `json:"source"`
	Permanent         bool   `json:"permanent"`
	DeliveryShortened bool   `json:"deliveryShortened"`
}

// CurrentGrantExpiry resolves the assignment shown in the account list.
// A v2 push can expire much earlier for a budget check. Never substitute
// that cutoff for a missing, retired or not-yet-synced assignment.
func (s *LocalSnapshot) CurrentGrantExpiry() GrantExpiry {
	g := s.Grant
	unknown := GrantExpiry{Source: "unknown"}
	if g.GrantID == "" || s.OfflineWiped || g.OfflineWiped || g.Returning || g.ReturnWiped || s.PersonalSwitch {
		return unknown
	}
	if s.Lifecycle.ProtocolVersion != 2 {
		return GrantExpiry{Source: "local", EndsAt: g.EndsAt, Permanent: g.EndsAt == ""}
	}
	if s.ActiveAccount.Source != "cloud" || s.ActiveAccount.ID != g.GrantID {
		return unknown
	}
	for _, row := range s.CloudGrants {
		if row.ID != g.GrantID {
			continue
		}
		if row.Status != store.GrantStatusActive || row.Kind != g.Mode || row.AccountID != g.AccountID {
			return unknown
		}
		exp := GrantExpiry{Source: "grant_list", EndsAt: row.EndsAt, Permanent: row.EndsAt == ""}
		if cutoff, ok := ParseISO8601(g.EndsAt); ok {
			exp.DeliveryShortened = exp.after(cutoff)
		}
		return exp
	}
	return unknown
}

// Renewed says that another account takes over when the current one ends, so
// nobody has to be warned.
func (s *LocalSnapshot) Renewed() bool {
	return s.ExclusiveState != nil && s.Grant.AccountID != "" && slices.ContainsFunc(s.ExclusiveAccounts, func(a store.ExclusiveCard) bool {
		return a.ID == s.Grant.AccountID && a.Renewed
	})
}

func (e GrantExpiry) after(cutoff time.Time) bool {
	end, ok := ParseISO8601(e.EndsAt)
	return e.Permanent || ok && end.After(cutoff)
}

// A visible rule may belong to another pool. Require a shorter live
// confirmation for this installation, including rules enabled mid-session.
// A saved delivery deadline alone cannot establish that a check is pending.
func (c *Core) usageCheckPending(s *LocalSnapshot) bool {
	u := s.Usage
	if s.ConnectionState != "online" || s.Grant.Mode != store.GrantShare || s.Lifecycle.Phase != "active" ||
		u == nil || (u.State != usage.StatePartial && u.State != usage.StateDegraded) ||
		u.PartialReason == "" || u.PartialReason == "inactive" || u.NeedsNewSession ||
		!slices.ContainsFunc(s.Budgets, func(b RemoteBudget) bool { return b.State == "enforce" }) {
		return false
	}
	exp := s.CurrentGrantExpiry()
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	ev := &c.usageEvidence
	if c.confirm == nil || c.confirm.serverEndsAt.IsZero() || c.confirm.grantID != s.Grant.GrantID ||
		c.confirm.deviceSeq != s.Grant.DeviceSeq || !ev.Active || ev.Epoch != s.Lifecycle.Epoch ||
		ev.GrantID != s.Grant.GrantID || ev.AccountID != s.Grant.AccountID || ev.DeviceSeq != s.Grant.DeviceSeq {
		return false
	}
	// Let the first two coverage probes finish. Checking a copy keeps a UI
	// read from changing the monotonic clock guard used by the stream.
	a, now := *c.confirm, c.clock()
	return now.wall.Sub(ev.StartedAt) >= 30*time.Second && a.valid(now) && exp.after(a.serverEndsAt)
}
