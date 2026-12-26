package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// moveInput is a new sign-in to the account of a card.
func (f *poolFixture) moveInput(card, pool, serial string) PoolMove {
	f.t.Helper()
	a := loadExclusiveTest(f.t, f.st, card)
	exclusiveOK(f.t, f.st.CreateSession("admin", "platform", "", 90*day))
	guard := NewLoginGuard("admin", Account{})
	ws := "ws-" + card
	return PoolMove{MoveTarget: MoveTarget{PoolID: pool, DispatchMode: GrantShare},
		Quota: QuotaSnapshot{HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, PrimaryUsedPercent: 12},
		Login: AccountUpsertInput{Login: &guard, Email: strings.ToUpper(a.Email), ChatGPTAccountID: ws, ChatGPTUserID: "user-" + card, PlanType: "plus",
			ATExpiresAt: f.unix(240 * time.Hour), Actor: "platform", Bundle: vault.TokenBundle{AccessToken: "new-at-" + serial, RefreshToken: "new-rt-" + serial, ChatGPTAccountID: ws}}}
}

func (f *poolFixture) sql(q string, args ...any) {
	f.t.Helper()
	_, err := f.st.db.Exec(q, args...)
	exclusiveOK(f.t, err)
}

func (f *poolFixture) text(q string, args ...any) (out string) {
	f.t.Helper()
	exclusiveOK(f.t, f.st.db.QueryRow(q, args...).Scan(&out))
	return out
}

// allRevoked runs both queues and lists what OpenAI was asked to end.
func (f *poolFixture) allRevoked() []string {
	f.t.Helper()
	got := f.revoked()
	for {
		did, err := f.st.ProcessRevocation(context.Background(), func(_ context.Context, token, _ string) error {
			got = append(got, token)
			return nil
		})
		exclusiveOK(f.t, err)
		if !did {
			slices.Sort(got)
			return got
		}
	}
}

func (f *poolFixture) movable(card string) bool {
	f.t.Helper()
	snap, err := f.st.BuildSnapshot("platform", "", nil)
	exclusiveOK(f.t, err)
	i := slices.IndexFunc(snap.ExclusiveAccounts, func(a ExclusiveCard) bool { return a.ID == card })
	if i < 0 {
		return false
	}
	// The button and the server agree.
	err = f.st.CheckMovable(card)
	if can := snap.ExclusiveAccounts[i].CanMove; can != (err == nil) || err != nil && !errors.Is(err, ErrConflict) {
		f.t.Fatal("the page says", can, "and the server", err)
	}
	return err == nil
}

// one checks that the account is on exactly one side.
func (f *poolFixture) one(card, email string) (moved bool) {
	f.t.Helper()
	var cards, pooled, members, records int
	exclusiveOK(f.t, f.st.db.QueryRow(`SELECT (SELECT count(*) FROM exclusive_accounts WHERE id=?1),
 (SELECT count(*) FROM accounts WHERE email=?2 AND deleted_at=0 AND exclusive_id IS NULL),
 (SELECT count(*) FROM pool_accounts pa JOIN accounts a ON a.id=pa.account_id WHERE a.email=?2 AND a.deleted_at=0),
 (SELECT count(*) FROM account_deletions WHERE account_id=?1)`, card, email).Scan(&cards, &pooled, &members, &records))
	if got := [4]int{cards, pooled, members, records}; got != [4]int{1, 0, 0, 0} && got != [4]int{0, 1, 1, 1} {
		f.t.Fatal("cards, accounts, members, records:", got)
	}
	var broken int
	exclusiveOK(f.t, f.st.db.QueryRow(`SELECT count(*) FROM pragma_foreign_key_check`).Scan(&broken))
	if broken != 0 {
		f.t.Fatal("dangling references")
	}
	return cards == 0
}

