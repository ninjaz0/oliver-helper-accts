package agent

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agentusage"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func meteredSnapshot() LocalSnapshot {
	return LocalSnapshot{
		Enrolled: true, ConnectionState: "online", TenantAccessMode: store.AccessPoolManaged, CanRequestSwap: true,
		Lifecycle:     LifecycleSnapshot{ProtocolVersion: 2, Phase: "active", Epoch: 1},
		Grant:         GrantSnapshot{GrantID: "g", AccountID: "a", DeviceSeq: 2, Mode: "share", EndsAt: "2026-12-21T14:06:55Z"},
		ActiveAccount: ActiveAccountRef{"cloud", "g"},
		CloudGrants:   []store.DeviceGrantView{{ID: "g", AccountID: "a", Kind: "share", Status: "active"}},
		Usage:         &agentusage.StatusSnapshot{State: "partial", PartialReason: "unconfirmed_coverage"},
		Budgets:       []RemoteBudget{{State: "enforce", Status: "ok", Limit: 1000, Remaining: 995}},
	}
}

func TestGrantExpiryUsesAssignmentTerm(t *testing.T) {
	now, _ := ParseISO8601("2026-12-21T14:04:28Z")
	for _, tc := range []struct {
		name, endsAt, remaining string
		notice, shortened       bool
	}{
		{"permanent", "", "长期有效", false, true},
		{"later today", "2026-12-21T16:04:28Z", "剩 2 小时", false, true},
		{"expires within hour", "2026-12-21T14:49:28Z", "剩 45 分钟", true, true},
		{"really two minutes", "2026-12-21T14:06:55Z", "剩 2 分钟", true, false},
		{"malformed", "bad", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := meteredSnapshot()
			s.CloudGrants[0].EndsAt = tc.endsAt
			v := BuildSnapshotView(s, now)
			term := s.CurrentGrantExpiry()
			if term.Source != "grant_list" || term.Permanent != (tc.endsAt == "") || term.DeliveryShortened != tc.shortened ||
				len(v.SwitcherItems) != 1 || v.SwitcherItems[0].Remaining != tc.remaining {
				t.Fatal(term, v.SwitcherItems)
			}
			if tc.notice {
				if len(v.Notices) != 1 || v.Notices[0].Text != "当前授权即将到期，"+tc.remaining+"。" || v.Notices[0].Action != "request_swap" {
					t.Fatal(v.Notices)
				}
			} else if len(v.Notices) != 0 {
				t.Fatal(v.Notices)
			}
		})
	}

	s := meteredSnapshot()
	s.Usage.State = "active"
	s.Grant.EndsAt = now.Add(-time.Minute).Format(time.RFC3339)
	if v := BuildSnapshotView(s, now); len(v.Notices) != 0 || v.SwitcherItems[0].Remaining != "长期有效" {
		t.Fatal("stale push after healthy heartbeat", v.Notices, v.SwitcherItems)
	}
}

func TestGrantExpiryWaitsForCurrentAssignment(t *testing.T) {
	now, _ := ParseISO8601("2026-12-21T14:04:28Z")
	for _, tc := range []string{"missing", "replaced", "other_account", "standby", "personal", "cleaned", "wrong_mode", "switching"} {
		t.Run(tc, func(t *testing.T) {
			s := meteredSnapshot()
			s.CloudGrants[0].EndsAt = now.Add(3 * time.Minute).Format(time.RFC3339)
			switch tc {
			case "missing":
				s.CloudGrants, s.Budgets = nil, nil
			case "replaced":
				s.CloudGrants[0].ID = "previous"
			case "other_account":
				s.CloudGrants[0].AccountID = "another"
			case "standby":
				s.CloudGrants[0].Status = "standby"
			case "personal":
				s.ActiveAccount.Source = "personal"
			case "cleaned":
				s.OfflineWiped = true
			case "wrong_mode":
				s.CloudGrants[0].Kind = "lease"
			case "switching":
				s.ActiveAccount.ID = "next"
			}
			if exp := s.CurrentGrantExpiry(); exp.Source != "unknown" || exp.EndsAt != "" || exp.Permanent {
				t.Fatal("unconfirmed assignment", exp)
			}
			for _, n := range BuildSnapshotView(s, now).Notices {
				if n.ID == "grant_expiring" {
					t.Fatal(n)
				}
			}
		})
	}
}

