package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// signsIn sets the switch, and for the test mode who the insiders are.
func (f *poolFixture) signsIn(mode string, testers ...string) {
	f.t.Helper()
	exclusiveOK(f.t, f.st.SetClientLogin(mode, "platform"))
	_, err := f.st.db.Exec(`UPDATE tenants SET insider=0`)
	exclusiveOK(f.t, err)
	for _, u := range testers {
		markInsider(f.t, f.st, u, true)
	}
}

// laptop is a computer whose client can sign in.
func (f *poolFixture) laptop(owner string) string {
	f.t.Helper()
	id := f.device(owner)
	exclusiveOK(f.t, f.st.SetDeviceFeatures(owner, id, true))
	return id
}

// unseen puts a card in stock that nobody has signed in to.
func (f *poolFixture) unseen(label, plan string) string {
	f.t.Helper()
	id, err := f.st.CreateExclusive(ExclusiveInput{Email: label + "@example.test", Password: demoExclusivePassword, TOTPSecret: demoExclusiveSeed, Plan: plan}, "platform")
	exclusiveOK(f.t, err)
	return id
}

// login is what a computer uploads for a card. serial tells sign-ins apart.
func (f *poolFixture) login(card, serial string, version int64) DeviceLoginInput {
	f.t.Helper()
	a := loadExclusiveTest(f.t, f.st, card)
	plan := a.PlanType
	return DeviceLoginInput{Version: version, Email: strings.ToUpper(a.Email), AccountID: "ws-" + card, UserID: "user-" + card, PlanType: plan, ATExpiresAt: f.unix(240 * time.Hour),
		Bundle: vault.TokenBundle{AccessToken: fmt.Sprintf("own-at-%s-%d", serial, version), RefreshToken: fmt.Sprintf("own-rt-%s-%d", serial, version), ChatGPTAccountID: "ws-" + card}}
}

func (f *poolFixture) signIn(owner, device, card, serial string) {
	f.t.Helper()
	exclusiveOK(f.t, f.save(owner, device, card, f.login(card, serial, 1)))
}

// attempt is a sign-in that has begun, without a check whether it may.
func (f *poolFixture) attempt(device, card string) string {
	f.t.Helper()
	flow := NewID("sgn")
	_, err := f.st.db.Exec(`INSERT INTO exclusive_signins(flow,card_id,device_id,turn,began_at) SELECT ?,?,?,COALESCE(max(signin_turn),0),? FROM exclusive_accounts WHERE id=?`, flow, card, device, f.unix(0), card)
	exclusiveOK(f.t, err)
	return flow
}

func (f *poolFixture) save(owner, device, card string, in DeviceLoginInput) error {
	return f.st.SaveDeviceLogin(owner, device, card, f.attempt(device, card), in)
}

func (f *poolFixture) card(owner, device, id string) ExclusiveCard {
	f.t.Helper()
	state, err := f.st.ExclusiveState(owner, device)
	exclusiveOK(f.t, err)
	i := slices.IndexFunc(state.ExclusiveAccounts, func(a ExclusiveCard) bool { return a.ID == id })
	if i < 0 {
		return ExclusiveCard{}
	}
	return state.ExclusiveAccounts[i]
}

// begin starts a sign-in and returns its name.
func (f *poolFixture) begin(owner, device, card string) string {
	f.t.Helper()
	start, err := f.st.StartDeviceLogin(owner, device, card)
	exclusiveOK(f.t, err)
	return start.Flow
}

// refuse is a sign-in that OpenAI refuses.
func (f *poolFixture) refuse(owner, device, card, fault string) (FaultOutcome, error) {
	start, err := f.st.StartDeviceLogin(owner, device, card)
	if err != nil {
		return FaultOutcome{}, err
	}
	return f.st.FailDeviceLogin(owner, device, card, start.Flow, fault)
}

func (f *poolFixture) renew(owner, device, card, serial string, version int64) error {
	return f.st.RenewDeviceLogin(owner, device, card, f.login(card, serial, version))
}

// loginRow reads the latest sign-in of a computer to a card.
func (f *poolFixture) loginRow(card, device string) (state, revoke string, sealed bool) {
	f.t.Helper()
	exclusiveOK(f.t, f.st.db.QueryRow(`SELECT state,revoke_status,enc_tokens IS NOT NULL FROM exclusive_logins WHERE card_id=? AND device_id=? ORDER BY rowid DESC LIMIT 1`, card, device).Scan(&state, &revoke, &sealed))
	return
}

func (f *poolFixture) revoked() []string {
	f.t.Helper()
	var got []string
	for {
		did, err := f.st.ProcessLoginRevocation(context.Background(), func(_ context.Context, token string) error {
			got = append(got, token)
			return nil
		})
		exclusiveOK(f.t, err)
		if !did {
			return got
		}
	}
}