func TestMoveKeepsTheHistory(t *testing.T) {
	f := newShop(t)
	u, d := f.user("alice", ""), ""
	d = f.device(u)
	f.fund(u, 1000, 0)
	card, note := f.readyCard("one", "plus"), "只给管理员看"
	exclusiveOK(t, f.st.EditExclusive(card.ID, ExclusiveEdit{Note: &note}, "platform"))
	o := f.buy(u, f.plus(1000), "")
	if o.CardID != card.ID || f.current(d) != card.ID || f.movable(card.ID) {
		t.Fatal("not delivered, or movable while in use")
	}
	grant := f.text(`SELECT id FROM grants WHERE account_id=?`, card.ID)
	pool := f.pool("main")
	f.now = time.Unix(o.ends, 0)
	exclusiveOK(t, f.st.ShopPass())
	before := f.text(`SELECT dispatch_enabled||exclusive_current_id||resume_card_id FROM devices WHERE id=?`, d)
	in := f.moveInput(card.ID, pool, "1")
	r, err := f.st.MoveToPool(card.ID, in)
	exclusiveOK(t, err)
	if !f.one(card.ID, "one@example.test") {
		t.Fatal("not moved")
	}

	// The account is an ordinary one, with nothing of the card.
	a, b, err := f.st.GetAccountTokens(r.MovedTo.AccountID)
	exclusiveOK(t, err)
	if a.Label != "one@example.test" || a.Email != "one@example.test" || a.PlanType != "plus" || a.DispatchMode != GrantShare || a.Mode != ModeIdle || a.RefreshOwner != RefreshOwnerServer ||
		!strings.Contains(a.QuotaJSON, "12") || b.RefreshToken != "new-rt-1" || !strings.HasPrefix(a.ID, "acc") || a.ID == card.ID {
		t.Fatalf("%+v", a)
	}
	for _, row := range f.dump("exclusive_logins") {
		if strings.Contains(row, "只给管理员看") {
			t.Fatal("the note went along:", row[:20])
		}
	}

	// The owner, the term, the order, the money and the usage stay with the card.
	page, err := f.st.ListAccountDeletions(0, 10, false)
	exclusiveOK(t, err)
	p := page.Records[0]
	if len(page.Records) != 1 || p.MovedTo == nil || *p.MovedTo != (DeletionMove{a.ID, pool, "main"}) || p.OwnerID != u || len(p.Users) != 1 || p.Users[0].Name == "" ||
		p.ServiceStartedAt != o.StartedAt || p.ServiceEndsAt != o.EndsAt || p.Email != "one@example.test" || p.Reason != "转入号池" {
		t.Fatalf("%+v", p)
	}
	if v := f.listed(o.ID); v.Status != OrderEnded || v.CardID != card.ID || v.CardEmail != "one@example.test" {
		t.Fatalf("%+v", v)
	}
	f.wallet(u, 0, 0)
	usage, err := f.st.LookupGrantsForUsage(d, []string{grant})
	exclusiveOK(t, err)
	if usage[grant].AccountID != card.ID || usage[grant].TenantID != u {
		t.Fatalf("late usage goes to %+v", usage[grant])
	}

	// The owner's computer and page stay as they were.
	if after := f.text(`SELECT dispatch_enabled||exclusive_current_id||resume_card_id FROM devices WHERE id=?`, d); after != before || f.activeGrant(d) != nil {
		t.Fatal("the computer changed", before, after)
	}
	snap := mustSnap(t, f.st, "tenant", u)
	if !snap.Tenants[0].HasExclusiveHistory || len(snap.ExclusiveAccounts) != 0 || len(snap.Accounts) != 0 {
		t.Fatalf("the owner sees %+v", snap.Tenants[0])
	}
	if n := f.text(`SELECT count(*) FROM audit_logs WHERE action='exclusive.move' AND tenant_id=''`); n != "1" {
		t.Fatal("audit", n)
	}

	// It is in the pool now, so it cannot be sold.
	again := ExclusiveInput{Email: "ONE@example.test", Password: "pw", TOTPSecret: demoExclusiveSeed}
	if _, err = f.st.CreateExclusive(again, "platform"); !errors.Is(err, ErrConflict) {
		t.Fatal("sold twice", err)
	}
	if _, err = f.st.MoveToPool(card.ID, in); !errors.Is(err, ErrAccountDeleted) {
		t.Fatal("moved twice", err)
	}
	if got := f.allRevoked(); !slices.Equal(got, []string{"demo-refresh-" + card.ID}) {
		t.Fatal("revoked", got)
	}
}

