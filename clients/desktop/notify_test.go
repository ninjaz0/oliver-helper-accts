package main

import (
	"encoding/json"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func notifySnap(conn string) agent.LocalSnapshot {
	var s agent.LocalSnapshot
	s.Enrolled = true
	s.ConnectionState = conn
	s.Config.NotifyExpiry = true
	return s
}

func ids(ns []notification) []string {
	out := []string{}
	for _, n := range ns {
		out = append(out, n.ID)
	}
	return out
}

func TestNotifyConnectionTransitions(t *testing.T) {
	var r notifyRules
	now := time.Now()
	steps := []struct {
		conn string
		want []string
	}{
		{"online", []string{}},
		{"cert_expired", []string{"cert-expired"}},
		{"cert_expired", []string{}}, // only on the transition
		{"online", []string{}},
		{"revoked", []string{"revoked"}},
		{"revoked", []string{}},
		{"cert_expired", []string{"cert-expired"}},
	}
	for i, st := range steps {
		if got := ids(r.snapshot(notifySnap(st.conn), now)); !reflect.DeepEqual(got, st.want) {
			t.Errorf("step %d (%s): %v, want %v", i, st.conn, got, st.want)
		}
	}

	// Disabled reminders or a signed-out device never notify, but the transition is
	// still tracked so re-enabling does not replay an old one.
	var off notifyRules
	s := notifySnap("revoked")
	s.Config.NotifyExpiry = false
	if got := off.snapshot(s, now); len(got) != 0 {
		t.Errorf("NotifyExpiry=false: %v", ids(got))
	}
	if got := off.snapshot(notifySnap("revoked"), now); len(got) != 0 {
		t.Errorf("re-enabled while still revoked: %v", ids(got))
	}
	unenrolled := notifySnap("cert_expired")
	unenrolled.Enrolled = false
	if got := (&notifyRules{}).snapshot(unenrolled, now); len(got) != 0 {
		t.Errorf("unenrolled: %v", ids(got))
	}
}

func TestNotifyCertExpiringOncePerDayValue(t *testing.T) {
	var r notifyRules
	now := time.Now()
	snap := func(days int, expired bool) agent.LocalSnapshot {
		s := notifySnap("online")
		s.AuthMode = "mtls"
		s.Identity = agent.IdentityInfo{Exists: true, NotAfter: "2027-01-01T00:00:00Z", DaysRemaining: days, Expired: expired}
		return s
	}
	steps := []struct {
		days    int
		expired bool
		want    int
	}{{30, false, 0}, {15, false, 0}, {14, false, 1}, {14, false, 0}, {13, false, 1}, {0, false, 1}, {0, true, 0}}
	for _, st := range steps {
		got := r.snapshot(snap(st.days, st.expired), now)
		if len(got) != st.want {
			t.Errorf("days=%d expired=%v: %v", st.days, st.expired, ids(got))
		}
		if len(got) == 1 && (got[0].ID != "cert-expiring" || got[0].Body == "") {
			t.Errorf("unexpected notification %+v", got[0])
		}
	}
	pw := snap(3, false)
	pw.AuthMode = "password"
	if got := (&notifyRules{}).snapshot(pw, now); len(got) != 0 {
		t.Errorf("password auth has no device certificate: %v", ids(got))
	}
}

func TestNotifyGrantExpiringOncePerGrant(t *testing.T) {
	var r notifyRules
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	snap := func(id string, left time.Duration) agent.LocalSnapshot {
		s := notifySnap("online")
		s.Grant.GrantID = id
		s.Grant.EndsAt = now.Add(left).Format(time.RFC3339)
		return s
	}
	if got := r.snapshot(snap("g1", 45*time.Minute), now); len(got) != 0 {
		t.Errorf("45 min left: %v", ids(got))
	}
	got := r.snapshot(snap("g1", 29*time.Minute+50*time.Second), now)
	if len(got) != 1 || got[0].ID != "grant-expiring-g1" || got[0].Body != "剩余约 29 分钟。" {
		t.Fatalf("29 min left: %+v", got)
	}
	if got := r.snapshot(snap("g1", 10*time.Minute), now); len(got) != 0 {
		t.Errorf("same grant notified twice: %v", ids(got))
	}
	if got := r.snapshot(snap("g2", 20*time.Second), now); len(got) != 1 || got[0].Body != "剩余约 1 分钟。" {
		t.Errorf("new grant, <1 min: %+v", got)
	}
	if got := r.snapshot(snap("g3", -time.Minute), now); len(got) != 0 {
		t.Errorf("already ended: %v", ids(got))
	}
	bad := snap("g4", 5*time.Minute)
	bad.Grant.EndsAt = "soon"
	if got := r.snapshot(bad, now); len(got) != 0 {
		t.Errorf("unparsable end: %v", ids(got))
	}
}

func TestNotifyGrantExpiryIgnoresCollectionCutoff(t *testing.T) {
	var r notifyRules
	now := time.Date(2026, 12, 21, 14, 4, 28, 0, time.UTC)
	s := notifySnap("online")
	s.Lifecycle.ProtocolVersion = 2
	s.ActiveAccount = agent.ActiveAccountRef{Source: "cloud", ID: "g"}
	s.Grant = agent.GrantSnapshot{GrantID: "g", AccountID: "a", Mode: "share", EndsAt: "2026-12-21T14:06:55Z"}
	row := store.DeviceGrantView{ID: "g", AccountID: "a", Kind: "share", Status: "active"}
	for _, rows := range [][]store.DeviceGrantView{
		nil, {{ID: "old", AccountID: "a", Kind: "share", Status: "active", EndsAt: s.Grant.EndsAt}}, {row},
	} {
		s.CloudGrants = rows
		if got := r.snapshot(s, now); len(got) != 0 {
			t.Fatalf("temporary deadline triggered OS notification: %+v", got)
		}
	}
	// The check must not consume this grant's one real expiry reminder.
	s.CloudGrants[0].EndsAt = now.Add(45 * time.Minute).Format(time.RFC3339)
	if got := r.snapshot(s, now); len(got) != 0 {
		t.Fatalf("too early: %+v", got)
	}
	if got := r.snapshot(s, now.Add(15*time.Minute)); len(got) != 1 ||
		got[0].ID != "grant-expiring-g" || got[0].Body != "剩余约 30 分钟。" {
		t.Fatalf("real expiry lost after initial check: %+v", got)
	}
	if got := r.snapshot(s, now.Add(20*time.Minute)); len(got) != 0 {
		t.Fatalf("duplicate: %+v", got)
	}
}

func TestNotifyDesktopRestartThrottled(t *testing.T) {
	var r notifyRules
	t0 := time.Now()
	if got := r.event("desktop_restart_failed", t0); len(got) != 1 || got[0].ID != "desktop-restart" {
		t.Fatalf("first failure: %+v", got)
	}
	if got := r.event("desktop_restart_failed", t0.Add(9*time.Minute)); len(got) != 0 {
		t.Errorf("within 10 minutes: %v", ids(got))
	}
	if got := r.event("desktop_restart_failed", t0.Add(11*time.Minute)); len(got) != 1 {
		t.Errorf("after 10 minutes: %v", ids(got))
	}
	if got := r.event("snapshot", t0); got != nil {
		t.Errorf("other events: %v", ids(got))
	}
}

// recordingBackend counts lifecycle calls.
type recordingBackend struct {
	mu        sync.Mutex
	starts    int
	auths     int
	delivered []string
}

func (rb *recordingBackend) backend(startErr error, allow bool, authErr error) notifyBackend {
	return notifyBackend{
		Start: func() error {
			rb.mu.Lock()
			rb.starts++
			rb.mu.Unlock()
			return startErr
		},
		Authorize: func() (bool, error) {
			rb.mu.Lock()
			rb.auths++
			rb.mu.Unlock()
			return allow, authErr
		},
		Send: func(n notification) error {
			rb.mu.Lock()
			rb.delivered = append(rb.delivered, n.ID)
			rb.mu.Unlock()
			return nil
		},
	}
}

func TestBackendNotifierLifecycle(t *testing.T) {
	cases := []struct {
		name         string
		startErr     error
		consent      bool
		allow        bool
		authErr      error
		wantAuths    int
		wantDelivers int
	}{
		{"no consent needed", nil, false, false, nil, 0, 3},
		{"consent granted", nil, true, true, nil, 1, 3},
		{"consent denied", nil, true, false, nil, 1, 0},
		{"consent error", nil, true, true, errors.New("boom"), 1, 0},
		{"start fails (no bundle id)", errors.New("no bundle"), true, true, nil, 0, 0},
	}
	for _, tc := range cases {
		rb := &recordingBackend{}
		n := &backendNotifier{b: rb.backend(tc.startErr, tc.allow, tc.authErr), needsConsent: tc.consent}
		for range 3 {
			n.notify(notification{ID: "n"})
		}
		waitFor(t, func() bool {
			rb.mu.Lock()
			defer rb.mu.Unlock()
			return rb.starts == 1 && rb.auths == tc.wantAuths && len(rb.delivered) >= tc.wantDelivers
		})
		time.Sleep(20 * time.Millisecond)
		rb.mu.Lock()
		if rb.starts != 1 || rb.auths != tc.wantAuths || len(rb.delivered) != tc.wantDelivers {
			t.Errorf("%s: starts=%d auths=%d delivered=%d", tc.name, rb.starts, rb.auths, len(rb.delivered))
		}
		rb.mu.Unlock()
	}
	noopNotifier{}.notify(notification{}) // must not panic
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestBudgetWarningsOncePerRuleCycle(t *testing.T) {
	r := &notifyRules{}
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	s := notifySnap("online")
	b := agent.RemoteBudget{ID: "rule", State: "enforce", Status: "ok", Limit: 100, ResetAt: now.Add(time.Hour).Unix(), Warning: 80}
	for i, threshold := range []int{80, 80, 95, 80, 95, 100, 100} {
		b.Warning = threshold
		if threshold == 100 {
			b.Status = "exhausted"
		}
		s.Budgets = []agent.RemoteBudget{b}
		got := r.snapshot(s, now)
		if (len(got) == 1) != (i == 0 || i == 2 || i == 5) {
			t.Fatalf("threshold %d at %d: %+v", threshold, i, got)
		}
	}
	b.State = "observe"
	b.ResetAt += 86400
	b.Warning, b.Status = 80, "ok"
	s.Budgets = []agent.RemoteBudget{b}
	if got := r.snapshot(s, now); len(got) != 0 {
		t.Fatal("trial rule should not notify", got)
	}
	s.Budgets[0].State = "enforce"
	if got := r.snapshot(s, now); len(got) != 1 {
		t.Fatal("new period needs a fresh warning", got)
	}
}

func TestBudgetReplenishedAndExhaustedAgain(t *testing.T) {
	r := &notifyRules{}
	s := notifySnap("online")
	s.Budgets = []agent.RemoteBudget{{ID: "a", State: "enforce", Status: "exhausted", Warning: 100, Limit: 10, ResetAt: 500}}
	now := time.Unix(1, 0)
	first := r.snapshot(s, now)
	s.Budgets[0].Remaining = 5
	s.Budgets[0].Status = "ok"
	s.Budgets[0].Warning = 0
	if len(r.snapshot(s, now)) != 0 {
		t.Fatal("unexpected notification on top-up")
	}
	s.Budgets[0].Remaining = 0
	s.Budgets[0].Status = "exhausted"
	s.Budgets[0].Warning = 100
	second := r.snapshot(s, now)
	if len(first) != 1 || len(second) != 1 || first[0].ID == second[0].ID || len(r.snapshot(s, now)) != 0 {
		t.Fatal(first, second)
	}
	r = &notifyRules{}
	for i, seq := range []int64{1, 1, 2, 1, 2} {
		if _, sent := r.budgetWarning(s.Budgets[0], seq); sent != (i == 0 || i == 2) {
			t.Fatalf("seq %d at %d", seq, i)
		}
	}
}
func TestNotificationConsentRecovery(t *testing.T) {
	var allowed atomic.Bool
	var prompts, sent atomic.Int32
	n := &backendNotifier{needsConsent: true, b: notifyBackend{
		Check:     func() (bool, error) { return allowed.Load(), nil },
		Authorize: func() (bool, error) { prompts.Add(1); return false, nil },
		Send:      func(notification) error { sent.Add(1); return nil },
	}}
	n.notify(notification{})
	waitFor(t, func() bool { return n.status() == "denied" })
	allowed.Store(true)
	n.refresh()
	waitFor(t, func() bool { return n.status() == "authorized" })
	n.notify(notification{})
	waitFor(t, func() bool { return sent.Load() == 1 })
	if prompts.Load() != 1 {
		t.Fatal("requested again")
	}
}

func TestNewHelperBudgetCountersSurviveOldSnapshotType(t *testing.T) {
	var r notifyRules
	for i, n := range []int64{1, 1, 2, 2} {
		raw, _ := json.Marshal(map[string]any{"budgets": []any{map[string]any{"id": "rule", "warning": 100, "state": "enforce", "status": "exhausted", "limit": 50, "exhaustionSeq": n}}})
		s := notifySnap("online")
		if err := json.Unmarshal(raw, &s); err != nil {
			t.Fatal(err)
		}
		pushed := pushSnapshot(s, raw).(desktopSnapshot)
		got := r.snapshotWithSequences(pushed.LocalSnapshot, time.Now(), pushed.exhaustion)
		if (len(got) == 1) != (i%2 == 0) {
			t.Fatal(i, got)
		}
	}
}

func TestNotificationChannelStates(t *testing.T) {
	status := "disabled"
	n := &backendNotifier{channelStatus: func() string { return status }}
	if n.ready(false) || n.status() != "disabled" {
		t.Fatal(n.status())
	}
	status = "unknown"
	if !n.ready(false) || n.status() != "unknown" {
		t.Fatal(n.status())
	}
	status = "authorized"
	if !n.ready(false) || n.status() != "authorized" {
		t.Fatal(n.status())
	}
	n = &backendNotifier{b: notifyBackend{Start: func() error { return errors.New("failed") }}}
	if n.ready(false) || n.status() != "unavailable" {
		t.Fatal(n.status())
	}
}
