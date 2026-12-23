package store

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func exclusiveOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (f *poolFixture) readyCard(label, plan string) ExclusiveCard {
	f.t.Helper()
	a, in := newExclusiveTest(f.t, f.st, label+"@example.test")
	in.PlanType = plan
	exclusiveOK(f.t, f.st.SaveExclusiveLogin(a.ID, 0, in))
	f.sample(a.ID, 0, 0)
	return loadExclusiveTest(f.t, f.st, a.ID)
}

func (f *poolFixture) sample(id string, five, week float64) {
	f.t.Helper()
	a := loadExclusiveTest(f.t, f.st, id)
	ok, err := f.st.SaveExclusiveQuota(a, a.PlanType, QuotaSnapshot{HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, PrimaryUsedPercent: five, HasSecondaryWindow: true, SecondaryWindowSeconds: 604800, SecondaryUsedPercent: week}, "", false)
	if !ok || err != nil {
		f.t.Fatal(ok, err)
	}
}

func (f *poolFixture) assign(owner, label, plan string) string {
	f.t.Helper()
	a := f.readyCard(label, plan)
	exclusiveOK(f.t, f.st.AssignExclusive(a.ID, owner, a.SampleID, "platform"))
	return a.ID
}

// only returns the owner's first computer, adding one when there is none.
func (f *poolFixture) only(owner string) string {
	f.t.Helper()
	ids, err := f.st.ListTenantActiveDevices(owner)
	exclusiveOK(f.t, err)
	if len(ids) == 0 {
		return f.device(owner)
	}
	return ids[0]
}

func (f *poolFixture) setCurrent(owner, id string) error {
	f.t.Helper()
	return f.st.SetExclusiveCurrent(owner, f.only(owner), id, "tenant")
}

func (f *poolFixture) wantCurrent(owner, id string, auto, exhausted bool) {
	f.t.Helper()
	device := f.only(owner)
	snap := mustSnap(f.t, f.st, "tenant", owner)
	u := snap.Tenants[0]
	i := slices.IndexFunc(snap.Devices, func(d DeviceSnapshot) bool { return d.ID == device })
	if i < 0 || u.UserKind != UserKindExclusive || u.ExclusiveAutoSwitch != auto || snap.Devices[i].ExclusiveCurrentID != id || snap.Devices[i].ExclusiveAllExhausted != exhausted {
		f.t.Fatalf("want %s auto=%t exhausted=%t, got %+v %+v", id, auto, exhausted, u, snap.Devices)
	}
	state, err := f.st.ExclusiveState(owner, device)
	exclusiveOK(f.t, err)
	if state.ExclusiveCurrentID != id || state.ExclusiveAllExhausted != exhausted {
		f.t.Fatalf("device state disagrees with the snapshot: %+v", state)
	}
	marked := 0
	for _, a := range state.ExclusiveAccounts {
		if a.IsCurrent {
			marked++
			if a.ID != id {
				f.t.Fatal("wrong marker", a.ID)
			}
		}
	}
	if marked != boolToInt(id != "") {
		f.t.Fatal("wrong current count", marked)
	}
}

func TestExclusiveMigrationBackfillOnce(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	owner := exclusiveUser(t, s, "former")
	f.assign(owner, "old", "plus")
	active := exclusiveUser(t, s, "active")
	f.now = f.now.Add(7 * 24 * time.Hour)
	card := f.assign(active, "new", "pro")
	pool := f.pool("historical")
	plain := f.tenant("regular", TenantPoolInput{PoolID: pool})
	_, err := s.db.Exec(`INSERT INTO tenant_pools(tenant_id,pool_id) VALUES(?,?)`, owner, pool)
	exclusiveOK(t, err)
	_, err = s.db.Exec(`ALTER TABLE tenants DROP COLUMN user_kind;
 ALTER TABLE tenants DROP COLUMN exclusive_auto_switch;
 ALTER TABLE tenants DROP COLUMN exclusive_current_id;
 ALTER TABLE devices DROP COLUMN exclusive_current_id;`)
	exclusiveOK(t, err)
	exclusiveOK(t, s.initialize())
	f.wantCurrent(owner, "", false, false)
	f.wantCurrent(active, card, false, false)
	var archived string
	exclusiveOK(t, s.db.QueryRow("SELECT value FROM meta WHERE key=?", "exclusive.previous_access."+owner).Scan(&archived))
	if !strings.Contains(archived, pool) {
		t.Fatal(archived)
	}
	if u := mustSnap(t, s, "tenant", plain).Tenants[0]; u.UserKind != UserKindPool || len(u.Pools) != 1 {
		t.Fatal(u)
	}
	exclusiveOK(t, s.UpdateTenant(owner, TenantInput{Name: "former", MaxDevices: 1, UserKind: UserKindPool}, "platform"))
	exclusiveOK(t, s.SetExclusiveAutoSwitch(active, true, "platform"))
	exclusiveOK(t, s.initialize())
	f.wantCurrent(active, card, true, false)
	if u := mustSnap(t, s, "tenant", owner).Tenants[0]; u.UserKind != UserKindPool || !u.HasExclusiveHistory || len(u.Pools) != 0 {
		t.Fatal(u)
	}
}