func TestMoveOnlyAfterTheEnd(t *testing.T) {
	f := newPoolFixture(t)
	u := exclusiveUser(t, f.st, "owner")
	d, pool := f.device(u), f.pool("main")
	id := f.assign(u, "card", "plus")
	exclusiveOK(t, f.st.EnsureExclusiveDeviceGrant(u, d))
	stock := f.readyCard("stock", "plus").ID
	in := f.moveInput(id, pool, "1")
	f.now = time.Unix(loadExclusiveTest(t, f.st, id).endsUnix-1, 0)
	if _, err := f.st.MoveToPool(id, in); !errors.Is(err, ErrConflict) || f.movable(id) || f.movable(stock) || f.one(id, "card@example.test") {
		t.Fatal("moved a second too early", err)
	}
	// At the end nothing has closed the computer's grant yet. The move does it
	// without stopping the computer.
	f.now = f.now.Add(time.Second)
	if !f.movable(id) {
		t.Fatal("not movable at the end")
	}
	_, err := f.st.MoveToPool(id, in)
	exclusiveOK(t, err)
	if got := f.text(`SELECT status||return_outcome FROM grants WHERE account_id=?`, id); got != "expiredexpired" || f.text(`SELECT dispatch_enabled FROM devices WHERE id=?`, d) != "1" {
		t.Fatal("the grant ended with", got)
	}
}

func TestMoveRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*PoolMove)
		want   error
	}{
		"other address":     {func(m *PoolMove) { m.Login.Email = "other@example.test" }, ErrConflict},
		"other workspace":   {func(m *PoolMove) { m.Login.ChatGPTAccountID = "x"; m.Login.Bundle.ChatGPTAccountID = "x" }, ErrConflict},
		"other user":        {func(m *PoolMove) { m.Login.ChatGPTUserID = "x" }, ErrConflict},
		"tokens of another": {func(m *PoolMove) { m.Login.Bundle.ChatGPTAccountID = "x" }, ErrConflict},
		"no identity":       {func(m *PoolMove) { m.Login.ChatGPTUserID = "" }, ErrConflict},
		"free":              {func(m *PoolMove) { m.Login.PlanType = "free" }, ErrInvalid},
		"team":              {func(m *PoolMove) { m.Login.PlanType = "team" }, ErrInvalid},
		"no plan":           {func(m *PoolMove) { m.Login.PlanType = "" }, ErrInvalid},
		"no refresh token":  {func(m *PoolMove) { m.Login.Bundle.RefreshToken = "" }, ErrInvalid},
		"no pool":           {func(m *PoolMove) { m.PoolID = "gone" }, ErrConflict},
		"no such mode":      {func(m *PoolMove) { m.DispatchMode = "x" }, ErrInvalid},
		"nobody signed in":  {func(m *PoolMove) { m.Login.Login = nil }, ErrInvalid},
		"session over":      {func(m *PoolMove) { g := NewLoginGuard("gone", Account{}); m.Login.Login = &g }, ErrForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPoolFixture(t)
			u := exclusiveUser(t, f.st, "owner")
			id, pool := f.assign(u, "card", "plus"), f.pool("main")
			f.now = f.now.Add(28 * day)
			in := f.moveInput(id, pool, "1")
			c.change(&in)
			before := f.dump()
			if _, err := f.st.MoveToPool(id, in); !errors.Is(err, c.want) {
				t.Fatal(err)
			}
			if !slices.Equal(before, f.dump()) {
				t.Fatal("something was written")
			}
		})
	}
}