func TestClientLoginFromSaleToTheEnd(t *testing.T) {
	f := newShop(t)
	s := f.st
	u := f.user("alice", "")
	d := f.laptop(u)
	other := f.laptop(u)
	id := f.unseen("one", "plus")
	p := f.plus(1000)
	f.fund(u, 5000, 0)

	// Without the switch nobody can sign in, so the card cannot be sold.
	o := f.buy(u, p, "")
	if o.Status != OrderQueued || loadExclusiveTest(t, s, id).Status != "unverified" {
		t.Fatal("sold a card that nobody can use", o.Status)
	}
	f.signsIn(ClientLoginOn)
	exclusiveOK(t, s.DispatchShop())
	if o = f.order(o.ID); o.Status != OrderActive || o.CardID != id {
		t.Fatal("not delivered", o.Status)
	}
	if a := f.card(u, d, id); a.Status != "assigned" || a.Login != LoginRequired || a.IsCurrent || f.activeGrant(d) != nil {
		t.Fatalf("before the sign-in: %+v", a)
	}
	wantCode(t, s.SetExclusiveCurrent(u, d, id, DeviceOwner(d)), "login_required")

	start, err := s.StartDeviceLogin(u, d, id)
	exclusiveOK(t, err)
	if start.Email != "one@example.test" || start.Plan != "plus" || strings.Contains(fmt.Sprintf("%v %+v %#v", start, start, start), "one@") {
		t.Fatal("wrong start")
	}
	f.signIn(u, d, id, "a")
	f.signIn(u, d, id, "a") // the answer got lost, the computer repeats
	a := f.card(u, d, id)
	if a.Login != LoginDevice || a.LoginVersion != 1 || !a.IsCurrent {
		t.Fatalf("after the sign-in: %+v", a)
	}
	if b := f.card(u, other, id); b.Login != LoginRequired || b.IsCurrent || f.activeGrant(other) != nil {
		t.Fatalf("the other computer got a login: %+v", b)
	}
	g := f.activeGrant(d)
	if g == nil || g.AccountID != id || g.EndsAt != o.ends {
		t.Fatalf("grant %+v", g)
	}
	acc, bundle, err := s.DeliveryTokens(id, u, d)
	if err != nil || !acc.OwnLogin || acc.Generation != 1 || bundle != (vault.TokenBundle{}) {
		t.Fatalf("delivers %+v, %v", acc, err)
	}
	if _, _, err = s.DeliveryTokens(id, u, other); !errors.Is(err, ErrConflict) {
		t.Fatal("tokens for a computer that never signed in", err)
	}

	// Renewals count up. A lost answer may be repeated, an old one is refused.
	exclusiveOK(t, s.RenewDeviceLogin(u, d, id, f.login(id, "a", 2)))
	exclusiveOK(t, s.RenewDeviceLogin(u, d, id, f.login(id, "a", 2)))
	wantCode(t, s.RenewDeviceLogin(u, d, id, f.login(id, "b", 2)), "login_outdated")
	wantCode(t, s.RenewDeviceLogin(u, d, id, f.login(id, "a", 1)), "login_outdated")
	wantCode(t, s.RenewDeviceLogin(u, other, id, f.login(id, "a", 3)), "login_ended")
	stranger := f.login(id, "a", 3)
	stranger.UserID = "user-else"
	wantCode(t, s.RenewDeviceLogin(u, d, id, stranger), "wrong_account")
	if again := f.activeGrant(d); again == nil || again.ID != g.ID {
		t.Fatal("a renewal started another grant")
	}

	// The server renews for a computer that is away. Only that one gets it back.
	own, err := s.OwnLogins(id)
	if err != nil || len(own) != 1 || own[0].Version != 2 || own[0].Bundle.RefreshToken != "own-rt-a-2" {
		t.Fatal("backup", len(own), err)
	}
	exclusiveOK(t, s.RenewOwnLogin(own[0], f.login(id, "server", 0), "platform"))
	version, bundle, err := s.DeviceLoginTokens(u, d, id, 2)
	if err != nil || version != 3 || bundle.RefreshToken != "own-rt-server-0" {
		t.Fatal("fetch", version, err)
	}
	if version, bundle, err = s.DeviceLoginTokens(u, d, id, 3); err != nil || version != 3 || bundle.RefreshToken != "" {
		t.Fatal("tokens sent again", version, err)
	}
	_, _, err = s.DeviceLoginTokens(u, other, id, 0)
	wantCode(t, err, "login_ended")

	// The other computer signs in as well, then its login breaks. The first one
	// is not affected.
	f.signIn(u, other, id, "c")
	exclusiveOK(t, s.LoseDeviceLogin(u, other, id, 1))
	if a = f.card(u, other, id); a.Login != LoginBroken || a.IsCurrent || f.activeGrant(other) != nil {
		t.Fatalf("a broken login goes on: %+v", a)
	}
	if state, _, sealed := f.loginRow(id, other); state != "broken" || sealed {
		t.Fatal("kept a login that does not work", state)
	}
	if f.activeGrant(d) == nil {
		t.Fatal("the other computer lost its login too")
	}
	f.signIn(u, other, id, "e")
	if f.activeGrant(other) == nil {
		t.Fatal("no way back after a new sign-in")
	}

	// At the end of the service nothing is left that works.
	f.now = time.Unix(o.ends, 0).UTC()
	exclusiveOK(t, s.ShopPass())
	ended, err := s.EndDeviceLogins()
	if err != nil || !ended || f.activeGrant(d) != nil {
		t.Fatal("still usable", err)
	}
	if _, err = s.StartDeviceLogin(u, d, id); !errors.Is(err, ErrConflict) {
		t.Fatal("signs in after the end", err)
	}
	got := f.revoked()
	slices.Sort(got)
	if !slices.Equal(got, []string{"own-rt-e-1", "own-rt-server-0"}) {
		t.Fatal("revoked", got)
	}
	for _, dev := range []string{d, other} {
		if state, revoke, sealed := f.loginRow(id, dev); state != "ended" || revoke != "accepted" || sealed {
			t.Fatal("left behind", state, revoke, sealed)
		}
	}
	if ended, err = s.EndDeviceLogins(); err != nil || ended || len(f.revoked()) != 0 {
		t.Fatal("not settled", err)
	}
}

// A card that OpenAI refuses at the first sign-in is replaced on the spot, but
// a buyer cannot go through the whole stock that way.
func TestRefusedCardIsReplacedOncePerOrder(t *testing.T) {
	f := newShop(t)
	s := f.st
	f.signsIn(ClientLoginOn)
	u := f.user("alice", "")
	d := f.laptop(u)
	first, second, third := f.unseen("one", "plus"), f.unseen("two", "plus"), f.unseen("three", "plus")
	f.fund(u, 5000, 0)
	o := f.buy(u, f.plus(1000), "")
	if o.CardID != first {
		t.Fatal("not the oldest card", o.CardID)
	}
	f.now = f.now.Add(day)
	_, err := f.refuse(u, d, first, "closed the window")
	if !errors.Is(err, ErrInvalid) || loadExclusiveTest(t, s, first).Fault != "" {
		t.Fatal("blamed the account for something else", err)
	}
	out, err := f.refuse(u, d, first, "password")
	if err != nil || out.Outcome != FaultReplaced || out.CardID != second {
		t.Fatalf("%+v, %v", out, err)
	}
	// The buyer paid for the full term and lost a day before the replacement.
	got := f.order(o.ID)
	if got.Status != OrderActive || got.CardID != second || got.ends != o.ends || f.card(u, d, second).Login != LoginRequired || f.card(u, d, first).ID != "" {
		t.Fatalf("replaced wrongly: %+v", got)
	}
	bad := loadExclusiveTest(t, s, first)
	if bad.Status != "fault" || bad.Fault != "password" || bad.LoginNote == "" || bad.CanAssign {
		t.Fatalf("the refused card: %+v", bad)
	}
	// The same report again must not cost a second card.
	if _, err = f.refuse(u, d, first, "password"); !errors.Is(err, ErrConflict) && !errors.Is(err, ErrNotFound) {
		t.Fatal("reported twice", err)
	}

	out, err = f.refuse(u, d, second, "blocked")
	if err != nil || out.Outcome != FaultManual || out.CardID != "" {
		t.Fatalf("%+v, %v", out, err)
	}
	if got = f.order(o.ID); got.Status != OrderAftersale || got.CardID != second || got.Reissue || loadExclusiveTest(t, s, third).TenantID != "" {
		t.Fatalf("the clock goes on: %+v", got)
	}
	// Corrected by the administrator, the same card works and gives the time back.
	f.now = f.now.Add(3 * day)
	exclusiveOK(t, s.EditExclusive(second, ExclusiveEdit{Password: "corrected"}, "platform"))
	if a := f.card(u, d, second); a.Login != LoginRequired || a.Fault != "" {
		t.Fatalf("still blocked: %+v", a)
	}
	f.signIn(u, d, second, "a")
	if got = f.order(o.ID); got.Status != OrderActive || got.ends != o.ends+3*86400 || f.activeGrant(d) == nil {
		t.Fatalf("not resumed: %+v", got)
	}
	// It has worked. From now on a refusal is a matter for the administrator.
	if out, err = f.refuse(u, d, second, "password"); err != nil || out.Outcome != FaultManual || f.order(o.ID).Status != OrderActive || f.activeGrant(d) == nil {
		t.Fatalf("a working login was taken away: %+v, %v", out, err)
	}
	if _, err = f.refuse(u, d, second, "password"); err != nil {
		t.Fatal(err)
	}
	_, err = s.StartDeviceLogin(u, d, second)
	wantCode(t, err, "card_fault")
}