func TestUsageCheckRequiresLiveConfirmation(t *testing.T) {
	s := meteredSnapshot()
	start, _ := ParseISO8601("2026-12-21T14:03:55Z")
	cutoff, _ := ParseISO8601(s.Grant.EndsAt)
	now := start.Add(33 * time.Second)
	clock := func() time.Time { return now }
	c := &Core{Now: clock, NowMono: clock, Steady: clock}
	c.usageEvidence = agentusage.Evidence{Active: true, Epoch: 1, DeviceSeq: 2, GrantID: "g", AccountID: "a", StartedAt: start}
	if c.usageCheckPending(&s) {
		t.Fatal("persisted delivery without a current confirmation")
	}
	c.confirm = &confirmation{grantID: "g", deviceSeq: 2, serverEndsAt: cutoff, deadlineWall: start.Add(2 * time.Minute), deadlineMono: start.Add(2 * time.Minute)}
	before := *c.confirm
	s.UsageCheckPending = c.usageCheckPending(&s)
	if !s.UsageCheckPending || before != *c.confirm {
		t.Fatal("missing check or snapshot mutated confirmation")
	}
	for _, reason := range []string{"unconfirmed_coverage", "compressed_in_window", "sync_error", "collector_error"} {
		s.Usage.PartialReason = reason
		v := BuildSnapshotView(s, now)
		if len(v.Notices) != 1 || v.Notices[0].ID != "usage_check" || v.Notices[0].Action != "" ||
			strings.ContainsAny(v.Notices[0].Text, "0123456789") || strings.Contains(v.Notices[0].Text, "到期") {
			t.Fatal(reason, v.Notices)
		}
		if reason == "collector_error" && (v.Notices[0].Tone != "warn" || !strings.Contains(v.Notices[0].Text, "导出诊断")) {
			t.Fatal(v.Notices)
		}
	}
	s.Usage.State = "degraded"
	if !c.usageCheckPending(&s) {
		t.Fatal("stopped collector lost its warning")
	}
	s.Usage.State = "partial"
	s.Usage.NeedsNewSession = true
	if n := BuildSnapshotView(s, now).Notices; len(n) != 1 || n[0].ID != "usage_identity_gap" {
		t.Fatal(n)
	}
	for _, tc := range []string{"active", "initial", "inactive", "other_rule", "early", "stale", "expired", "changed", "previous_confirmation", "previous_account", "no_rule", "offline"} {
		t.Run(tc, func(t *testing.T) {
			s := meteredSnapshot()
			now = start.Add(33 * time.Second)
			switch tc {
			case "active":
				s.Usage.State = "active"
			case "initial":
				s.Usage.PartialReason = ""
			case "inactive":
				s.Usage.PartialReason = "inactive"
			case "other_rule":
				s.CloudGrants[0].EndsAt = s.Grant.EndsAt
			case "early":
				now = start.Add(10 * time.Second)
			case "stale":
				s.Lifecycle.Epoch++
			case "expired":
				now = start.Add(120 * time.Second)
			case "changed":
				s.Grant.DeviceSeq++
			case "previous_confirmation":
				c.confirm.deviceSeq--
				defer func() { c.confirm.deviceSeq++ }()
			case "previous_account":
				s.Grant.AccountID, s.CloudGrants[0].AccountID = "other", "other"
			case "no_rule":
				s.Budgets[0].State = "observe"
			case "offline":
				s.ConnectionState = "reconnecting"
			}
			if c.usageCheckPending(&s) {
				t.Fatal("spurious collection notice")
			}
		})
	}
}

func TestDisplayTermDoesNotExtendConfirmation(t *testing.T) {
	stream, push := usageStream(t, "share", false)
	c := stream.core
	push.EndsAt = c.confirm.serverTime.Add(45 * time.Second).Format(time.RFC3339)
	if ack, err := stream.apply(t.Context(), push); err != nil || !ack.OK {
		t.Fatal(ack, err)
	}
	c.cloudGrants = []store.DeviceGrantView{{ID: push.GrantID, AccountID: push.AccountID, Kind: push.Mode, Status: "active"}}
	s := c.snapshot(nil)
	if !s.CurrentGrantExpiry().Permanent || s.Grant.EndsAt != push.EndsAt || c.confirm.deadlineWall.Sub(c.confirm.sent.wall) != 45*time.Second {
		t.Fatal("display changed the enforced cutoff", s.CurrentGrantExpiry(), c.confirm.deadlineWall)
	}
	diag, err := c.dispatch(t.Context(), "export_diagnostics", nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(diag.(map[string]any)["grantExpiry"])
	if err != nil || string(raw) != `{"source":"grant_list","permanent":true,"deliveryShortened":true}` {
		t.Fatalf("expiry diagnostics = %s, %v", raw, err)
	}
}

// A server cannot allow a computer more than a day without contact, nor more
// than the service lasts.
func TestTimeWithoutContact(t *testing.T) {
	at := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		grace int64
		ends  time.Duration
		want  time.Duration
	}{
		{0, 0, 2 * time.Minute}, {-5, 0, 2 * time.Minute}, {10, 0, 2 * time.Minute}, {3600, 0, time.Hour}, {86400, 0, 24 * time.Hour},
		{1 << 40, 0, 24 * time.Hour}, {86400, 5 * time.Hour, 5 * time.Hour}, {0, time.Minute, time.Minute},
	} {
		m := hub.ServerMessage{Decision: "active", ConnID: 1, ReqID: "r", GrantID: "g", Mode: "share", ServerTime: at.Format(time.RFC3339), GraceSeconds: c.grace}
		if c.ends > 0 {
			m.EndsAt = at.Add(c.ends).Format(time.RFC3339)
		}
		a, err := confirmed(m, sentAt{at, at})
		if err != nil {
			t.Fatal(err)
		}
		if got := a.deadlineWall.Sub(at); got != c.want || a.deadlineMono.Sub(at) != c.want {
			t.Errorf("%+v allows %s", c, got)
		}
	}
}