// The server has recorded no workspace for such a card, so the address counts.
func TestMoveOfACardThatOnlyComputersKnow(t *testing.T) {
	f := newShop(t)
	f.signsIn(ClientLoginOn)
	u := f.user("alice", "")
	d, pool := f.laptop(u), f.pool("main")
	f.fund(u, 2000, 0)
	id := f.unseen("card", "plus")
	o := f.buy(u, f.plus(1000), "")
	f.signIn(u, d, id, "own")
	f.now = time.Unix(o.ends, 0)
	in := f.moveInput(id, pool, "1")
	in.Login.ChatGPTAccountID, in.Login.Bundle.ChatGPTAccountID, in.Login.ChatGPTUserID = "real", "real", "real"
	// The computer has been off, so its login is still open.
	if state, _, _ := f.loginRow(id, d); state != "active" {
		t.Fatal(state)
	}
	r, err := f.st.MoveToPool(id, in)
	exclusiveOK(t, err)
	if state, _, sealed := f.loginRow(id, d); state != "ended" || sealed || r.RevokeStatus != "pending" {
		t.Fatal("the computer's login is", state, r.RevokeStatus)
	}
	if got := f.allRevoked(); !slices.Equal(got, []string{"own-rt-own-1"}) {
		t.Fatal("revoked", got)
	}
	// Late reports of the computer find nothing to change.
	if err = f.renewLate(u, d, id); err == nil {
		t.Fatal("a late renewal counted")
	}

	// A buyer who never signed in leaves no trace among the accounts. The order
	// still says which one it was.
	id = f.unseen("never", "plus")
	o = f.buy(u, f.plus(1000), "")
	f.now = time.Unix(o.ends, 0)
	f.sql(`DELETE FROM grants WHERE account_id=?`, id)
	f.sql(`DELETE FROM accounts WHERE id=?`, id)
	_, err = f.st.MoveToPool(id, f.moveInput(id, pool, "2"))
	exclusiveOK(t, err)
	if v := f.listed(o.ID); v.CardEmail != "never@example.test" {
		t.Fatalf("%+v", v)
	}
}

func (f *poolFixture) renewLate(owner, device, card string) error {
	return f.st.RenewDeviceLogin(owner, device, card, DeviceLoginInput{Version: 2, Email: "card@example.test", AccountID: "ws-" + card, UserID: "user-" + card, PlanType: "plus", ATExpiresAt: f.unix(time.Hour),
		Bundle: vault.TokenBundle{AccessToken: "late", RefreshToken: "late", ChatGPTAccountID: "ws-" + card}})
}

// A refund or a replacement ends a service early. Until the order is settled,
// the account stays where it is.
func TestMoveAfterAnEarlyEnd(t *testing.T) {
	f := newShop(t)
	u := f.user("alice", "")
	f.device(u)
	pool := f.pool("main")
	f.fund(u, 2000, 0)
	one := f.readyCard("one", "plus").ID
	o := f.buy(u, f.plus(1000), "")
	f.now = f.now.Add(day)
	exclusiveOK(t, f.st.ReissueOrder(o.ID, one, "", "platform"))
	if a := loadExclusiveTest(t, f.st, one); a.Status != "expired" || f.movable(one) {
		t.Fatal("movable while the order waits for another card", a.Status)
	}
	two := f.readyCard("two", "plus").ID
	f.dispatch()
	if f.order(o.ID).CardID != two || !f.movable(one) || f.movable(two) {
		t.Fatal("not settled")
	}
	_, err := f.st.MoveToPool(one, f.moveInput(one, pool, "1"))
	exclusiveOK(t, err)

	// The second one is in after-sales with its card.
	f.now = f.now.Add(time.Minute)
	f.breakCard(two)
	if f.order(o.ID).Status != OrderAftersale || f.movable(two) {
		t.Fatal("movable in after-sales", f.order(o.ID).Status)
	}
	_, err = f.st.RefundOrder(o.ID, "", "platform")
	exclusiveOK(t, err)
	if !f.movable(two) {
		t.Fatal("not movable after the refund", f.st.CheckMovable(two))
	}

	// Known to be gone: refused by the server, or found out by it.
	for _, note := range []string{NoteBlocked, NoteOtherPlan} {
		f.sql(`UPDATE exclusive_accounts SET quota_error=? WHERE id=?`, note, two)
		if f.movable(two) {
			t.Fatal("movable although", note)
		}
	}
	// It can still turn out while the administrator signs in.
	in := f.moveInput(two, pool, "2")
	f.sql(`UPDATE exclusive_accounts SET quota_error='',fault='blocked' WHERE id=?`, two)
	if _, err = f.st.MoveToPool(two, in); f.movable(two) || !errors.Is(err, ErrConflict) || f.one(two, "two@example.test") {
		t.Fatal("moved although blocked", err)
	}
}