func TestRefusedCardWaitsForStock(t *testing.T) {
	f := newShop(t)
	s := f.st
	f.signsIn(ClientLoginOn)
	u := f.user("alice", "")
	d := f.laptop(u)
	first := f.unseen("one", "plus")
	f.fund(u, 5000, 0)
	o := f.buy(u, f.plus(1000), "")
	f.now = f.now.Add(time.Minute)
	out, err := f.refuse(u, d, first, "code")
	if err != nil || out.Outcome != FaultWaiting {
		t.Fatalf("%+v, %v", out, err)
	}
	if got := f.order(o.ID); got.Status != OrderAftersale || !got.Reissue {
		t.Fatalf("%+v", got)
	}
	exclusiveOK(t, s.DispatchShop()) // the refused card is not in stock
	if f.order(o.ID).Status != OrderAftersale {
		t.Fatal("delivered a refused card")
	}
	// Its owner may have seen the password, so it only comes back with a new one.
	wantCode(t, s.EditExclusive(first, ExclusiveEdit{TOTPSecret: "GEZDGNBVGY3TQOJQ"}, "platform"), "password_seen")
	exclusiveOK(t, s.EditExclusive(first, ExclusiveEdit{Password: "a new password"}, "platform"))
	f.now = f.now.Add(2 * day)
	exclusiveOK(t, s.DispatchShop())
	if got := f.order(o.ID); got.Status != OrderActive || got.CardID != first || got.ends != o.ends+2*86400 {
		t.Fatalf("not delivered: %+v", got)
	}
	secret, err := s.ExclusiveSecret(u, d, first, ExclusiveFieldPassword)
	if err != nil || secret.Value != "a new password" {
		t.Fatal("wrong password", err)
	}
}

// The only card in stock is a bad one. Its buyer waits like everybody without
// stock, but ahead of new orders, and keeps the full term.
func TestOnlyCardInStockIsBad(t *testing.T) {
	f := newShop(t)
	s := f.st
	f.signsIn(ClientLoginOn)
	u, next := f.user("alice", ""), f.user("bob", "")
	d := f.laptop(u)
	bad := f.unseen("bad", "plus")
	f.fund(u, 5000, 0)
	f.fund(next, 5000, 0)
	p := f.plus(1000)
	o := f.buy(u, p, "")
	f.now = f.now.Add(time.Hour)
	later := f.buy(next, p, "")
	if out, err := f.refuse(u, d, bad, "blocked"); err != nil || out.Outcome != FaultWaiting {
		t.Fatalf("%+v, %v", out, err)
	}
	f.now = f.now.Add(3 * day)
	fresh := f.unseen("fresh", "plus")
	exclusiveOK(t, s.DispatchShop())
	got := f.order(o.ID)
	if got.Status != OrderActive || got.CardID != fresh || got.ends != o.ends+3*86400 || f.card(u, d, fresh).Login != LoginRequired {
		t.Fatalf("not delivered: %+v", got)
	}
	if f.order(later.ID).Status != OrderQueued {
		t.Fatal("a new order overtook it")
	}
	f.signIn(u, d, fresh, "a")
	if f.activeGrant(d) == nil {
		t.Fatal("cannot use it")
	}
}

// An account that worked and is gone goes to after-sales. The clock stops when
// the login ended, not when its owner noticed.
func TestLostAccountGoesToAftersale(t *testing.T) {
	type world struct {
		*shopFixture
		user, laptop, card string
		order              Order
		lost               time.Time
	}
	begin := func(t *testing.T, fault string) *world {
		w := &world{shopFixture: newShop(t)}
		w.signsIn(ClientLoginOn)
		w.user = w.shopFixture.user("alice", "")
		w.laptop = w.shopFixture.laptop(w.user)
		w.card = w.unseen("one", "plus")
		w.fund(w.user, 2800, 0)
		w.order = w.buy(w.user, w.plus(2800), "")
		w.signIn(w.user, w.laptop, w.card, "a")
		w.now = w.now.Add(8 * day)
		w.lost = w.now
		exclusiveOK(t, w.st.LoseDeviceLogin(w.user, w.laptop, w.card, 1))
		w.now = w.now.Add(2 * day)
		out, err := w.refuse(w.user, w.laptop, w.card, fault)
		if err != nil || out.Outcome != FaultManual {
			t.Fatalf("%+v, %v", out, err)
		}
		return w
	}
	for _, fault := range []string{"blocked", "missing", "plan"} {
		w := begin(t, fault)
		o := w.shopFixture.order(w.order.ID)
		if a := loadExclusiveTest(t, w.st, w.card); a.Status != "fault" || a.Fault != fault || o.Status != OrderAftersale || o.Reissue || o.paused != w.lost.Unix() || w.activeGrant(w.laptop) != nil {
			t.Fatalf("%s: %+v %+v", fault, a, o)
		}
		if _, err := w.refuse(w.user, w.laptop, w.card, fault); !errors.Is(err, ErrConflict) {
			t.Fatal("reported twice", err)
		}
	}
	// 20 of 28 days are left, whatever the administrator does and when.
	t.Run("restored", func(t *testing.T) {
		w := begin(t, "blocked")
		w.now = w.now.Add(5 * day)
		exclusiveOK(t, w.st.EditExclusive(w.card, ExclusiveEdit{}, "platform"))
		if w.shopFixture.order(w.order.ID).Status != OrderAftersale {
			t.Fatal("the clock runs before anybody can use it")
		}
		w.signIn(w.user, w.laptop, w.card, "b")
		if o := w.shopFixture.order(w.order.ID); o.Status != OrderActive || o.ends != w.unix(20*day) || w.activeGrant(w.laptop) == nil {
			t.Fatalf("%+v", o)
		}
	})
	t.Run("another account", func(t *testing.T) {
		w := begin(t, "blocked")
		exclusiveOK(t, w.st.ReissueOrder(w.order.ID, "", "platform"))
		w.now = w.now.Add(5 * day)
		fresh := w.unseen("two", "plus")
		exclusiveOK(t, w.st.DispatchShop())
		if o := w.shopFixture.order(w.order.ID); o.Status != OrderActive || o.CardID != fresh || o.ends != w.unix(20*day) || w.shopFixture.card(w.user, w.laptop, w.card).ID != "" {
			t.Fatalf("%+v", o)
		}
	})
	t.Run("refund", func(t *testing.T) {
		w := begin(t, "blocked")
		w.now = w.now.Add(5 * day)
		q, err := w.st.RefundOrder(w.order.ID, "", "platform")
		if err != nil || q.Cash != 2000 || w.shopFixture.order(w.order.ID).Status != OrderRefunded {
			t.Fatalf("%+v, %v", q, err)
		}
		w.wallet(w.user, 2000, 0)
	})
	t.Run("worked elsewhere", func(t *testing.T) {
		w := &world{shopFixture: newShop(t)}
		w.signsIn(ClientLoginOn)
		u := w.shopFixture.user("alice", "")
		d, other := w.shopFixture.laptop(u), w.shopFixture.laptop(u)
		card := w.unseen("one", "plus")
		w.fund(u, 2800, 0)
		o := w.buy(u, w.plus(2800), "")
		w.signIn(u, d, card, "a")
		w.signIn(u, other, card, "b")
		exclusiveOK(t, w.st.LoseDeviceLogin(u, d, card, 1))
		w.now = w.now.Add(3 * day)
		q := QuotaSnapshot{HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, HasSecondaryWindow: true, SecondaryWindowSeconds: 604800}
		_, err := w.st.SaveDeviceQuota(u, other, card, "plus", q, "")
		exclusiveOK(t, err)
		worked := w.now.Unix()
		w.now = w.now.Add(day)
		_, err = w.refuse(u, d, card, "blocked")
		exclusiveOK(t, err)
		if got := w.shopFixture.order(o.ID); got.paused != worked || w.activeGrant(other) != nil {
			t.Fatalf("%+v", got)
		}
		// Restored while the other login still works: the same days are not
		// given back again when the account is lost for good.
		exclusiveOK(t, w.st.EditExclusive(card, ExclusiveEdit{}, "platform"))
		if w.shopFixture.order(o.ID).Status != OrderActive {
			t.Fatal("not resumed")
		}
		w.now = w.now.Add(day)
		_, err = w.refuse(u, d, card, "blocked")
		exclusiveOK(t, err)
		if got := w.shopFixture.order(o.ID); got.paused != w.now.Unix() {
			t.Fatalf("counted twice: %+v", got)
		}
	})
	t.Run("password", func(t *testing.T) {
		w := begin(t, "password")
		if o := w.shopFixture.order(w.order.ID); o.Status != OrderActive || loadExclusiveTest(t, w.st, w.card).Fault != "" {
			t.Fatalf("the owner may have changed it: %+v", o)
		}
		exclusiveOK(t, w.st.RequestHelp(w.order.ID, w.user, "登录不了"))
	})
	// Without an order there is no clock. The account is only taken out of use.
	t.Run("assigned by hand", func(t *testing.T) {
		f := newPoolFixture(t)
		f.signsIn(ClientLoginOn)
		u := exclusiveUser(t, f.st, "alice")
		d := f.laptop(u)
		card := f.unseen("one", "plus")
		exclusiveOK(t, f.st.AssignExclusive(card, u, "", "platform"))
		f.signIn(u, d, card, "a")
		ends := loadExclusiveTest(t, f.st, card).EndsAt
		_, err := f.refuse(u, d, card, "blocked")
		exclusiveOK(t, err)
		if a := loadExclusiveTest(t, f.st, card); a.Status != "fault" || a.EndsAt != ends || f.activeGrant(d) != nil {
			t.Fatalf("%+v", a)
		}
	})
}