func TestExclusiveKindTransitionsAndLegacyGrants(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	conflict := func(err error) {
		t.Helper()
		if !errors.Is(err, ErrConflict) {
			t.Fatal("expected conflict", err)
		}
	}
	a, b := f.account("shared", GrantShare), f.account("leased", GrantLease)
	p := f.pool("old", a, b)
	u := f.tenant("pooluser", TenantPoolInput{PoolID: p})
	d := f.device(u)
	change := TenantInput{Name: "pooluser", UserKind: UserKindExclusive, MaxDevices: 3, Pools: []TenantPoolInput{}}
	conflict(s.UpdateTenant(u, change, "platform"))
	if len(mustSnap(t, s, "tenant", u).Tenants[0].Pools) != 1 {
		t.Fatal("lost binding on conflict")
	}
	f.setPools(u, "pooluser")
	card := f.readyCard("fresh", "plus")
	conflict(s.AssignExclusive(card.ID, u, card.SampleID, "platform"))
	g, _, err := s.CreateShareGrant(a, d, "", 30, "platform")
	exclusiveOK(t, err)
	conflict(s.UpdateTenant(u, change, "platform"))
	_, _, err = s.ReleaseGrant(g.ID, "", false, "platform")
	exclusiveOK(t, err)
	single := TenantInput{Name: "pooluser", MaxDevices: 3, Mode: &TenantModeConfig{AccessMode: AccessSingle, SingleAccountID: a}}
	exclusiveOK(t, s.UpdateTenant(u, single, "platform"))
	exclusiveOK(t, s.UpdateTenant(u, change, "platform"))
	conflict(s.UpdateTenant(u, single, "platform"))
	conflict(s.UpdateTenant(u, TenantInput{Name: "pooluser", MaxDevices: 3, PoolIDs: []string{p}}, "platform"))
	exclusiveOK(t, s.UpdateTenant(u, TenantInput{Name: "pooluser", MaxDevices: 2}, "platform"))
	f.wantCurrent(u, "", false, false)
	if ta, err := s.GetTenantAccess(u); err != nil || ta.SingleAccountID != "" || ta.AccessMode != AccessPoolFree {
		t.Fatal(ta, err)
	}
	_, _, err = s.CreateShareGrant(a, d, "", 30, "platform")
	conflict(err)
	_, _, err = s.CreateLeaseGrant(b, d, "", 30, 1, vault.TokenBundle{RefreshToken: "new-rt", AccessToken: "new-at", ChatGPTAccountID: "cg-leased"}, f.unix(time.Hour), "platform")
	conflict(err)
	exclusiveOK(t, s.AssignExclusive(card.ID, u, card.SampleID, "platform"))
	change.UserKind = UserKindPool
	conflict(s.UpdateTenant(u, change, "platform"))
	f.now = f.now.Add(7 * 24 * time.Hour)
	f.wantCurrent(u, "", false, false)
	exclusiveOK(t, s.UpdateTenant(u, change, "platform"))
	_, _, err = s.CreateShareGrant(a, d, "", 30, "platform")
	exclusiveOK(t, err)
}

func TestExclusiveSwitchOrderConcurrencyAndRecovery(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	u := exclusiveUser(t, s, "alice")
	ids := []string{f.assign(u, "one", "plus"), f.assign(u, "two", "plus"), f.assign(u, "three", "plus")}
	slices.Sort(ids)
	a, b, c := ids[0], ids[1], ids[2]
	exclusiveOK(t, s.SetExclusiveAutoSwitch(u, false, "tenant"))
	f.wantCurrent(u, a, false, false)
	exclusiveOK(t, f.setCurrent(u, c))
	f.sample(c, 100, 0)
	exclusiveOK(t, s.EvaluateExclusive(u))
	f.wantCurrent(u, c, false, false)
	exclusiveOK(t, s.SetExclusiveAutoSwitch(u, true, "tenant"))
	f.wantCurrent(u, a, true, false)
	f.sample(c, 0, 0)
	exclusiveOK(t, s.EvaluateExclusive(u))
	f.wantCurrent(u, a, true, false)
	f.sample(a, 0, 100)
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if err := s.EvaluateExclusive(u); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	f.wantCurrent(u, b, true, false)
	var count int
	var details string
	exclusiveOK(t, s.db.QueryRow(`SELECT count(*),group_concat(detail) FROM audit_logs WHERE action='exclusive.auto_switch' AND tenant_id=?`, u).Scan(&count, &details))
	if count != 2 || !strings.Contains(details, "from="+c+" to="+a+" 原因=5 小时额度用完") || !strings.Contains(details, "from="+a+" to="+b+" 原因=周额度用完") {
		t.Fatal(count, details)
	}
	f.sample(b, 100, 100)
	f.sample(c, 100, 0)
	exclusiveOK(t, s.EvaluateExclusive(u))
	f.wantCurrent(u, b, true, true)
	f.sample(a, 99.99, 99.99)
	exclusiveOK(t, s.EvaluateExclusive(u))
	f.wantCurrent(u, a, true, false)
	exclusiveOK(t, s.SetExclusiveAutoSwitch(u, false, "tenant"))
	f.sample(a, 100, 0)
	f.sample(b, 0, 0)
	exclusiveOK(t, s.EvaluateExclusive(u))
	f.wantCurrent(u, a, false, false)
}