// The next card reaches the computer of an earlier owner as if the old one were
// still there.
func TestMoveWhileARenewalWaits(t *testing.T) {
	for _, moved := range []bool{false, true} {
		f, u, d, o, r := renewed(t)
		stopped := f.device(u)
		exclusiveOK(t, f.st.EnsureExclusiveDeviceGrant(u, stopped))
		exclusiveOK(t, f.st.StopDispatch(stopped))
		f.now = time.Unix(o.ends, 0)
		exclusiveOK(t, f.st.ShopPass())
		f.dispatch()
		_, _, _, err := f.st.ExpireGrants(0)
		exclusiveOK(t, err)
		if f.listed(r.ID).Status != OrderQueued {
			t.Fatal("not waiting")
		}
		if moved {
			_, err = f.st.MoveToPool(o.CardID, f.moveInput(o.CardID, f.pool("main"), "1"))
			exclusiveOK(t, err)
			f.dispatch()
		}
		f.now = f.now.Add(day)
		two := f.readyCard("two", "plus").ID
		f.dispatch()
		f.is(r.ID, OrderActive, two, f.unix(0), f.unix(28*day))
		if f.current(d) != two || f.current(stopped) != "" {
			t.Fatal("moved:", moved, f.current(d), f.current(stopped))
		}
	}
}

func TestRehearsalFindsWhatIsInTheWay(t *testing.T) {
	f := newPoolFixture(t)
	u := exclusiveUser(t, f.st, "owner")
	id, pool := f.assign(u, "card", "plus"), f.pool("main")
	f.now = f.now.Add(28 * day)
	before := f.dump()
	exclusiveOK(t, f.st.RehearseMove(id, MoveTarget{PoolID: pool}))
	exclusiveOK(t, f.st.RehearseMove(id, MoveTarget{PoolID: pool, DispatchMode: GrantLease}))
	if err := f.st.RehearseMove(id, MoveTarget{PoolID: "gone"}); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if !slices.Equal(before, f.dump()) {
		t.Fatal("a rehearsal left something")
	}
	// For one computer at a time.
	m := f.moveInput(id, pool, "1")
	m.DispatchMode = GrantLease
	r, err := f.st.MoveToPool(id, m)
	exclusiveOK(t, err)
	a, err := f.st.GetAccount(r.MovedTo.AccountID)
	if err != nil || a.DispatchMode != GrantLease || a.MaxShared != 1 {
		t.Fatal(a.DispatchMode, a.MaxShared, err)
	}
}

// Logins of the card can be anywhere on their way out. The new one is not
// touched, and none of the old ones is forgotten.
func TestMoveAndTheQueueOfOldLogins(t *testing.T) {
	for _, state := range []string{"held", "queued", "being revoked", "failed"} {
		t.Run(state, func(t *testing.T) {
			f := newPoolFixture(t)
			u := exclusiveUser(t, f.st, "owner")
			id, pool := f.assign(u, "card", "plus"), f.pool("main")
			f.now = f.now.Add(7 * day)
			old := "demo-refresh-" + id
			move := func() {
				_, err := f.st.MoveToPool(id, f.moveInput(id, pool, "1"))
				exclusiveOK(t, err)
			}
			if state != "held" {
				ok, err := f.st.EndServerLogin(id)
				if !ok || err != nil {
					t.Fatal(ok, err)
				}
			}
			want := []string{old}
			switch state {
			case "being revoked":
				did, err := f.st.ProcessLoginRevocation(t.Context(), func(_ context.Context, token string) error {
					if token != old {
						t.Error("revoked", token)
					}
					move()
					return nil
				})
				if !did || err != nil {
					t.Fatal(did, err)
				}
				want = nil
			case "failed":
				f.now = f.now.Add(2 * day)
				if did, err := f.st.ProcessLoginRevocation(t.Context(), func(context.Context, string) error { return errors.New("down") }); !did || err != nil {
					t.Fatal(did, err)
				}
				move()
				want = nil
			default:
				move()
			}
			if got := f.allRevoked(); !slices.Equal(got, want) {
				t.Fatal("revoked", got)
			}
			if !f.one(id, "card@example.test") {
				t.Fatal("not moved")
			}
		})
	}
}