// What computers say about an account arrives in any order. Neither that nor
// the administrator may give more time back than was lost.
func TestReportsOutOfOrder(t *testing.T) {
	type world struct {
		*shopFixture
		u, a, b, card string
		o             Order
	}
	begin := func(t *testing.T) *world {
		w := &world{shopFixture: newShop(t)}
		w.signsIn(ClientLoginOn)
		w.u = w.user("alice", "")
		w.a, w.b = w.laptop(w.u), w.laptop(w.u)
		w.card = w.unseen("one", "plus")
		w.fund(w.u, 2800, 0)
		w.o = w.buy(w.u, w.plus(2800), "")
		w.signIn(w.u, w.a, w.card, "a")
		w.signIn(w.u, w.b, w.card, "b")
		return w
	}
	t.Run("an old refusal", func(t *testing.T) {
		w := begin(t)
		for _, d := range []string{w.a, w.b} {
			exclusiveOK(t, w.st.LoseDeviceLogin(w.u, d, w.card, 1))
		}
		one, two := w.begin(w.u, w.a, w.card), w.begin(w.u, w.b, w.card)
		_, err := w.st.FailDeviceLogin(w.u, w.a, w.card, one, "blocked")
		exclusiveOK(t, err)
		exclusiveOK(t, w.st.EditExclusive(w.card, ExclusiveEdit{}, "platform"))
		w.signIn(w.u, w.a, w.card, "c")
		_, err = w.st.FailDeviceLogin(w.u, w.b, w.card, two, "blocked")
		wantCode(t, err, "flow_missing")
		if w.order(w.o.ID).Status != OrderActive || w.activeGrant(w.a) == nil {
			t.Fatal("taken out of use again")
		}
		// An old sign-in must not replace the new one either, and none counts twice.
		old, next := w.begin(w.u, w.a, w.card), w.begin(w.u, w.a, w.card)
		w.signIn(w.u, w.b, w.card, "d") // another computer is no reason to refuse this one
		exclusiveOK(t, w.st.SaveDeviceLogin(w.u, w.a, w.card, next, w.login(w.card, "e", 1)))
		wantCode(t, w.st.SaveDeviceLogin(w.u, w.a, w.card, old, w.login(w.card, "old", 1)), "flow_missing")
		again := w.attempt(w.a, w.card)
		_, err = w.st.FailDeviceLogin(w.u, w.a, w.card, again, "password")
		exclusiveOK(t, err)
		_, err = w.st.FailDeviceLogin(w.u, w.a, w.card, again, "password")
		wantCode(t, err, "flow_missing")
		again = w.attempt(w.a, w.card)
		w.now = w.now.Add(2 * time.Hour)
		wantCode(t, w.st.SaveDeviceLogin(w.u, w.a, w.card, again, w.login(w.card, "late", 1)), "flow_missing")
	})
	t.Run("the server's login still works", func(t *testing.T) {
		w := &world{shopFixture: newShop(t)}
		w.u = w.user("alice", "")
		w.a = w.laptop(w.u)
		w.card = w.readyCard("one", "plus").ID
		w.fund(w.u, 2800, 0)
		w.o = w.buy(w.u, w.plus(2800), "")
		w.signsIn(ClientLoginOn)
		in := w.login(w.card, "a", 1)
		exclusiveOK(t, w.save(w.u, w.a, w.card, in))
		exclusiveOK(t, w.st.LoseDeviceLogin(w.u, w.a, w.card, 1))
		_, err := w.refuse(w.u, w.a, w.card, "blocked")
		exclusiveOK(t, err)
		w.now = w.now.Add(time.Minute)
		exclusiveOK(t, w.st.EditExclusive(w.card, ExclusiveEdit{}, "platform"))
		if (w.activeGrant(w.a) != nil) != (w.order(w.o.ID).Status == OrderActive) {
			t.Fatal("in use while the clock stands still")
		}
		if w.activeGrant(w.a) == nil {
			t.Fatal("not delivered")
		}
	})
	t.Run("the server's login has run out", func(t *testing.T) {
		w := &world{shopFixture: newShop(t)}
		w.u = w.user("alice", "")
		w.a = w.laptop(w.u)
		w.card = w.readyCard("one", "plus").ID
		w.fund(w.u, 2800, 0)
		w.o = w.buy(w.u, w.plus(2800), "")
		w.signsIn(ClientLoginOn)
		w.signIn(w.u, w.a, w.card, "a")
		exclusiveOK(t, w.st.LoseDeviceLogin(w.u, w.a, w.card, 1))
		_, err := w.refuse(w.u, w.a, w.card, "blocked")
		exclusiveOK(t, err)
		w.now = w.now.Add(2 * day)
		exclusiveOK(t, w.st.EditExclusive(w.card, ExclusiveEdit{}, "platform"))
		if w.order(w.o.ID).Status != OrderAftersale {
			t.Fatal("the clock runs although nothing can be delivered")
		}
		a := loadExclusiveTest(t, w.st, w.card)
		in := w.login(w.card, "server", 1)
		in.Bundle.ChatGPTAccountID = a.AccountID
		exclusiveOK(t, w.st.SaveExclusiveLogin(w.card, a.Generation, AccountUpsertInput{Email: a.Email, ChatGPTAccountID: a.AccountID, ChatGPTUserID: a.UserID, PlanType: "plus", ATExpiresAt: w.unix(day), Bundle: in.Bundle, SourceKind: "refresh", Actor: "scheduler"}))
		if o := w.order(w.o.ID); o.Status != OrderActive || o.ends != w.unix(28*day) {
			t.Fatalf("renewed, but %+v", o)
		}
	})
	t.Run("ended early", func(t *testing.T) {
		w := begin(t)
		_, err := w.st.db.Exec(`UPDATE shop_orders SET status='ended' WHERE id=?`, w.o.ID)
		exclusiveOK(t, err)
		_, err = w.refuse(w.u, w.a, w.card, "blocked")
		exclusiveOK(t, err)
		if w.order(w.o.ID).Status != OrderEnded {
			t.Fatal("an order that somebody ended comes back")
		}
	})
	t.Run("settled", func(t *testing.T) {
		w := begin(t)
		w.now = w.now.Add(8 * day)
		exclusiveOK(t, w.st.LoseDeviceLogin(w.u, w.a, w.card, 1))
		w.now = w.now.Add(2 * day)
		_, err := w.refuse(w.u, w.a, w.card, "blocked")
		exclusiveOK(t, err)
		// Waiting for the administrator, a computer may report but not fetch.
		_, _, err = w.st.DeviceLoginTokens(w.u, w.b, w.card, 0)
		wantCode(t, err, "card_fault")
		exclusiveOK(t, w.st.ReissueOrder(w.o.ID, "", "platform"))
		before := w.order(w.o.ID).paused
		if err = w.renew(w.u, w.b, w.card, "b", 2); !errors.Is(err, ErrConflict) {
			t.Fatal("the old account still takes renewals", err)
		}
		if _, _, err = w.st.DeviceLoginTokens(w.u, w.b, w.card, 0); !errors.Is(err, ErrConflict) || w.order(w.o.ID).paused != before {
			t.Fatal("changed after the decision", err)
		}
	})
	t.Run("quota", func(t *testing.T) {
		w := begin(t)
		read := func(device string, used float64, at time.Duration) {
			t.Helper()
			_, err := w.st.SaveDeviceQuota(w.u, device, w.card, "plus", QuotaSnapshot{HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, PrimaryUsedPercent: used, HasSecondaryWindow: true, SecondaryWindowSeconds: 604800, ReadAt: w.now.Add(at).UnixMilli()}, "")
			exclusiveOK(t, err)
		}
		w.now = w.now.Add(time.Hour)
		read(w.a, 100, -10*time.Millisecond)
		read(w.b, 90, -20*time.Millisecond) // sent earlier within the same second
		if q := w.shopFixture.card(w.u, w.a, w.card).Quota; q[0].Remaining != 0 {
			t.Fatal("an old reading replaced a newer one", q)
		}
		read(w.b, 50, time.Hour) // a clock that is wrong gets no credit
		w.now = w.now.Add(2 * time.Second)
		slow := QuotaSnapshot{HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, HasSecondaryWindow: true, SecondaryWindowSeconds: 604800, ReadAt: w.now.Add(-time.Millisecond).UnixMilli()}
		read(w.b, 60, 0)
		exclusiveOK(t, w.st.SaveOwnQuota(OwnLogin{CardID: w.card, Plan: "plus"}, slow, "")) // the server asked before
		if q := w.shopFixture.card(w.u, w.a, w.card).Quota; q[0].Remaining != 40 {
			t.Fatal(q)
		}
	})
}