func TestExclusiveUnknownAndStaleNeverSwitch(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	u := exclusiveUser(t, s, "alice")
	a, b := f.assign(u, "a", "plus"), f.assign(u, "b", "pro")
	f.assign(exclusiveUser(t, s, "bob"), "foreign", "plus")
	exclusiveOK(t, f.setCurrent(u, a))
	f.sample(a, 100, 0)
	f.now = f.now.Add(60 * time.Second)
	f.sample(b, 100, 0)
	exclusiveOK(t, s.SetExclusiveAutoSwitch(u, true, "tenant"))
	f.wantCurrent(u, a, true, false)
	f.now = f.now.Add(60 * time.Second)
	f.sample(a, 100, 0)
	exclusiveOK(t, s.EvaluateExclusive(u))
	f.wantCurrent(u, a, true, false) // the other one is about to be read
	f.sample(b, 100, 0)
	_, err := s.SaveExclusiveQuota(loadExclusiveTest(t, s, b), "pro", QuotaSnapshot{}, "读取失败", false)
	exclusiveOK(t, err)
	exclusiveOK(t, s.EvaluateExclusive(u))
	f.wantCurrent(u, a, true, true)
	_, err = s.SaveExclusiveQuota(loadExclusiveTest(t, s, a), "plus", QuotaSnapshot{}, "", false)
	exclusiveOK(t, err)
	f.sample(b, 100, 0)
	exclusiveOK(t, s.EvaluateExclusive(u))
	f.wantCurrent(u, a, true, false)
	q := QuotaSnapshot{HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, PrimaryUsedPercent: 100, PrimaryResetAt: FormatTime(f.unix(time.Second)), HasSecondaryWindow: true, SecondaryWindowSeconds: 604800}
	_, err = s.SaveExclusiveQuota(loadExclusiveTest(t, s, a), "plus", q, "", false)
	exclusiveOK(t, err)
	f.now = f.now.Add(time.Second)
	exclusiveOK(t, s.EvaluateExclusive(u))
	f.wantCurrent(u, a, true, false)
	f.sample(a, 100, 0)
	exclusiveOK(t, s.EvaluateExclusive(u))
	f.wantCurrent(u, b, true, false)
	f.sample(a, 0, 0)
	exclusiveOK(t, s.EvaluateExclusive(u))
	f.wantCurrent(u, b, true, false)
	f.sample(b, 0, 100)
	exclusiveOK(t, s.EvaluateExclusive(u))
	f.wantCurrent(u, a, true, false)
}

func TestExclusiveExpiryPrefersTrustedTarget(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	u := exclusiveUser(t, s, "alice")
	a, b, c := f.assign(u, "earliest", "plus"), f.assign(u, "middle", "plus"), f.assign(u, "last", "plus")
	for i, id := range []string{a, b, c} {
		_, err := s.db.Exec("UPDATE exclusive_accounts SET ends_at=? WHERE id=?", f.unix(time.Duration(i+1)*time.Second), id)
		exclusiveOK(t, err)
	}
	exclusiveOK(t, s.SetExclusiveAutoSwitch(u, false, "tenant"))
	f.wantCurrent(u, a, false, false)
	exclusiveOK(t, s.SetExclusiveAutoSwitch(u, true, "tenant"))
	f.sample(b, 0, 100)
	f.now = f.now.Add(time.Second)
	// The owner sees the trusted replacement the next scan adopts.
	f.wantCurrent(u, c, true, false)
	if err := f.setCurrent(u, a); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	exclusiveOK(t, s.EvaluateExclusive(u))
	f.wantCurrent(u, c, true, false)
	var detail string
	exclusiveOK(t, s.db.QueryRow(`SELECT detail FROM audit_logs WHERE action='exclusive.auto_switch'`).Scan(&detail))
	if !strings.Contains(detail, "from="+a+" to="+c+" 原因=账号到期") {
		t.Fatal(detail)
	}
	_, err := s.SaveExclusiveQuota(loadExclusiveTest(t, s, c), "plus", QuotaSnapshot{}, "需重新授权", true)
	exclusiveOK(t, err)
	f.wantCurrent(u, b, true, true)
	f.now = f.now.Add(time.Second)
	f.wantCurrent(u, "", true, false)
}