func TestDropLoginLeavesAUsedOne(t *testing.T) {
	f := newPoolFixture(t)
	u := exclusiveUser(t, f.st, "owner")
	id, pool := f.assign(u, "card", "plus"), f.pool("main")
	f.now = f.now.Add(7 * day)
	unused, used := f.moveInput(id, pool, "unused"), f.moveInput(id, pool, "used")
	for i, want := range []bool{true, false} { // once is enough
		if did, err := f.st.DropLogin(id, unused.Login); did != want || err != nil {
			t.Fatal(i, did, err)
		}
	}
	_, err := f.st.MoveToPool(id, used)
	exclusiveOK(t, err)
	if did, err := f.st.DropLogin(id, used.Login); did || err != nil {
		t.Fatal("the pool lost its login", did, err)
	}
	if got := f.allRevoked(); !slices.Equal(got, []string{"demo-refresh-" + id, "new-rt-unused"}) {
		t.Fatal("revoked", got)
	}
}

func TestMoveTwiceAtOnce(t *testing.T) {
	f := newPoolFixture(t)
	u := exclusiveUser(t, f.st, "owner")
	id, pool := f.assign(u, "card", "plus"), f.pool("main")
	f.now = f.now.Add(7 * day)
	var wg sync.WaitGroup
	errs := make([]error, 6)
	var in [6]PoolMove
	for i := range in {
		in[i] = f.moveInput(id, pool, fmt.Sprint(i))
	}
	for i := range errs {
		wg.Go(func() { _, errs[i] = f.st.MoveToPool(id, in[i]) })
	}
	wg.Wait()
	won := 0
	for _, err := range errs {
		if err == nil {
			won++
		} else if !errors.Is(err, ErrAccountDeleted) {
			t.Fatal(err)
		}
	}
	if won != 1 || !f.one(id, "card@example.test") {
		t.Fatal("moved", won, "times")
	}
}