// keep remembers the tables that sign-ins and orders change, and returns how to
// go back to them.
func (f *poolFixture) keep() (back func()) {
	f.t.Helper()
	tables := []string{"exclusive_accounts", "exclusive_logins", "exclusive_signins", "shop_orders", "shop_order_events", "accounts", "grants", "devices"}
	run := func(parts ...string) {
		f.t.Helper()
		sql := "PRAGMA foreign_keys=OFF; BEGIN;"
		for _, name := range tables {
			for _, part := range parts {
				sql += strings.ReplaceAll(part, "@", name) + ";"
			}
		}
		conn, err := f.st.db.Conn(context.Background())
		exclusiveOK(f.t, err)
		defer conn.Close()
		_, err = conn.ExecContext(context.Background(), sql+"COMMIT; PRAGMA foreign_keys=ON;")
		exclusiveOK(f.t, err)
	}
	run("DROP TABLE IF EXISTS keep_@", "CREATE TABLE keep_@ AS SELECT * FROM @")
	return func() { run("DELETE FROM @", "INSERT INTO @ SELECT * FROM keep_@") }
}

func orders(n int, do func([]int)) (count int) {
	at := make([]int, 0, n)
	var next func()
	next = func() {
		if len(at) == n {
			do(at)
			count++
		}
		for i := range n {
			if !slices.Contains(at, i) {
				at = append(at, i)
				next()
				at = at[:len(at)-1]
			}
		}
	}
	next()
	return count
}

// Two computers had the account. A lost its login on day 8, B renewed on day 10
// and lost it on day 12, and OpenAI refuses both later. Some of these reports
// are late. Whatever the order in which they arrive then, the same time is left.
func TestTimeLeftDoesNotDependOnTheOrderOfReports(t *testing.T) {
	total := 0
	for _, end := range []time.Duration{14 * day, 28*day + 5*time.Second} { // when they arrive
		for late := range 8 {
			f := newShop(t)
			s := f.st
			f.signsIn(ClientLoginOn)
			u := f.user("alice", "")
			a, b := f.laptop(u), f.laptop(u)
			card := f.unseen("one", "plus")
			f.fund(u, 2800, 0)
			o := f.buy(u, f.plus(2800), "")
			start := f.now
			f.signIn(u, a, card, "a")
			f.signIn(u, b, card, "b")
			version := int64(1)
			lost := func(d string, v *int64) func() error {
				return func() error { return s.LoseDeviceLogin(u, d, card, *v) }
			}
			one := int64(1)
			var flows [2]string
			scan := func() error {
				if err := s.ShopPass(); err != nil {
					return err
				}
				_, err := s.EndDeviceLogins()
				return err
			}
			refuse := func(d string, i int) func() error {
				return func() error { _, err := s.FailDeviceLogin(u, d, card, flows[i], "blocked"); return err }
			}
			arrives := []func() error{refuse(a, 0), refuse(b, 1), scan}
			for i, fact := range []struct {
				day time.Duration
				do  func() error
			}{{8, lost(a, &one)}, {10, func() error { return f.renew(u, b, card, "b", 2) }}, {12, lost(b, &version)}} {
				if late&(1<<i) != 0 {
					arrives = append(arrives, fact.do)
					continue
				}
				f.now = start.Add(fact.day * day)
				exclusiveOK(t, fact.do())
				if i == 1 {
					version = 2
				}
			}
			if late&2 != 0 {
				version = 2 // it lost what it had renewed
			}
			f.now = start.Add(end - 10*time.Second)
			flows[0], flows[1] = f.attempt(a, card), f.attempt(b, card)
			f.now = start.Add(end)
			back := f.keep()
			seen := map[string][]int{}
			total += orders(len(arrives), func(at []int) {
				for _, i := range at {
					_ = arrives[i]() // some are refused, depending on the order
				}
				got := f.order(o.ID)
				left := "ended"
				if got.Status == OrderAftersale {
					q, err := s.RefundQuote(o.ID)
					exclusiveOK(t, err)
					left = fmt.Sprint((got.ends-got.paused)/86400, " days, ", q.Cash)
				}
				if seen[left] == nil {
					seen[left] = slices.Clone(at)
				}
				back()
			})
			if len(seen) != 1 {
				t.Errorf("arriving after %v, late facts %03b: %v", end, late, seen)
			}
			want := "14 days, 1400"
			switch {
			case late == 0 || late == 2: // a login that has ended is not renewed
				want = "16 days, 1600"
			case end > 28*day:
				// Only what the server knew before the end counts.
				want = [...]string{"16 days, 1600", "16 days, 1600", "16 days, 1600", "16 days, 1600", "18 days, 1800", "ended", "20 days, 2000", "ended"}[late]
			}
			if seen[want] == nil {
				t.Errorf("arriving after %v, late facts %03b: %v, want %s", end, late, seen, want)
			}
		}
	}
	t.Log(total, "orders of arrival")
}

