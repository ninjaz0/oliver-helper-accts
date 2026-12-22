package store

import (
	"bytes"
	"errors"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func TestInstallationIDCreatedOnceAndPersisted(t *testing.T) {
	v, err := vault.New(bytes.Repeat([]byte{3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "accts.db")
	st, err := Open(path, v)
	if err != nil {
		t.Fatal(err)
	}
	id := st.InstallationID()
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(id) {
		t.Fatalf("installation id must be 128-bit lowercase hex, got %q", id)
	}
	st.Close()

	for range 2 {
		st, err = Open(path, v)
		if err != nil {
			t.Fatal(err)
		}
		if got := st.InstallationID(); got != id {
			t.Fatalf("installation id changed on reopen: %q -> %q", id, got)
		}
		var rows int
		if err := st.db.QueryRow(`SELECT count(*) FROM meta WHERE key='installation_id'`).Scan(&rows); err != nil || rows != 1 {
			t.Fatalf("expected exactly one installation_id row, got %d %v", rows, err)
		}
		st.Close()
	}

	if other := openTestStore(t); other.InstallationID() == id {
		t.Fatal("separate databases must get distinct installation ids")
	}

	// A corrupted (empty) identity must fail closed instead of being regenerated.
	st, err = Open(path, v)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`UPDATE meta SET value='' WHERE key='installation_id'`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if st, err := Open(path, v); err == nil {
		st.Close()
		t.Fatal("empty installation_id must be rejected")
	}
}

// usageFixture holds two devices of one tenant plus share accounts.
type usageFixture struct {
	t      *testing.T
	st     *Store
	now    time.Time
	tenant string
	dev1   string
	dev2   string
	acc    []string
}

func newUsageFixture(t *testing.T, accounts int) *usageFixture {
	t.Helper()
	f := &usageFixture{t: t, st: openTestStore(t), now: time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)}
	f.st.SetClock(func() time.Time { return f.now })
	var err error
	f.tenant, err = f.st.CreateTenant(TenantInput{Username: NewID("u"), Password: "password-123456",
		Name: "UsageTenant", MaxDevices: 5, MaxSharedGrants: 10, MaxLeases: 2}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	f.dev1 = registerTestDevice(t, f.st, f.tenant).ID
	f.dev2 = registerTestDevice(t, f.st, f.tenant).ID
	for i := range accounts {
		label := NewID("acc")
		id, _, _, err := f.st.UpsertAccount(AccountUpsertInput{
			Label: label, Email: label + "@example.com", ChatGPTAccountID: "cg-" + label, ChatGPTUserID: "u-" + label, PlanType: "plus",
			MaxShared: 5, ATExpiresAt: f.now.Add(6 * time.Hour).Unix(),
			Bundle: vault.TokenBundle{AccessToken: "at", RefreshToken: "rt-" + label, ChatGPTAccountID: "cg-" + label},
		})
		if err != nil {
			t.Fatalf("account %d: %v", i, err)
		}
		f.acc = append(f.acc, id)
	}
	return f
}

func (f *usageFixture) share(acc, dev string, minutes int) Grant {
	f.t.Helper()
	g, _, err := f.st.CreateShareGrant(acc, dev, "", minutes, "platform")
	if err != nil {
		f.t.Fatal(err)
	}
	return g
}

func TestLookupGrantsForUsageBatchAndDeviceIsolation(t *testing.T) {
	f := newUsageFixture(t, 3)
	g1 := f.share(f.acc[0], f.dev1, 60)
	g2 := f.share(f.acc[1], f.dev1, 120)
	foreign := f.share(f.acc[2], f.dev2, 60)
	f.now = f.now.Add(time.Minute)
	if _, _, err := f.st.ReleaseGrant(g1.ID, "", false, "platform"); err != nil {
		t.Fatal(err)
	}

	got, err := f.st.LookupGrantsForUsage(f.dev1, []string{g1.ID, g2.ID, g1.ID, "", foreign.ID, "grt_missing"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("expected the two dev1 grants, got %+v", got)
	}
	if _, ok := got[foreign.ID]; ok {
		t.Fatal("grant of another device must never be returned")
	}
	want1 := UsageGrantInfo{ID: g1.ID, TenantID: f.tenant, DeviceID: f.dev1, AccountID: f.acc[0], Kind: GrantShare,
		Status: GrantStatusRevoked, StartsAt: g1.StartsAt, EndsAt: g1.EndsAt, ClosedAt: f.now.Unix()}
	if got[g1.ID] != want1 {
		t.Fatalf("g1 = %+v, want %+v", got[g1.ID], want1)
	}
	if g := got[g2.ID]; g.Status != GrantStatusStandby && g.Status != GrantStatusActive || g.EndsAt != g2.EndsAt || g.ClosedAt != 0 || g.AccountID != f.acc[1] {
		t.Fatalf("g2 = %+v", g)
	}

	for _, ids := range [][]string{nil, {}, {""}} {
		got, err := f.st.LookupGrantsForUsage(f.dev1, ids)
		if err != nil || got == nil || len(got) != 0 {
			t.Fatalf("empty input %v: %v %v", ids, got, err)
		}
	}
	if got, err := f.st.LookupGrantsForUsage("", []string{g1.ID}); err != nil || len(got) != 0 {
		t.Fatalf("empty device must match nothing: %v %v", got, err)
	}
	if got, err := f.st.LookupGrantsForUsage(f.dev2, []string{foreign.ID, g2.ID}); err != nil || len(got) != 1 || got[foreign.ID].DeviceID != f.dev2 {
		t.Fatalf("dev2 lookup: %v %v", got, err)
	}
}

func TestLookupUsageDisplayNamesSurvivesDeletion(t *testing.T) {
	f := newUsageFixture(t, 2)
	acc0, err := f.st.GetAccount(f.acc[0])
	if err != nil {
		t.Fatal(err)
	}
	// An account without an email falls back to the generic tenant-facing name.
	noEmail, _, _, err := f.st.UpsertAccount(AccountUpsertInput{Label: "admin-note", ChatGPTAccountID: "cg-ne", PlanType: "team",
		Bundle: vault.TokenBundle{AccessToken: "at", RefreshToken: "rt-ne", ChatGPTAccountID: "cg-ne"}})
	if err != nil {
		t.Fatal(err)
	}
	retired, err := f.st.GetAccount(f.acc[1])
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.DeleteAccount(f.acc[1], "platform"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.db.Exec(`DELETE FROM devices WHERE id=?`, f.dev2); err != nil {
		t.Fatal(err)
	}
	other, err := f.st.CreateTenant(TenantInput{Username: NewID("u"), Password: "password-123456", Name: "Gone"}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.db.Exec(`DELETE FROM tenants WHERE id=?`, other); err != nil {
		t.Fatal(err)
	}

	names, err := f.st.LookupUsageDisplayNames(
		[]string{f.tenant, other, f.tenant, ""},
		[]string{f.acc[0], f.acc[1], noEmail, f.acc[0]},
		[]string{f.dev1, f.dev2, f.dev1},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(names.Tenants) != 1 || names.Tenants[f.tenant] != "UsageTenant" {
		t.Fatalf("tenants: %v", names.Tenants)
	}
	if len(names.Devices) != 1 || names.Devices[f.dev1] != "test" {
		t.Fatalf("devices: %v", names.Devices)
	}
	if len(names.Accounts) != 3 {
		t.Fatalf("accounts: %+v", names.Accounts)
	}
	if a := names.Accounts[f.acc[0]]; a != (UsageAccountDisplay{ID: f.acc[0], Label: acc0.Label, TenantName: acc0.Email, PlanType: "plus"}) {
		t.Fatalf("live account: %+v", a)
	}
	if a := names.Accounts[f.acc[1]]; a != (UsageAccountDisplay{ID: f.acc[1], Deleted: true, Label: "已删除 · " + retired.Email, TenantName: "已移除的账号", PlanType: retired.PlanType}) {
		t.Fatalf("deleted account: %+v", a)
	}
	if a := names.Accounts[noEmail]; a.TenantName != TenantAccountName("") || a.Label != "admin-note" || a.PlanType != "team" || a.Deleted {
		t.Fatalf("account without email: %+v", a)
	}

	empty, err := f.st.LookupUsageDisplayNames(nil, []string{}, []string{""})
	if err != nil || empty.Tenants == nil || empty.Accounts == nil || empty.Devices == nil ||
		len(empty.Tenants)+len(empty.Accounts)+len(empty.Devices) != 0 {
		t.Fatalf("empty lookup: %+v %v", empty, err)
	}

	// More IDs than one query chunk.
	many := []string{f.acc[0]}
	for range displayLookupChunk + 5 {
		many = append(many, NewID("acc"))
	}
	big, err := f.st.LookupUsageDisplayNames(nil, many, nil)
	if err != nil || len(big.Accounts) != len(many) || big.Accounts[f.acc[0]].Deleted {
		t.Fatalf("chunked lookup: %d %v", len(big.Accounts), err)
	}

	for id, want := range map[string]bool{f.tenant: true, other: false, "": false, "ten_missing": false} {
		if got, err := f.st.TenantExists(id); err != nil || got != want {
			t.Fatalf("TenantExists(%q) = %v %v, want %v", id, got, err, want)
		}
	}
}

// activityRecorder captures hook events and checks, from inside the hook,
// that each transition is already committed and the connection is free.
type activityRecorder struct {
	t      *testing.T
	st     *Store
	mu     sync.Mutex
	events []GrantActivityEvent
}

func recordActivity(t *testing.T, st *Store) *activityRecorder {
	r := &activityRecorder{t: t, st: st}
	st.SetOnGrantActivity(func(ev GrantActivityEvent) {
		var status, outcome string
		// MaxOpenConns=1: this query would deadlock if called inside the tx.
		if err := st.db.QueryRow(`SELECT status, return_outcome FROM grants WHERE id=?`, ev.GrantID).Scan(&status, &outcome); err != nil {
			t.Errorf("hook for %s: grant not readable: %v", ev.GrantID, err)
		} else if !committedAs(ev.Action, status, outcome) {
			t.Errorf("hook %s for %s ran before commit: status=%s outcome=%s", ev.Action, ev.GrantID, status, outcome)
		}
		r.mu.Lock()
		r.events = append(r.events, ev)
		r.mu.Unlock()
	})
	return r
}

func committedAs(action, status, outcome string) bool {
	switch action {
	case GrantActivityActivated:
		return status == GrantStatusActive
	case GrantActivityStandby:
		return status == GrantStatusStandby
	case GrantActivityReturned:
		return outcome == "returned" && (status == GrantStatusRevoked || status == GrantStatusExpired)
	default:
		return status == action
	}
}

type act struct{ grant, action string }

func (r *activityRecorder) take() []act {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []act
	for _, ev := range r.events {
		if ev.AtMs != r.st.now().UnixMilli() || ev.TenantID == "" || ev.DeviceID == "" || ev.AccountID == "" {
			r.t.Errorf("incomplete event %+v", ev)
		}
		out = append(out, act{ev.GrantID, ev.Action})
	}
	r.events = nil
	return out
}

func (r *activityRecorder) expect(step string, want ...act) {
	r.t.Helper()
	if got := r.take(); !slices.Equal(got, want) {
		r.t.Fatalf("%s: events %v, want %v", step, got, want)
	}
}

func TestGrantActivityShareLifecycle(t *testing.T) {
	f := newUsageFixture(t, 4)
	rec := recordActivity(t, f.st)

	g1 := f.share(f.acc[0], f.dev1, 60)
	rec.expect("create active", act{g1.ID, GrantActivityActivated})
	g2 := f.share(f.acc[1], f.dev1, 60)
	rec.expect("create standby", act{g2.ID, GrantActivityStandby})
	if _, _, err := f.st.CreateShareGrant(f.acc[1], f.dev1, "", 60, "platform"); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate: %v", err)
	}
	rec.expect("rolled-back create")

	if _, _, err := f.st.SwitchActiveGrant(f.dev1, g2.ID); err != nil {
		t.Fatal(err)
	}
	rec.expect("switch", act{g1.ID, GrantActivityStandby}, act{g2.ID, GrantActivityActivated})
	if _, _, err := f.st.SwitchActiveGrant(f.dev1, "grt_missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("switch to missing: %v", err)
	}
	rec.expect("rolled-back switch")
	if _, _, err := f.st.SwitchActiveGrant(f.dev1, g2.ID); err != nil {
		t.Fatal(err)
	}
	rec.expect("no-op switch")

	if err := f.st.StopDispatch(f.dev1); err != nil {
		t.Fatal(err)
	}
	rec.expect("stop", act{g2.ID, GrantActivityStandby})
	if err := f.st.StopDispatch(f.dev1); err != nil {
		t.Fatal(err)
	}
	rec.expect("repeated stop")

	rotated, _, err := f.st.RotateShareGrant(g1.ID, f.acc[2], "", "platform")
	if err != nil {
		t.Fatal(err)
	}
	rec.expect("rotate", act{g1.ID, GrantActivityRevoked}, act{rotated.ID, GrantActivityStandby})

	if _, _, err := f.st.ReleaseGrant(g2.ID, "", false, "platform"); err != nil {
		t.Fatal(err)
	}
	rec.expect("release", act{g2.ID, GrantActivityRevoked})
	if _, _, err := f.st.ReleaseGrant(g2.ID, "", false, "platform"); !errors.Is(err, ErrConflict) {
		t.Fatalf("second release: %v", err)
	}
	rec.expect("rolled-back release")

	g3 := f.share(f.acc[3], f.dev2, 60)
	rec.expect("dev2 create", act{g3.ID, GrantActivityActivated})
	if err := f.st.LogoutDevice(f.dev2); err != nil {
		t.Fatal(err)
	}
	rec.expect("logout", act{g3.ID, GrantActivityRevoked})

	if _, err := f.st.RevokeDevice(f.dev1, "", "", "platform"); err != nil {
		t.Fatal(err)
	}
	rec.expect("revoke", act{rotated.ID, GrantActivityRevoked})
	if _, err := f.st.RevokeDevice(f.dev1, "", "", "platform"); !errors.Is(err, ErrConflict) {
		t.Fatalf("second revoke: %v", err)
	}
	rec.expect("rolled-back revoke")
}

func TestGrantActivityExpiry(t *testing.T) {
	f := newUsageFixture(t, 2)
	g1 := f.share(f.acc[0], f.dev1, 30)
	g2 := f.share(f.acc[1], f.dev2, 30)
	rec := recordActivity(t, f.st)
	f.now = f.now.Add(time.Hour)

	// A contact whose transaction rolls back must not report the expiry it found.
	if _, _, err := f.st.SwitchActiveGrant(f.dev1, "grt_missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("switch: %v", err)
	}
	rec.expect("rolled-back contact")
	if got, _ := f.st.LookupGrantsForUsage(f.dev1, []string{g1.ID}); got[g1.ID].Status != GrantStatusActive {
		t.Fatalf("rolled-back expiry persisted: %+v", got[g1.ID])
	}

	// A committed contact reports it.
	if _, err := f.st.CheckContact(f.dev1, Contact{Type: "connect"}); err != nil {
		t.Fatal(err)
	}
	rec.expect("contact expiry", act{g1.ID, GrantActivityExpired})

	shares, _, _, err := f.st.ExpireGrants(0)
	if err != nil || len(shares) != 1 || shares[0].ID != g2.ID {
		t.Fatalf("expire: %v %v", shares, err)
	}
	rec.expect("scheduler expiry", act{g2.ID, GrantActivityExpired})
	if _, _, _, err := f.st.ExpireGrants(0); err != nil {
		t.Fatal(err)
	}
	rec.expect("idempotent expiry")
}

func TestGrantActivityLeases(t *testing.T) {
	st := openTestStore(t)
	now := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	st.SetClock(func() time.Time { return now })
	rec := recordActivity(t, st)

	// Lease return completes with "returned".
	g, a, b := makeLease(t, st)
	rec.expect("lease create", act{g.ID, GrantActivityActivated})
	if err := st.RecordGrantAck(g.ID, g.DeviceID, a.Generation); err != nil {
		t.Fatal(err)
	}
	b.RefreshToken = "final"
	final, err := st.StageLeaseReturnUpload(g.ID, a.ID, g.DeviceID, a.Generation+1, b, a.ChatGPTAccountID, "user", 0)
	if err != nil {
		t.Fatal(err)
	}
	rec.expect("staged return is still open")
	if err := st.ConfirmLeaseReturnWipe(g.ID, a.ID, g.DeviceID, final-1, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale confirm: %v", err)
	}
	rec.expect("rolled-back confirm")
	if err := st.ConfirmLeaseReturnWipe(g.ID, a.ID, g.DeviceID, final, true); err != nil {
		t.Fatal(err)
	}
	rec.expect("returned", act{g.ID, GrantActivityReturned})

	// A lease demotes the device's active share to standby.
	tenant, err := st.CreateTenant(TenantInput{Username: NewID("u"), Password: "password-123456", Name: NewID("t"), MaxLeases: 1}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	dev := registerTestDevice(t, st, tenant)
	shareAcc, _, _, err := st.UpsertAccount(AccountUpsertInput{ChatGPTUserID: "su", PlanType: "plus",
		Bundle: vault.TokenBundle{AccessToken: "at", RefreshToken: NewID("rt"), ChatGPTAccountID: NewID("cg")}})
	if err != nil {
		t.Fatal(err)
	}
	share, _, err := st.CreateShareGrant(shareAcc, dev.ID, "", 60, "platform")
	if err != nil {
		t.Fatal(err)
	}
	rec.expect("share", act{share.ID, GrantActivityActivated})
	lb := vault.TokenBundle{AccessToken: "at", RefreshToken: NewID("rt"), ChatGPTAccountID: NewID("cg")}
	leaseAcc, _, _, err := st.UpsertAccount(AccountUpsertInput{ChatGPTUserID: "lu", Bundle: lb, DispatchMode: GrantLease})
	if err != nil {
		t.Fatal(err)
	}
	lb.RefreshToken = NewID("rotated")
	lease, _, err := st.CreateLeaseGrant(leaseAcc, dev.ID, "", 60, 1, lb, 0, "platform")
	if err != nil {
		t.Fatal(err)
	}
	rec.expect("lease demotes share", act{share.ID, GrantActivityStandby}, act{lease.ID, GrantActivityActivated})
	if _, _, err := st.ReleaseGrant(lease.ID, "", true, "platform"); err != nil {
		t.Fatal(err)
	}
	rec.expect("forced release", act{lease.ID, GrantActivityRevoked})

	// Graceful release only starts the return; offline and undelivered leases close on expiry.
	ret, _, _ := makeLease(t, st)
	lost, la, _ := makeLease(t, st)
	never, _, _ := makeLease(t, st)
	rec.take()
	if err := st.RecordGrantAck(ret.ID, ret.DeviceID, 1); err != nil {
		t.Fatal(err)
	}
	if status, _, err := st.ReleaseGrant(ret.ID, "", false, "platform"); err != nil || status != GrantStatusReturning {
		t.Fatalf("graceful release: %s %v", status, err)
	}
	rec.expect("returning is not a closing transition")
	if err := st.RecordGrantAck(lost.ID, lost.DeviceID, la.Generation); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour)
	if err := st.TouchDeviceHeartbeat(ret.DeviceID, nil); err != nil {
		t.Fatal(err)
	}
	rec.expect("heartbeat of a returning lease")
	if _, _, _, err := st.ExpireGrants(3600); err != nil {
		t.Fatal(err)
	}
	got := rec.take()
	slices.SortFunc(got, func(x, y act) int {
		if x.grant < y.grant {
			return -1
		}
		return 1
	})
	// The delivered returning lease stays open; the demoted share also lapses.
	want := []act{{lost.ID, GrantActivityRevoked}, {never.ID, GrantActivityExpired}, {share.ID, GrantActivityExpired}}
	slices.SortFunc(want, func(x, y act) int {
		if x.grant < y.grant {
			return -1
		}
		return 1
	})
	if !slices.Equal(got, want) {
		t.Fatalf("lease expiry events %v, want %v", got, want)
	}
}

func TestGrantActivityHookPanicAndRemoval(t *testing.T) {
	f := newUsageFixture(t, 2)
	calls := 0
	f.st.SetOnGrantActivity(func(GrantActivityEvent) {
		calls++
		panic("misbehaving hook")
	})
	g := f.share(f.acc[0], f.dev1, 60)
	if calls != 1 {
		t.Fatalf("hook calls = %d", calls)
	}
	if got, err := f.st.LookupGrantsForUsage(f.dev1, []string{g.ID}); err != nil || got[g.ID].Status != GrantStatusActive {
		t.Fatalf("store unusable after hook panic: %v %v", got, err)
	}
	if _, _, err := f.st.ReleaseGrant(g.ID, "", false, "platform"); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("hook calls = %d", calls)
	}

	f.st.SetOnGrantActivity(nil)
	f.share(f.acc[1], f.dev1, 60)
	if calls != 2 {
		t.Fatal("removed hook was still called")
	}
	f.st.activity.mu.Lock()
	pending := len(f.st.activity.pending)
	f.st.activity.mu.Unlock()
	if pending != 0 {
		t.Fatalf("queued events leaked: %d", pending)
	}
}