// Every statement and the commit fail once, as an error and as a power cut.
// Afterwards the account is on one side only, and trying again works.
func TestMoveSurvivesEveryFault(t *testing.T) {
	key := make([]byte, 32)
	rand.Read(key)
	v, err := vault.New(key)
	exclusiveOK(t, err)
	dir := t.TempDir()
	base := filepath.Join(dir, "base.db")
	st, err := Open(base, v)
	exclusiveOK(t, err)
	f := &shopFixture{poolFixture: &poolFixture{t: t, st: st, now: time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC)}}
	st.SetClock(func() time.Time { return f.now })
	f.signsIn(ClientLoginOn)
	u := f.quickUser("alice")
	d := f.laptop(u)
	f.fund(u, 1000, 0)
	id := f.readyCard("one", "plus").ID
	o := f.buy(u, f.plus(1000), "")
	f.signIn(u, d, id, "own")
	pool := f.pool("main")
	f.now = time.Unix(o.ends, 0)
	in := f.moveInput(id, pool, "1")
	exclusiveOK(t, st.Close())
	image, err := os.ReadFile(base)
	exclusiveOK(t, err)

	path := filepath.Join(dir, "try.db")
	try := func(plan faults) (hit bool) {
		for _, end := range []string{"", "-wal", "-shm"} {
			_ = os.Remove(path + end)
		}
		exclusiveOK(t, os.WriteFile(path, image, 0o600))
		open := func(fail *faults) *poolFixture {
			st, err := Open(path, v)
			exclusiveOK(t, err)
			if fail != nil {
				driver := st.db.Driver()
				exclusiveOK(t, st.db.Close())
				st.db = sql.OpenDB(faultConnector{path + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_txlock=immediate", driver, fail})
				st.db.SetMaxOpenConns(1)
				exclusiveOK(t, st.Ping())
			}
			st.SetClock(func() time.Time { return f.now })
			return &poolFixture{t: t, st: st, now: f.now}
		}
		at := plan.at
		plan.at = 0
		w := open(&plan)
		before := w.dump()
		plan.n, plan.at = 0, at
		_, err := w.st.MoveToPool(id, in)
		if hit = plan.hit; !hit {
			exclusiveOK(t, err)
		}
		if plan.dead {
			_ = w.st.db.Close()
			w = open(nil)
		}
		plan.at = 0
		defer w.st.Close()
		defer func() {
			if t.Failed() {
				t.Logf("with %+v", plan)
			}
		}()
		moved := w.one(id, "one@example.test")
		if !moved && !slices.Equal(before, w.dump()) {
			t.Fatal("half of a move is left")
		}
		if !moved && err == nil {
			t.Fatal("said to be moved")
		}
		if err != nil {
			// What the coordinator does with the login then.
			dropped, err := w.st.DropLogin(id, in.Login)
			exclusiveOK(t, err)
			if dropped == moved {
				t.Fatal("moved", moved, "and the login dropped", dropped)
			}
		}
		if !moved {
			again := in
			again.Login.Bundle.AccessToken, again.Login.Bundle.RefreshToken = "new-at-2", "new-rt-2"
			_, err := w.st.MoveToPool(id, again)
			exclusiveOK(t, err)
			w.one(id, "one@example.test")
		}
		want := []string{"demo-refresh-" + id, "own-rt-own-1"}
		if !moved {
			want = append(want[:1:1], "new-rt-1", "own-rt-own-1")
		}
		if got := w.allRevoked(); !slices.Equal(got, want) {
			t.Fatal("revoked", got, "want", want)
		}
		return hit
	}
	for _, crash := range []bool{false, true} {
		steps := 0
		for at := 1; try(faults{at: at, crash: crash}); at++ {
			steps = at
		}
		if steps < 25 {
			t.Fatal("only", steps, "steps")
		}
		t.Logf("%d steps failed, crash %v", steps, crash)
	}
}

// The logins of a card begin to be revoked when it expires, before it can go
// into a pool. If that does not work out, its record says so.
func TestMoveFollowsTheEarlierLogins(t *testing.T) {
	for _, holder := range []string{"server", "computer"} {
		for _, c := range []struct {
			name          string
			before, after string // what happens to the login around the move
			want          string
			attention     int
		}{
			{"failed before", "fail", "", "failed", 1},
			{"fails afterwards", "", "fail", "failed", 1},
			{"tried once before", "try", "", "retry", 1},
			{"tried once afterwards", "", "try", "retry", 1},
			{"waits", "", "", "pending", 0},
			{"accepted before", "accept", "", "accepted", 0},
			{"accepted at last", "try", "accept", "accepted", 0},
		} {
			t.Run(holder+" "+c.name, func(t *testing.T) {
				f := newPoolFixture(t)
				if holder == "computer" {
					f.signsIn(ClientLoginOn)
				}
				u := exclusiveUser(t, f.st, "owner")
				pool := f.pool("main")
				var id string
				if holder == "computer" {
					id = f.unseen("card", "plus")
					exclusiveOK(t, f.st.AssignExclusive(id, u, "platform"))
					f.signIn(u, f.laptop(u), id, "own")
				} else {
					id = f.assign(u, "card", "plus")
				}
				f.now = time.Unix(loadExclusiveTest(t, f.st, id).endsUnix, 0)
				var queued bool
				var err error
				if holder == "computer" {
					queued, err = f.st.EndDeviceLogins()
				} else {
					queued, err = f.st.EndServerLogin(id)
				}
				if !queued || err != nil {
					t.Fatal(queued, err)
				}
				step := func(what string) {
					t.Helper()
					if what == "" {
						return
					}
					if what == "fail" {
						f.now = f.now.Add(25 * time.Hour)
					} else {
						f.now = f.now.Add(time.Hour)
					}
					did, err := f.st.ProcessLoginRevocation(t.Context(), func(context.Context, string) error {
						if what == "accept" {
							return nil
						}
						return errors.New("down")
					})
					if !did || err != nil {
						t.Fatal(what, did, err)
					}
				}
				step(c.before)
				_, err = f.st.MoveToPool(id, f.moveInput(id, pool, "1"))
				exclusiveOK(t, err)
				step(c.after)

				all, err := f.st.ListAccountDeletions(0, 10, false)
				exclusiveOK(t, err)
				some, err := f.st.ListAccountDeletions(0, 10, true)
				exclusiveOK(t, err)
				snap := mustSnap(t, f.st, "platform", "")
				again, err := f.st.PreviewAccountDeletion(id)
				exclusiveOK(t, err)
				if all.Records[0].RevokeStatus != c.want || again.RevokeStatus != c.want || all.Attention != c.attention || some.Total != c.attention || len(some.Records) != c.attention || snap.Summary.DeletionAttention != c.attention {
					t.Fatal(all.Records[0].RevokeStatus, again.RevokeStatus, all.Attention, some.Total, len(some.Records), snap.Summary.DeletionAttention)
				}
			})
		}
	}
}

// A sign-in that nobody used is not one of the earlier logins.
func TestUnusedLoginIsNoConcernOfTheRecord(t *testing.T) {
	f := newPoolFixture(t)
	u := exclusiveUser(t, f.st, "owner")
	id, pool := f.assign(u, "card", "plus"), f.pool("main")
	f.now = f.now.Add(7 * day)
	if did, err := f.st.DropLogin(id, f.moveInput(id, pool, "unused").Login); !did || err != nil {
		t.Fatal(did, err)
	}
	f.now = f.now.Add(25 * time.Hour)
	if did, err := f.st.ProcessLoginRevocation(t.Context(), func(context.Context, string) error { return nil }); !did || err != nil {
		t.Fatal(did, err)
	}
	_, err := f.st.MoveToPool(id, f.moveInput(id, pool, "1"))
	exclusiveOK(t, err)
	page, err := f.st.ListAccountDeletions(0, 10, false)
	exclusiveOK(t, err)
	if page.Attention != 0 || page.Records[0].RevokeStatus != "pending" {
		t.Fatal(page.Attention, page.Records[0].RevokeStatus)
	}
}

// The next account of a computer comes because the last one expired, whether or
// not that one is in a pool by then.
func TestSwitchAfterAMove(t *testing.T) {
	for _, moved := range []bool{false, true} {
		f := newPoolFixture(t)
		f.signsIn(ClientLoginOn)
		u := exclusiveUser(t, f.st, "owner")
		d, pool := f.laptop(u), f.pool("main")
		one := f.assign(u, "one", "plus") // the server signs in to this one
		f.now = f.now.Add(day)
		two := f.unseen("two", "plus")
		exclusiveOK(t, f.st.AssignExclusive(two, u, "platform"))
		exclusiveOK(t, f.st.SetExclusiveAutoSwitch(u, true, "platform"))
		if f.text(`SELECT exclusive_current_id FROM devices WHERE id=?`, d) != one {
			t.Fatal("not in use")
		}
		f.now = time.Unix(loadExclusiveTest(t, f.st, one).endsUnix, 0)
		_, _, _, err := f.st.ExpireGrants(0)
		exclusiveOK(t, err)
		exclusiveOK(t, f.st.EvaluateExclusive(u))
		if moved {
			_, err = f.st.MoveToPool(one, f.moveInput(one, pool, "1"))
			exclusiveOK(t, err)
			exclusiveOK(t, f.st.EvaluateExclusive(u))
		}
		f.signIn(u, d, two, "own")
		got := f.text(`SELECT exclusive_switch_reason FROM devices WHERE id=?`, d)
		if f.text(`SELECT exclusive_current_id FROM devices WHERE id=?`, d) != two || got != "自动切换，账号到期" {
			t.Fatal("moved:", moved, got)
		}
		if log := f.text(`SELECT detail FROM audit_logs WHERE action='exclusive.auto_switch' ORDER BY rowid DESC LIMIT 1`); !strings.Contains(log, "from="+one+" to="+two) {
			t.Fatal(log)
		}
	}
}