// The account was lost before the service ended, and OpenAI's word on it comes
// after the end. The time that was left is kept, but nobody can claim it later.
func TestLossBeforeTheEndIsReportedAfterIt(t *testing.T) {
	for _, scanned := range []bool{false, true} {
		f := newShop(t)
		s := f.st
		f.signsIn(ClientLoginOn)
		u := f.user("alice", "")
		d := f.laptop(u)
		card := f.unseen("one", "plus")
		f.fund(u, 2800, 0)
		o := f.buy(u, f.plus(2800), "")
		f.signIn(u, d, card, "a")
		f.now = f.now.Add(27 * day)
		exclusiveOK(t, s.LoseDeviceLogin(u, d, card, 1))
		f.now = f.now.Add(day - 5*time.Minute)
		before := f.begin(u, d, card)
		f.now = f.now.Add(10 * time.Minute)
		if scanned {
			exclusiveOK(t, s.ShopPass())
			_, err := s.EndDeviceLogins()
			exclusiveOK(t, err)
			if f.order(o.ID).Status != OrderEnded {
				t.Fatal("not ended")
			}
		}
		if _, err := s.StartDeviceLogin(u, d, card); err == nil {
			t.Fatal("begins a sign-in after the end")
		}
		_, err := s.FailDeviceLogin(u, d, card, before, "password")
		if err == nil {
			t.Fatal("a password that was refused proves nothing")
		}
		// Signed in, but the subscription is gone: the server finds that out itself.
		back := f.keep()
		free := f.login(card, "free", 1)
		free.PlanType = "free"
		if err = s.SaveDeviceLogin(u, d, card, before, free); !errors.Is(err, ErrPlanMismatch) {
			t.Fatal(err)
		}
		if _, err = s.FailDeviceLogin(u, d, card, before, "plan"); err != nil || f.order(o.ID).Status != OrderAftersale {
			t.Fatal("the subscription ended before the service", err)
		}
		back()
		if err = s.SaveDeviceLogin(u, d, card, before, f.login(card, "b", 1)); err == nil {
			t.Fatal("signed in after the end")
		}
		if out, err := s.FailDeviceLogin(u, d, card, before, "blocked"); err != nil || out.Outcome != FaultManual {
			t.Fatalf("scanned=%t: %+v, %v", scanned, out, err)
		}
		if q, err := s.RefundQuote(o.ID); err != nil || q.Cash != 100 || f.order(o.ID).Status != OrderAftersale {
			t.Fatalf("one day is left: %+v, %v", q, err)
		}
		if _, err = s.FailDeviceLogin(u, d, card, before, "blocked"); err == nil {
			t.Fatal("reported twice")
		}
		exclusiveOK(t, s.ReissueOrder(o.ID, "", "platform"))
		fresh := f.unseen("two", "plus")
		exclusiveOK(t, s.DispatchShop())
		if got := f.order(o.ID); got.CardID != fresh || got.ends != f.unix(day) {
			t.Fatalf("%+v", got)
		}
	}
	// Without a loss that the server knew of, or long after the end, it is over.
	for _, late := range []bool{false, true} {
		f := newShop(t)
		s := f.st
		f.signsIn(ClientLoginOn)
		u := f.user("alice", "")
		d := f.laptop(u)
		card := f.unseen("one", "plus")
		f.fund(u, 2800, 0)
		o := f.buy(u, f.plus(2800), "")
		f.signIn(u, d, card, "a")
		f.now = f.now.Add(28*day - time.Minute)
		wait := 2 * time.Minute
		if late {
			exclusiveOK(t, s.LoseDeviceLogin(u, d, card, 1))
			wait = 2 * time.Hour
		}
		flow := f.begin(u, d, card)
		f.now = f.now.Add(wait)
		if _, err := s.FailDeviceLogin(u, d, card, flow, "blocked"); !errors.Is(err, ErrConflict) || f.order(o.ID).Status != OrderActive {
			t.Fatal("claimed afterwards", err)
		}
	}
}

func TestWhoSignsIn(t *testing.T) {
	f := newShop(t)
	s := f.st
	tester, other := f.user("tester", ""), f.user("other", "")
	f.fund(tester, 5000, 0)
	f.fund(other, 5000, 0)
	p := f.plus(1000)
	waiting, wants := f.buy(other, p, ""), f.buy(tester, p, "")
	// The mark alone changes nothing: the switch is a decision of its own.
	markInsider(t, s, tester, true)
	if set, err := s.ClientLoginSettings(); err != nil || set.Mode != ClientLoginOff || set.Insiders != 1 {
		t.Fatalf("%+v %v", set, err)
	}
	if yes, err := buyerSignsIn(s.db, tester); err != nil || yes {
		t.Fatal("takes part without the switch", err)
	}
	f.signsIn(ClientLoginTest, tester)
	unseen := f.unseen("unseen", "plus")
	exclusiveOK(t, s.DispatchShop())
	// The first in line cannot use this card, and must not hold up the second.
	if f.order(waiting.ID).Status != OrderQueued || f.order(wants.ID).CardID != unseen {
		t.Fatal("the unseen card went to the wrong user")
	}
	for user, want := range map[string]int64{tester: 1, other: 0} {
		f.unseen("more-"+user, "plus")
		list, err := s.ProductsFor(user)
		exclusiveOK(t, err)
		if (list[0].Stock > 0) != (want > 0) {
			t.Fatalf("%s sees %d in stock", user, list[0].Stock)
		}
	}
	ready := f.readyCard("ready", "plus").ID
	exclusiveOK(t, s.DispatchShop())
	if f.order(waiting.ID).CardID != ready {
		t.Fatal("not served from the server's own logins")
	}
	wantCode(t, s.AssignExclusive(f.unseen("manual", "plus"), other, "", "platform"), "client_login_only")

	// An old client can neither sign in nor be told how.
	old, laptop := f.device(tester), f.laptop(tester)
	if a := f.card(tester, old, unseen); a.Status != "update_required" || a.Login != "" {
		t.Fatalf("old client: %+v", a)
	}
	_, err := s.StartDeviceLogin(tester, old, unseen)
	wantCode(t, err, "client_update")
	d := f.device(other)
	exclusiveOK(t, s.EnsureExclusiveDeviceGrant(other, d))
	if a := f.card(other, d, ready); a.Login != LoginServer || f.activeGrant(d) == nil {
		t.Fatalf("others go on as before: %+v", a)
	}
	exclusiveOK(t, s.SetDeviceFeatures(other, d, true))
	_, err = s.StartDeviceLogin(other, d, ready)
	wantCode(t, err, "client_login_off")

	// Turning the switch off ends nothing that works, and allows its repair.
	f.signIn(tester, laptop, unseen, "a")
	f.signsIn(ClientLoginOff)
	if a := f.card(tester, laptop, unseen); a.Login != LoginDevice || f.activeGrant(laptop) == nil {
		t.Fatalf("cut off: %+v", a)
	}
	exclusiveOK(t, s.LoseDeviceLogin(tester, laptop, unseen, 1))
	if _, err = s.StartDeviceLogin(tester, laptop, unseen); err != nil {
		t.Fatal("cannot repair its login", err)
	}
	f.signIn(tester, laptop, unseen, "b")

	// A client that went back to an old version cannot use its login.
	exclusiveOK(t, s.SetDeviceFeatures(tester, laptop, false))
	if a := f.card(tester, laptop, unseen); a.Status != "update_required" || f.activeGrant(laptop) != nil {
		t.Fatalf("old version: %+v", a)
	}
	exclusiveOK(t, s.SetDeviceFeatures(tester, laptop, true))
	if f.activeGrant(laptop) == nil {
		t.Fatal("not back after the update")
	}
}

