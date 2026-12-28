package store

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// promote makes a customer an administrator.
func (f *shopFixture) promote(id string) {
	f.t.Helper()
	exclusiveOK(f.t, f.st.ChangeAdministrator(id, "grant", "platform_key"))
}

// openGrants is what the computers of somebody may use now.
func (f *shopFixture) openGrants(owner string) (out []string) {
	f.t.Helper()
	exclusiveOK(f.t, eachIDs(f.st, `SELECT account_id FROM grants WHERE tenant_id=? AND status IN ('active','standby') ORDER BY account_id`, &out, owner))
	return out
}

func eachIDs(s *Store, query string, out *[]string, args ...any) error {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return err
		}
		*out = append(*out, id)
	}
	return rows.Err()
}

// The same steps give the same result for a customer, for an administrator who
// was one, and for somebody who only had the console before.
func TestAdministratorsUseAccountsLikeCustomers(t *testing.T) {
	f := newShop(t)
	exclusiveUser(t, f.st, "other")
	stock := f.account("Stock", GrantShare)
	pool := f.pool("Pool", stock)
	readyAdministrator(t, f.st, "keeper")
	run := func(kind string) (log []string) {
		note := func(what string, v any) { log = append(log, fmt.Sprintf("%s: %v", what, v)) }
		denied := func(what string, err error) {
			t.Helper()
			switch {
			case err == nil:
				note(what, "done")
			case errors.Is(err, ErrConflict):
				note(what, "conflict")
			case errors.Is(err, ErrForbidden):
				note(what, "forbidden")
			case errors.Is(err, ErrNotFound):
				note(what, "not found")
			default:
				t.Fatal(kind, what, err)
			}
		}
		id, password := "", "example-pass-123"
		if kind == "staff" {
			id, password = readyAdministrator(t, f.st, kind), "permanent-password"
		} else if id = exclusiveUser(t, f.st, kind); kind == "promoted" {
			f.promote(id)
		}
		admin := kind != "customer"
		card := f.readyCard(kind+"-one", "plus").ID
		exclusiveOK(t, f.st.AssignExclusive(card, id, "platform"))
		dev, name, _, err := f.st.LoginDevice(kind, password, "Mac", "darwin", "arm64", "h", AppInfo{})
		if err != nil || name != kind || dev.TenantID != id {
			t.Fatal(kind, err, name, dev)
		}
		exclusiveOK(t, f.st.SetExclusiveCurrent(id, dev.ID, card, DeviceOwner(dev.ID)))
		note("grants with a card", len(f.openGrants(id)))
		state, err := f.st.ExclusiveState(id, dev.ID)
		exclusiveOK(t, err)
		note("current", state.ExclusiveCurrentID == card)
		secret, err := f.st.ExclusiveSecret(id, dev.ID, card, ExclusiveFieldPassword)
		exclusiveOK(t, err)
		note("password", secret.Value == demoExclusivePassword)

		in := TenantInput{Name: kind + " renamed", MaxDevices: 4, MaxSharedGrants: 3}
		denied("rename", f.st.UpdateTenant(id, in, "platform"))
		in.Pools = []TenantPoolInput{{PoolID: pool}}
		denied("a pool beside a card", f.st.UpdateTenant(id, in, "platform"))
		in.UserKind, in.Mode = UserKindPool, &TenantModeConfig{AccessMode: AccessPoolFree}
		denied("pool user with a card", f.st.UpdateTenant(id, in, "platform"))

		status := func(to string) {
			t.Helper()
			var err error
			if admin {
				err = f.st.ChangeAdministrator(id, map[string]string{"suspended": "suspend", "active": "restore"}[to], "platform_key")
			} else {
				err = f.st.UpdateTenant(id, TenantInput{Name: kind + " renamed", MaxDevices: 4, MaxSharedGrants: 3, Status: to}, "platform")
			}
			exclusiveOK(t, err)
		}
		status("suspended")
		note("grants while suspended", len(f.openGrants(id)))
		_, err = f.st.ExclusiveSecret(id, dev.ID, card, ExclusiveFieldCode)
		denied("code while suspended", err)
		_, _, _, err = f.st.LoginDevice(kind, password, "Mac 2", "darwin", "arm64", "h", AppInfo{})
		denied("sign-in while suspended", err)
		denied("a card while suspended", f.st.AssignExclusive(f.readyCard(kind+"-no", "pro").ID, id, "platform"))
		status("active")
		note("grants after that", len(f.openGrants(id)))

		temp, err := f.st.ResetPassword(id, "platform")
		exclusiveOK(t, err)
		_, _, _, err = f.st.LoginDevice(kind, temp, "Mac 2", "darwin", "arm64", "h", AppInfo{})
		denied("temporary password", err)
		note("grants after a new password", len(f.openGrants(id)))

		// The card runs out, and a pool takes its place.
		f.now = f.now.Add((DefaultServiceDays + 1) * day)
		f.expire()
		exclusiveOK(t, f.st.EvaluateExclusive(id))
		note("grants after the end", len(f.openGrants(id)))
		denied("a pool after the end", f.st.UpdateTenant(id, in, "platform"))
		_, _, err = f.st.CreateShareGrantTerm(stock, dev.ID, id, GrantTerm{FollowPoolExpiry: true}, "tenant")
		denied("an account of the pool", err)
		note("grants of a pool", len(f.openGrants(id)))
		denied("a card beside a pool", f.st.AssignExclusive(f.readyCard(kind+"-two", "plus").ID, id, "platform"))
		status("suspended")
		f.expire()
		note("pool grants while suspended", len(f.openGrants(id)))
		_, _, err = f.st.CreateShareGrantTerm(stock, dev.ID, id, GrantTerm{FollowPoolExpiry: true}, "tenant")
		denied("an account while suspended", err)
		return log
	}
	want := run("customer")
	for _, kind := range []string{"promoted", "staff"} {
		if got := run(kind); !slices.Equal(got, want) {
			t.Fatalf("%s\n%s\n\ncustomer\n%s", kind, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
	for _, line := range []string{"rename: done", "grants with a card: 1", "current: true", "password: true", "grants while suspended: 0", "code while suspended: forbidden", "grants after that: 1", "grants of a pool: 1", "a pool beside a card: conflict"} {
		if !slices.Contains(want, line) {
			t.Fatalf("missing %q in\n%s", line, strings.Join(want, "\n"))
		}
	}
}

func TestAdministratorsStayOutOfCustomersButKeepTheirName(t *testing.T) {
	f := newShop(t)
	f.user("alice", "")
	staff := readyAdministrator(t, f.st, "staff")
	other := readyAdministrator(t, f.st, "other")
	card := f.assign(staff, "own", "plus")
	device := f.device(staff)
	snap := mustSnap(t, f.st, "platform", "")
	i := slices.IndexFunc(snap.Tenants, func(v TenantSnapshot) bool { return v.ID == staff })
	if i < 0 || !snap.Tenants[i].Staff || !snap.Tenants[i].IsAdmin || snap.Tenants[i].ActiveDevices != 1 || snap.Summary.TotalTenants != 1 || len(snap.Tenants) != 3 {
		t.Fatalf("%+v %+v", snap.Tenants, snap.Summary)
	}
	if len(snap.Devices) != 1 || snap.Devices[0].TenantName != "staff" || snap.ExclusiveAccounts[0].TenantID != staff {
		t.Fatalf("%+v %+v", snap.Devices, snap.ExclusiveAccounts)
	}
	if ids, err := f.st.ChurnIDs(t.Context(), ""); err != nil || len(ids) != 1 {
		t.Fatal(ids, err)
	}
	// Nobody reads the account of somebody else, administrator or not.
	stranger := f.device(other)
	if _, err := f.st.ExclusiveSecret(other, stranger, card, ExclusiveFieldPassword); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := f.st.ExclusiveSecret(staff, stranger, card, ExclusiveFieldPassword); !errors.Is(err, ErrForbidden) {
		t.Fatal(err)
	}
	own := mustSnap(t, f.st, "tenant", staff)
	if len(own.Tenants) != 1 || own.Tenants[0].Staff || len(own.ExclusiveAccounts) != 1 || len(own.Devices) != 1 || own.Devices[0].ID != device {
		t.Fatalf("%+v", own)
	}

	// Without the role they are a customer like any other, and all goes on.
	exclusiveOK(t, f.st.SetExclusiveCurrent(staff, device, card, DeviceOwner(device)))
	before := f.openGrants(staff)
	exclusiveOK(t, f.st.ChangeAdministrator(staff, "revoke", "platform_key"))
	snap = mustSnap(t, f.st, "platform", "")
	i = slices.IndexFunc(snap.Tenants, func(v TenantSnapshot) bool { return v.ID == staff })
	if snap.Tenants[i].Staff || snap.Tenants[i].IsAdmin || snap.Tenants[i].Status != "active" || snap.Summary.TotalTenants != 2 {
		t.Fatalf("%+v", snap.Tenants[i])
	}
	if got := f.openGrants(staff); len(got) != 1 || !slices.Equal(got, before) {
		t.Fatal(got, before)
	}
	if _, _, _, err := f.st.LoginDevice("staff", "permanent-password", "Second", "", "", "", AppInfo{}); err != nil {
		t.Fatal(err)
	}
	// Again an administrator, they stay in the list of customers.
	f.promote(staff)
	if got := slices.Compact(f.openGrants(staff)); !slices.Equal(got, before) || mustSnap(t, f.st, "platform", "").Summary.TotalTenants != 2 {
		t.Fatal(got)
	}
}

// Whatever somebody has paid for goes on when they become an administrator:
// the account in use, a replacement, a renewal and an order that waits.
func TestOrdersGoOnForAdministrators(t *testing.T) {
	f, u, _, o, r := renewed(t)
	readyAdministrator(t, f.st, "keeper")
	earned := func() int64 { return financeRange(t, f, "2026-12-01", finDay(f.now.Unix())).Total.Income }
	income := earned()
	f.promote(u)
	if got := earned(); got != income || got == 0 {
		t.Fatal(got, income)
	}
	if len(f.openGrants(u)) != 1 {
		t.Fatal("the account stopped")
	}
	if _, err := f.st.PlaceOrder(u, OrderRequest{ProductID: o.ProductID, Price: 1000, Idem: "new"}); !errors.Is(err, ErrForbidden) {
		t.Fatal("an administrator has bought", err)
	}
	f.autoReissue(true, 5)
	left := f.order(o.ID).ends - f.unix(0)
	fresh := f.readyCard("replacement", "plus").ID
	f.lose(o.CardID, true)
	f.dispatch()
	if got := f.order(o.ID); got.Status != OrderActive || got.CardID != fresh || got.ends != f.unix(0)+left {
		t.Fatalf("%+v", got)
	}
	next := f.readyCard("renewal", "plus").ID
	f.now = time.Unix(f.order(o.ID).ends, 0)
	exclusiveOK(t, f.st.ShopPass())
	f.dispatch()
	if got := f.order(r.ID); got.Status != OrderActive || got.CardID != next {
		t.Fatalf("%+v", got)
	}
	// What they paid stays what it was, and is no use of our own.
	if got := earned(); got != income {
		t.Fatal(got, income)
	}

	waiting := f.quickUser("bob")
	f.fund(waiting, 5000, 0)
	w := f.buy(waiting, Product{ID: o.ProductID, Price: 1000}, "")
	f.promote(waiting)
	exclusiveOK(t, f.st.ChangeAdministrator(waiting, "revoke", "platform_key"))
	var active bool
	exclusiveOK(t, f.st.db.QueryRow(`SELECT status='active' FROM tenants WHERE id=?`, waiting).Scan(&active))
	if !active {
		t.Fatal("somebody who waits for an order was suspended")
	}
	f.promote(waiting)
	last := f.readyCard("waiting", "plus").ID
	f.dispatch()
	if got := f.order(w.ID); got.Status != OrderActive || got.CardID != last {
		t.Fatalf("%+v", got)
	}
}

// Buying together is for customers. Who has a place and becomes an
// administrator is paid back when the others are there.
func TestAdministratorsLeaveTeams(t *testing.T) {
	f := newShop(t)
	p := f.teams()
	readyAdministrator(t, f.st, "keeper")
	ids := f.rich("a", "b", "c", "d")
	team := f.team(ids[0], p, "")
	f.team(ids[1], p, team.Code)
	f.promote(ids[1])
	if _, err := f.tryTeam(ids[1], p, 9000, ""); err == nil {
		t.Fatal("an administrator has joined")
	}
	f.team(ids[2], p, team.Code)
	f.wallet(ids[1], 9000, 1000)
	f.team(ids[3], p, team.Code)
	f.teamIs(team.ID, "done", 3)
	f.orders(ids[1], 0)
	f.teamBooks()
}

// What an administrator gets is no sale. What the same account earned before
// and what the same person bought before stay.
func TestAdministratorAccountsInFinance(t *testing.T) {
	f := newShop(t)
	readyAdministrator(t, f.st, "keeper")
	u := exclusiveUser(t, f.st, "alice")
	sold := f.assign(u, "sold", "plus")
	exclusiveOK(t, f.st.SaveFinance(t.Context(), []FinanceRecord{{Kind: "cost", Account: sold, Amount: finAmount(3000)}, {Kind: "sale", Account: sold, Amount: finAmount(7500)}}, "platform"))
	total := func() FinanceTotals { return financeRange(t, f, "2026-12-01", finDay(f.now.Unix())).Total }
	before := total()
	if before.Income != 7500 || before.Sold != 1 {
		t.Fatal(before)
	}
	f.promote(u)
	if got := total(); got != before {
		t.Fatal(got, before)
	}
	own := f.assign(u, "own", "plus")
	exclusiveOK(t, f.st.SaveFinance(t.Context(), []FinanceRecord{{Kind: "cost", Account: own, Amount: finAmount(2000)}}, "platform"))
	if err := f.st.SaveFinance(t.Context(), []FinanceRecord{{Kind: "sale", Account: own, Amount: finAmount(100)}}, "platform"); err == nil {
		t.Fatal("a price for our own use")
	}
	check := func() {
		t.Helper()
		if got := total(); got.Income != 7500 || got.Sold != 1 || got.Account != before.Account+2000 {
			t.Fatal(got)
		}
	}
	check()
	exclusiveOK(t, f.st.ChangeAdministrator(u, "revoke", "platform_key"))
	check()
}

// Only somebody who had nothing but the console is suspended with the role.
func TestWhoStaysWithoutTheRole(t *testing.T) {
	f := newShop(t)
	readyAdministrator(t, f.st, "keeper")
	no := false
	for _, way := range []string{"button", "form"} {
		for _, c := range []struct {
			name                      string
			dedicated, owns, inactive bool
			retires, active, staff    bool // expected
		}{
			{name: "customer", active: true},
			{name: "customer-owns", owns: true, active: true},
			{name: "customer-off", inactive: true},
			{name: "customer-owns-off", owns: true, inactive: true},
			{name: "console", dedicated: true, retires: true, staff: true},
			{name: "console-owns", dedicated: true, owns: true, active: true},
			{name: "console-off", dedicated: true, inactive: true, retires: true, staff: true},
			{name: "console-owns-off", dedicated: true, owns: true, inactive: true},
		} {
			name := way + "-" + c.name
			id := ""
			if c.dedicated {
				id = readyAdministrator(t, f.st, name)
			} else {
				id = f.quickUser(name)
				f.promote(id)
			}
			if c.owns {
				f.device(id)
			}
			if c.inactive {
				exclusiveOK(t, f.st.ChangeAdministrator(id, "suspend", "platform_key"))
			}
			list, err := f.st.Administrators()
			exclusiveOK(t, err)
			i := slices.IndexFunc(list, func(a Administrator) bool { return a.ID == id })
			if list[i].Retires != c.retires {
				t.Fatalf("%s: %+v", name, list[i])
			}
			if way == "button" {
				err = f.st.ChangeAdministrator(id, "revoke", "platform_key")
			} else {
				status := "active"
				if c.inactive {
					status = "suspended"
				}
				err = f.st.UpdateTenant(id, TenantInput{Name: name, MaxDevices: 3, Status: status, IsAdmin: &no}, "platform_key")
			}
			exclusiveOK(t, err)
			snap := mustSnap(t, f.st, "platform", "")
			i = slices.IndexFunc(snap.Tenants, func(v TenantSnapshot) bool { return v.ID == id })
			if v := snap.Tenants[i]; v.IsAdmin || (v.Status == "active") != c.active || v.Staff != c.staff {
				t.Fatalf("%s: %+v", name, v)
			}
		}
	}
}

// An earlier server knows no accounts that are only for the console. Whom it
// has made a user is a customer when this one starts again.
func TestRoleTakenByAnEarlierServer(t *testing.T) {
	f := newShop(t)
	id := readyAdministrator(t, f.st, "staff")
	exclusiveOK(t, f.exec(`UPDATE tenants SET is_admin=0 WHERE id=?`, id))
	other := readyAdministrator(t, f.st, "other")
	path := f.path()
	exclusiveOK(t, f.st.Close())
	next, err := Open(path, f.st.vault)
	exclusiveOK(t, err)
	defer next.Close()
	for _, v := range mustSnap(t, next, "platform", "").Tenants {
		if v.Staff != (v.ID == other) {
			t.Fatalf("%+v", v)
		}
	}
}