func TestUploadedLoginMustFitTheCard(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	f.signsIn(ClientLoginOn)
	u, v := exclusiveUser(t, s, "owner"), exclusiveUser(t, s, "stranger")
	d, theirs := f.laptop(u), f.laptop(v)
	id, more := f.unseen("one", "plus"), f.unseen("two", "plus")
	exclusiveOK(t, s.AssignExclusive(id, u, "", "platform"))
	exclusiveOK(t, s.AssignExclusive(more, v, "", "platform"))
	for name, c := range map[string]struct {
		change func(*DeviceLoginInput)
		code   string
	}{
		"another address":  {func(in *DeviceLoginInput) { in.Email = "two@example.test" }, "wrong_account"},
		"placeholder":      {func(in *DeviceLoginInput) { in.Bundle.RefreshToken = vault.PlaceholderRefreshToken }, ""},
		"no refresh token": {func(in *DeviceLoginInput) { in.Bundle.RefreshToken = "" }, ""},
		"no identity":      {func(in *DeviceLoginInput) { in.UserID = "" }, ""},
		"expired":          {func(in *DeviceLoginInput) { in.ATExpiresAt = f.unix(0) }, ""},
		"no version":       {func(in *DeviceLoginInput) { in.Version = 0 }, ""},
		"another plan":     {func(in *DeviceLoginInput) { in.PlanType = "pro" }, "plan_mismatch"},
		"no plan":          {func(in *DeviceLoginInput) { in.PlanType = "free" }, "plan_mismatch"},
	} {
		in := f.login(id, "x", 1)
		c.change(&in)
		err := f.save(u, d, id, in)
		if c.code != "" {
			wantCode(t, err, c.code)
		} else if !errors.Is(err, ErrInvalid) {
			t.Fatal(name, err)
		}
	}
	// Someone else's card, computer or login.
	if err := f.save(v, theirs, id, f.login(id, "x", 1)); !errors.Is(err, ErrNotFound) {
		t.Fatal("signed in to another user's card", err)
	}
	if err := f.save(u, theirs, id, f.login(id, "x", 1)); !errors.Is(err, ErrForbidden) {
		t.Fatal("used another user's computer", err)
	}
	f.signIn(u, d, id, "x")
	stolen := f.login(more, "x", 1)
	wantCode(t, f.save(v, theirs, more, stolen), "login_reused")
	if _, _, err := s.DeviceLoginTokens(v, theirs, id, 0); !errors.Is(err, ErrNotFound) {
		t.Fatal("read another user's login", err)
	}
	// What a computer claims about itself blocks nobody else.
	a := loadExclusiveTest(t, s, id)
	if a.AccountID != "" || a.UserID != "" || a.VerifiedAt == "" {
		t.Fatalf("took over what a computer reported: %+v", a)
	}
}

func TestLoginsEndWithTheirReason(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	f.signsIn(ClientLoginOn)
	u := exclusiveUser(t, s, "owner")
	d, spare := f.laptop(u), f.laptop(u)
	id := f.unseen("one", "plus")
	exclusiveOK(t, s.AssignExclusive(id, u, "", "platform"))
	end := func(reason string, tokens ...string) {
		t.Helper()
		_, err := s.EndDeviceLogins()
		exclusiveOK(t, err)
		got := f.revoked()
		slices.Sort(got)
		if !slices.Equal(got, tokens) {
			t.Fatalf("%s revoked %v, want %v", reason, got, tokens)
		}
	}
	f.signIn(u, d, id, "a")
	f.signIn(u, d, id, "b")
	end("a new sign-in", "own-rt-a-1")
	f.signIn(u, spare, id, "c")
	_, err := s.RevokeDevice(spare, u, "gone", "platform")
	exclusiveOK(t, err)
	end("a removed computer", "own-rt-c-1")
	if f.activeGrant(d) == nil {
		t.Fatal("ended the wrong one")
	}
	_, err = s.UpdateTenantWithSync(u, TenantInput{UserKind: UserKindExclusive, Name: "owner", Status: "suspended", MaxDevices: 5}, "platform")
	exclusiveOK(t, err)
	end("a suspended user", "own-rt-b-1")
	_, err = s.UpdateTenantWithSync(u, TenantInput{UserKind: UserKindExclusive, Name: "owner", Status: "active", MaxDevices: 5}, "platform")
	exclusiveOK(t, err)
	if a := f.card(u, d, id); a.Login != LoginRequired {
		t.Fatalf("back without a sign-in: %+v", a)
	}
	f.signIn(u, d, id, "e")
	own, err := s.OwnLogins(id)
	exclusiveOK(t, err)
	exclusiveOK(t, s.EndDeviceLogin(id, own[0].ID, "platform"))
	if f.activeGrant(d) != nil || f.card(u, d, id).Login != LoginRequired {
		t.Fatal("the administrator could not end it")
	}
	end("the administrator", "own-rt-e-1")

	// A server that cannot be reached is asked again, for a day at most.
	f.signIn(u, d, id, "f")
	own, _ = s.OwnLogins(id)
	exclusiveOK(t, s.EndDeviceLogin(id, own[0].ID, "platform"))
	fail := func(context.Context, string) error { return errors.New("no network") }
	for range 3 {
		did, err := s.ProcessLoginRevocation(t.Context(), fail)
		if err != nil || !did {
			t.Fatal("gave up", err)
		}
		if did, _ = s.ProcessLoginRevocation(t.Context(), fail); did {
			t.Fatal("asked again at once")
		}
		f.now = f.now.Add(time.Hour)
	}
	if state, revoke, sealed := f.loginRow(id, d); state != "ending" || revoke != "pending" || !sealed {
		t.Fatal("lost the token", state, revoke)
	}
	f.now = f.now.Add(day)
	if _, err = s.ProcessLoginRevocation(t.Context(), fail); err != nil {
		t.Fatal(err)
	}
	if state, revoke, sealed := f.loginRow(id, d); state != "ended" || revoke != "failed" || sealed {
		t.Fatal("kept forever", state, revoke, sealed)
	}
}

func TestDeletingACardEndsItsLogins(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	f.signsIn(ClientLoginOn)
	u := exclusiveUser(t, s, "owner")
	d := f.laptop(u)
	for _, revoke := range []bool{true, false} {
		id := f.unseen(fmt.Sprint("card", revoke), "plus")
		exclusiveOK(t, s.AssignExclusive(id, u, "", "platform"))
		f.signIn(u, d, id, fmt.Sprint(revoke))
		p, err := s.PreviewAccountDeletion(id)
		if err != nil || p.Logins != 1 || !p.RevokeAvailable || p.Mode != "assigned" {
			t.Fatalf("preview %+v, %v", p, err)
		}
		if f.activeGrant(d) == nil {
			t.Fatal("the preview changed something")
		}
		r, err := s.ConfirmAccountDeletion(id, "platform", DeletionInput{ImpactVersion: p.ImpactVersion, RevokeUpstream: &revoke})
		exclusiveOK(t, err)
		var asked []string
		for {
			did, err := s.ProcessRevocation(t.Context(), func(_ context.Context, token, _ string) error { asked = append(asked, token); return nil })
			exclusiveOK(t, err)
			if !did {
				break
			}
		}
		want, status := []string{"own-rt-true-1"}, "pending"
		if !revoke {
			want, status = nil, "skipped"
		}
		if r.RevokeStatus != status || !slices.Equal(asked, want) || len(f.revoked()) != 0 {
			t.Fatal("revoked", r.RevokeStatus, asked)
		}
		if state, _, sealed := f.loginRow(id, d); state != "ended" || sealed || f.activeGrant(d) != nil {
			t.Fatal("left behind", state, sealed)
		}
		_, err = s.db.Exec(`UPDATE devices SET dispatch_enabled=1 WHERE id=?`, d)
		exclusiveOK(t, err)
	}
}

func TestComputersReportTheirQuota(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	f.signsIn(ClientLoginOn)
	u := exclusiveUser(t, s, "owner")
	d := f.laptop(u)
	a, b, c := f.unseen("one", "plus"), f.unseen("two", "plus"), f.unseen("three", "plus")
	for i, id := range []string{a, b, c} {
		exclusiveOK(t, s.AssignExclusive(id, u, "", "platform"))
		_, err := s.db.Exec("UPDATE exclusive_accounts SET ends_at=? WHERE id=?", f.unix(time.Duration(i+1)*day), id)
		exclusiveOK(t, err)
	}
	f.signIn(u, d, a, "a")
	f.signIn(u, d, c, "c")
	exclusiveOK(t, s.SetExclusiveAutoSwitch(u, true, "tenant"))
	report := func(id, plan string, five, week float64) (bool, error) {
		return s.SaveDeviceQuota(u, d, id, plan, QuotaSnapshot{HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, PrimaryUsedPercent: five, HasSecondaryWindow: true, SecondaryWindowSeconds: 604800, SecondaryUsedPercent: week}, "")
	}
	for _, id := range []string{a, c} {
		odd, err := report(id, "plus", 10, 20)
		if err != nil || odd {
			t.Fatal(odd, err)
		}
	}
	if q := f.card(u, d, a); len(q.Quota) != 2 || q.Quota[0].Remaining != 90 || q.Quota[1].Remaining != 80 || q.QuotaUpdatedAt == "" {
		t.Fatalf("reading: %+v", q)
	}
	_, err := report(b, "plus", 0, 0)
	wantCode(t, err, "login_ended")

	// The next card must be one that this computer is signed in to. The second
	// one ends sooner but would need somebody at the keyboard.
	if _, err = report(a, "plus", 100, 40); err != nil {
		t.Fatal(err)
	}
	if g := f.activeGrant(d); g == nil || g.AccountID != c {
		t.Fatalf("switched to %+v", g)
	}

	// A computer cannot take its own card out of use by what it reports.
	odd, err := report(c, "free", 10, 10)
	if err != nil || !odd || loadExclusiveTest(t, s, c).Fault != "" || f.activeGrant(d) == nil {
		t.Fatal("believed the computer", odd, err)
	}
	exclusiveOK(t, s.ConfirmFault(c, "plan"))
	if x := loadExclusiveTest(t, s, c); x.Status != "fault" || f.activeGrant(d) != nil && f.activeGrant(d).AccountID == c {
		t.Fatalf("still delivered: %+v", x)
	}
	if _, err = s.SaveDeviceQuota(u, d, a, "", QuotaSnapshot{}, strings.Repeat("很长", 100)); err != nil {
		t.Fatal(err)
	}
	if note := f.card(u, d, a).QuotaError; len([]rune(note)) != 60 {
		t.Fatal("kept a long message", len([]rune(note)))
	}
}

func TestClientLoginRaces(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	f.signsIn(ClientLoginOn)
	u := exclusiveUser(t, s, "owner")
	id := f.unseen("one", "plus")
	exclusiveOK(t, s.AssignExclusive(id, u, "", "platform"))
	var devices []string
	for range 4 {
		devices = append(devices, f.laptop(u))
	}
	var wg sync.WaitGroup
	for i, d := range devices {
		in := f.login(id, fmt.Sprint(i), 1)
		for range 3 { // the same upload, repeated
			wg.Go(func() {
				if err := f.save(u, d, id, in); err != nil {
					t.Error(err)
				}
			})
		}
	}
	wg.Wait()
	own, err := s.OwnLogins(id)
	if err != nil || len(own) != len(devices) {
		t.Fatal(len(own), err)
	}
	// The administrator renews a login while its computer does the same.
	for _, l := range own {
		mine, theirs := f.login(id, "mine-"+l.DeviceID, 2), f.login(id, "server-"+l.DeviceID, 0)
		var errs [2]error
		wg.Go(func() { errs[0] = s.RenewDeviceLogin(u, l.DeviceID, id, mine) })
		wg.Go(func() { errs[1] = s.RenewOwnLogin(l, theirs, "platform") })
		wg.Wait()
		if (errs[0] == nil) == (errs[1] == nil) {
			t.Fatal("both or neither won", errs)
		}
		for _, err := range errs {
			if err != nil {
				wantCode(t, err, "login_outdated")
			}
		}
	}
	var open int
	exclusiveOK(t, s.db.QueryRow(`SELECT count(*) FROM exclusive_logins WHERE state='active' AND version=2`).Scan(&open))
	if open != len(devices) {
		t.Fatal(open)
	}
}

func TestAdministratorSeesLoginsAndOwnersDoNot(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	f.signsIn(ClientLoginOn)
	u := exclusiveUser(t, s, "owner")
	d := f.laptop(u)
	id := f.unseen("one", "pro")
	exclusiveOK(t, s.AssignExclusive(id, u, "", "platform"))
	other, old := f.laptop(u), f.device(u)
	f.signIn(u, d, id, "a")
	// The portal marks the computers that cannot use the card yet, and why.
	for _, c := range mustSnap(t, s, "tenant", u).Devices {
		if locked := slices.Contains(c.ExclusiveNeedsLogin, id); locked != (c.ID != d) || c.SignsIn != (c.ID != old) || c.ID == other && c.ExclusiveCurrentID != "" {
			t.Fatalf("computer %+v", c)
		}
	}
	snap := mustSnap(t, s, "platform", "")
	a := snap.ExclusiveAccounts[0]
	if snap.ClientLogin != ClientLoginOn || len(a.Logins) != 1 || a.Logins[0].DeviceID != d || a.Logins[0].State != "active" || a.VerifiedAt == "" || a.Status != "assigned" {
		t.Fatalf("%+v", a)
	}
	snap = mustSnap(t, s, "tenant", u)
	a = snap.ExclusiveAccounts[0]
	if snap.ClientLogin != "" || a.Logins != nil || a.VerifiedAt != "" || a.LoginNote != "" || a.HasInbox || a.ServerLogin != "" {
		t.Fatalf("the owner sees %+v", a)
	}
	set, err := s.ClientLoginSettings()
	if err != nil || set.Mode != ClientLoginOn || set.Unverified != 0 || set.Rules != "" {
		t.Fatalf("%+v, %v", set, err)
	}
	exclusiveOK(t, s.SetSigninRules(`{"a":"b"}`, "platform"))
	start, err := s.StartDeviceLogin(u, d, id)
	if err != nil || start.Rules != `{"a":"b"}` {
		t.Fatal("rules", start.Rules, err)
	}
	exclusiveOK(t, s.SetSigninRules("", "platform"))
	if start, err = s.StartDeviceLogin(u, d, id); err != nil || start.Rules != "" {
		t.Fatal("rules", start.Rules, err)
	}
}
