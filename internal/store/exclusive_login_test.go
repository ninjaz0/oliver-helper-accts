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

	"github.com/ninjaz0/oliver-helper-accts/internal/inbox"
	"github.com/ninjaz0/oliver-helper-accts/internal/mailsite"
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
// the server hears of it for the first time.
func TestLostAccountGoesToAftersale(t *testing.T) {
	type world struct {
		*shopFixture
		user, laptop, other, card string
		order                     Order
	}
	begin := func(t *testing.T, fault string) *world {
		w := &world{shopFixture: newShop(t)}
		w.signsIn(ClientLoginOn)
		w.user = w.shopFixture.user("alice", "")
		w.laptop, w.other = w.shopFixture.laptop(w.user), w.shopFixture.laptop(w.user)
		w.card = w.unseen("one", "plus")
		w.fund(w.user, 2800, 0)
		w.order = w.buy(w.user, w.plus(2800), "")
		w.signIn(w.user, w.laptop, w.card, "a")
		w.signIn(w.user, w.other, w.card, "b")
		w.now = w.now.Add(8 * day)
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
		if a := loadExclusiveTest(t, w.st, w.card); a.Status != "fault" || a.Fault != fault || o.Status != OrderAftersale || o.Reissue || o.paused != w.unix(0) || w.activeGrant(w.laptop) != nil {
			t.Fatalf("%s: %+v %+v", fault, a, o)
		}
		if _, err := w.refuse(w.user, w.laptop, w.card, fault); !errors.Is(err, ErrConflict) {
			t.Fatal("reported twice", err)
		}
	}
	// 18 of 28 days are left, whatever the administrator does and when.
	t.Run("restored", func(t *testing.T) {
		w := begin(t, "blocked")
		exclusiveOK(t, w.st.LoseDeviceLogin(w.user, w.other, w.card, 1))
		w.now = w.now.Add(5 * day)
		exclusiveOK(t, w.st.EditExclusive(w.card, ExclusiveEdit{}, "platform"))
		if w.shopFixture.order(w.order.ID).Status != OrderAftersale {
			t.Fatal("the clock runs before anybody can use it")
		}
		w.signIn(w.user, w.laptop, w.card, "b")
		if o := w.shopFixture.order(w.order.ID); o.Status != OrderActive || o.ends != w.unix(18*day) || w.activeGrant(w.laptop) == nil {
			t.Fatalf("%+v", o)
		}
	})
	t.Run("another account", func(t *testing.T) {
		w := begin(t, "blocked")
		exclusiveOK(t, w.st.ReissueOrder(w.order.ID, w.order.CardID, "", "platform"))
		w.now = w.now.Add(5 * day)
		fresh := w.unseen("two", "plus")
		exclusiveOK(t, w.st.DispatchShop())
		if o := w.shopFixture.order(w.order.ID); o.Status != OrderActive || o.CardID != fresh || o.ends != w.unix(18*day) || w.shopFixture.card(w.user, w.laptop, w.card).ID != "" {
			t.Fatalf("%+v", o)
		}
	})
	t.Run("refund", func(t *testing.T) {
		w := begin(t, "blocked")
		w.now = w.now.Add(5 * day)
		q, err := w.st.RefundOrder(w.order.ID, "", "platform")
		if err != nil || q.Cash != 1800 || w.shopFixture.order(w.order.ID).Status != OrderRefunded {
			t.Fatalf("%+v, %v", q, err)
		}
		w.wallet(w.user, 1800, 0)
	})
	t.Run("what comes later", func(t *testing.T) {
		w := begin(t, "blocked")
		stopped := w.shopFixture.order(w.order.ID)
		same := func(what string) {
			t.Helper()
			q, err := w.st.RefundQuote(w.order.ID)
			if o := w.shopFixture.order(w.order.ID); err != nil || q.Cash != 1800 || o.paused != stopped.paused || o.ends != stopped.ends || o.Status != OrderAftersale {
				t.Fatalf("%s: %+v, %+v, %v", what, o, q, err)
			}
		}
		same("at once")
		w.now = w.now.Add(day)
		late := w.attempt(w.other, w.card)
		_, err := w.st.FailDeviceLogin(w.user, w.other, w.card, late, "missing")
		wantCode(t, err, "card_fault")
		same("another refusal")
		wantCode(t, w.save(w.user, w.other, w.card, w.login(w.card, "c", 1)), "card_fault")
		same("a sign-in")
		q := QuotaSnapshot{HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, HasSecondaryWindow: true, SecondaryWindowSeconds: 604800}
		_, err = w.st.SaveDeviceQuota(w.user, w.other, w.card, "plus", q, "")
		wantCode(t, err, "card_fault")
		same("a reading")
		exclusiveOK(t, w.renew(w.user, w.other, w.card, "b", 2))
		if state, _, sealed := w.loginRow(w.card, w.other); state != "active" || !sealed {
			t.Fatal("the renewal is lost", state)
		}
		same("a renewal")
		own, err := w.st.OwnLogins(w.card)
		exclusiveOK(t, err)
		if stands, err := w.st.ConfirmFault(own[0], "plan"); err != nil || !stands {
			t.Fatal(stands, err)
		}
		same("the server's own word")
		exclusiveOK(t, w.st.ShopPass())
		same("a look at the ends")
		exclusiveOK(t, w.st.LoseDeviceLogin(w.user, w.other, w.card, 2))
		same("the end of a login")
	})
	t.Run("corrected in vain", func(t *testing.T) {
		w := begin(t, "blocked")
		stopped := w.unix(0)
		exclusiveOK(t, w.st.LoseDeviceLogin(w.user, w.other, w.card, 1))
		w.now = w.now.Add(5 * day)
		exclusiveOK(t, w.st.EditExclusive(w.card, ExclusiveEdit{}, "platform"))
		_, err := w.refuse(w.user, w.laptop, w.card, "blocked")
		exclusiveOK(t, err)
		if o := w.shopFixture.order(w.order.ID); o.Status != OrderAftersale || o.paused != stopped {
			t.Fatalf("stopped twice: %+v", o)
		}
	})
	t.Run("gone again", func(t *testing.T) {
		w := begin(t, "blocked")
		w.now = w.now.Add(5 * day)
		exclusiveOK(t, w.st.EditExclusive(w.card, ExclusiveEdit{}, "platform"))
		if w.shopFixture.order(w.order.ID).Status != OrderActive {
			t.Fatal("the other computer can go on")
		}
		w.now = w.now.Add(3 * day)
		_, err := w.refuse(w.user, w.laptop, w.card, "blocked")
		exclusiveOK(t, err)
		if q, err := w.st.RefundQuote(w.order.ID); err != nil || q.Cash != 1500 || w.shopFixture.order(w.order.ID).paused != w.unix(0) {
			t.Fatalf("15 days are left: %+v, %v", q, err)
		}
	})
	t.Run("sold to the same user again", func(t *testing.T) {
		w := begin(t, "blocked")
		_, err := w.st.RefundOrder(w.order.ID, "", "platform")
		exclusiveOK(t, err)
		_, err = w.st.EndDeviceLogins()
		exclusiveOK(t, err)
		exclusiveOK(t, w.st.EditExclusive(w.card, ExclusiveEdit{Password: "a new password"}, "platform"))
		w.fund(w.user, 2800, 0)
		o := w.buy(w.user, w.plus(2800), "")
		if o.CardID != w.card {
			t.Fatal("another card", o.CardID)
		}
		w.signIn(w.user, w.laptop, w.card, "again")
		w.now = w.now.Add(3 * day)
		_, err = w.refuse(w.user, w.laptop, w.card, "blocked")
		exclusiveOK(t, err)
		if q, err := w.st.RefundQuote(o.ID); err != nil || q.Cash != 2500 || w.shopFixture.order(w.order.ID).Status != OrderRefunded {
			t.Fatalf("25 days are left: %+v, %v", q, err)
		}
	})
	t.Run("renewed order", func(t *testing.T) {
		w := &world{shopFixture: newShop(t)}
		w.signsIn(ClientLoginOn)
		u := w.shopFixture.user("alice", "")
		d := w.shopFixture.laptop(u)
		card := w.unseen("one", "plus")
		w.fund(u, 5600, 0)
		o := w.buy(u, w.plus(2800), "")
		w.signIn(u, d, card, "a")
		w.now = w.now.Add(5 * day)
		w.buy(u, w.product(Product{Effect: EffectRenew, Plan: "plus", Price: 2800}), o.ID)
		w.now = w.now.Add(5 * day)
		_, err := w.refuse(u, d, card, "blocked")
		exclusiveOK(t, err)
		w.now = w.now.Add(day)
		if q, err := w.st.RefundQuote(o.ID); err != nil || q.Cash != 4600 {
			t.Fatalf("46 of 56 days are left: %+v, %v", q, err)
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
		exclusiveOK(t, f.st.AssignExclusive(card, u, "platform"))
		f.signIn(u, d, card, "a")
		ends := loadExclusiveTest(t, f.st, card).EndsAt
		_, err := f.refuse(u, d, card, "blocked")
		exclusiveOK(t, err)
		if a := loadExclusiveTest(t, f.st, card); a.Status != "fault" || a.EndsAt != ends || f.activeGrant(d) != nil {
			t.Fatalf("%+v", a)
		}
	})
}

// What computers say about an account arrives in any order.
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
		// Nor does one count that began before the administrator corrected the card.
		early := w.attempt(w.b, w.card)
		exclusiveOK(t, w.st.EditExclusive(w.card, ExclusiveEdit{Password: "corrected"}, "platform"))
		wantCode(t, w.st.SaveDeviceLogin(w.u, w.b, w.card, early, w.login(w.card, "early", 1)), "flow_missing")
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
		_, err = w.st.FailDeviceLogin(w.u, w.a, w.card, again, "password")
		wantCode(t, err, "flow_missing")
	})
	// OpenAI has given the login away. The computer was without a network since.
	t.Run("a late login", func(t *testing.T) {
		w := begin(t)
		late := w.attempt(w.a, w.card)
		w.now = w.now.Add(9 * 24 * time.Hour)
		w.begin(w.u, w.b, w.card) // which clears old ones away
		exclusiveOK(t, w.st.SaveDeviceLogin(w.u, w.a, w.card, late, w.login(w.card, "late", 1)))
		if own, err := w.st.OwnLogins(w.card); err != nil || len(own) != 2 {
			t.Fatal(own, err)
		}
		// The administrator has ended the login of this computer. One that it has not
		// reported yet must not bring that back.
		pending, other := w.attempt(w.a, w.card), w.attempt(w.b, w.card)
		own, err := w.st.OwnLogins(w.card)
		exclusiveOK(t, err)
		for _, l := range own {
			if l.DeviceID == w.a {
				exclusiveOK(t, w.st.EndDeviceLogin(w.card, l.ID, "platform"))
			}
		}
		wantCode(t, w.st.SaveDeviceLogin(w.u, w.a, w.card, pending, w.login(w.card, "back", 1)), "flow_missing")
		exclusiveOK(t, w.st.SaveDeviceLogin(w.u, w.b, w.card, other, w.login(w.card, "other", 1)))
		// Not for ever.
		old := w.attempt(w.a, w.card)
		if _, err = w.st.db.Exec(`UPDATE exclusive_signins SET began_at=began_at-? WHERE flow=?`, signinKept+1, old); err != nil {
			t.Fatal(err)
		}
		wantCode(t, w.st.SaveDeviceLogin(w.u, w.a, w.card, old, w.login(w.card, "old", 1)), "flow_missing")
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
		exclusiveOK(t, w.st.ReissueOrder(w.o.ID, w.o.CardID, "", "platform"))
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

// OpenAI's word that comes after the service ended changes nothing.
func TestRefusalAfterTheEndOfTheService(t *testing.T) {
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
		f.now = f.now.Add(28*day - time.Minute)
		exclusiveOK(t, s.LoseDeviceLogin(u, d, card, 1))
		flow := f.begin(u, d, card)
		f.now = f.now.Add(2 * time.Minute)
		if scanned {
			exclusiveOK(t, s.ShopPass())
		}
		if _, err := s.FailDeviceLogin(u, d, card, flow, "blocked"); !errors.Is(err, ErrConflict) {
			t.Fatal(err)
		}
		exclusiveOK(t, s.ShopPass())
		if got := f.order(o.ID); got.Status != OrderEnded || got.ends != o.ends {
			t.Fatalf("%+v", got)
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
	wantCode(t, s.AssignExclusive(f.unseen("manual", "plus"), other, "platform"), "client_login_only")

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
	exclusiveOK(t, s.AssignExclusive(id, u, "platform"))
	exclusiveOK(t, s.AssignExclusive(more, v, "platform"))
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
	exclusiveOK(t, s.AssignExclusive(id, u, "platform"))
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
		exclusiveOK(t, s.AssignExclusive(id, u, "platform"))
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
		exclusiveOK(t, s.AssignExclusive(id, u, "platform"))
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
	own, err := s.OwnLogins(c)
	exclusiveOK(t, err)
	if stands, err := s.ConfirmFault(own[0], "plan"); err != nil || !stands {
		t.Fatal(stands, err)
	}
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
	exclusiveOK(t, s.AssignExclusive(id, u, "platform"))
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
	exclusiveOK(t, s.AssignExclusive(id, u, "platform"))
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

// Whether a code arrives by email says nothing about the account.
func TestMissingMailCodeChangesNothing(t *testing.T) {
	f := newShop(t)
	s := f.st
	f.signsIn(ClientLoginOn)
	u := f.user("alice", "")
	d := f.laptop(u)
	first, spare := f.unseen("one", "plus"), f.unseen("two", "plus")
	f.fund(u, 5000, 0)
	o := f.buy(u, f.plus(1000), "")
	for range maxFaults + 2 {
		out, err := f.refuse(u, d, first, "mail")
		if err != nil || out.Outcome != FaultLater || out.CardID != "" {
			t.Fatalf("%+v, %v", out, err)
		}
	}
	if got := f.order(o.ID); got.Status != OrderActive || got.CardID != first || loadExclusiveTest(t, s, first).Fault != "" || loadExclusiveTest(t, s, spare).TenantID != "" {
		t.Fatalf("%+v", got)
	}
	box, err := s.ExclusiveInbox(u, d, first)
	if err != nil || box.Order != o.ID || box.Customer != "alice" || box.Kind != "manual" || box.URL != "" || box.Address != "one@example.test" {
		t.Fatal(box.Order, box.Customer, err)
	}
	// The administrator decides on another account, once.
	exclusiveOK(t, s.ReissueOrder(o.ID, first, "", "platform"))
	if got := f.order(o.ID); got.CardID == first {
		t.Fatal("not taken back")
	}
	f.now = f.now.Add(time.Minute)
	if _, err = s.ExclusiveInbox(u, d, first); err == nil {
		t.Fatal("still asks for the old account")
	}
}

// A sign-in on the computer did not work out, and the server has a login of its
// own: from then on the computer gets that one.
func TestServerLoginAfterAFailedSignIn(t *testing.T) {
	f := newShop(t)
	s := f.st
	f.signsIn(ClientLoginOn)
	u := f.user("alice", "")
	d := f.laptop(u)
	id := f.unseen("one", "plus")
	f.fund(u, 5000, 0)
	f.buy(u, f.plus(1000), "")
	if _, err := f.refuse(u, d, id, "mail"); err != nil {
		t.Fatal(err)
	}
	if a := f.card(u, d, id); a.Login != LoginRequired || f.activeGrant(d) != nil {
		t.Fatalf("%+v", a)
	}
	in := AccountUpsertInput{Email: "one@example.test", ChatGPTAccountID: "ws-" + id, ChatGPTUserID: "user-" + id, PlanType: "plus", ATExpiresAt: f.unix(time.Hour), SourceKind: "login", Actor: "platform"}
	in.Bundle = vault.TokenBundle{ChatGPTAccountID: "ws-" + id, AccessToken: "server-at", RefreshToken: "server-rt"}
	exclusiveOK(t, s.SaveExclusiveLogin(id, 0, in))
	f.sample(id, 0, 0)
	if a := f.card(u, d, id); a.Login != LoginServer {
		t.Fatalf("%+v", a)
	}
	t.Logf("delivered by itself: %t", f.activeGrant(d) != nil)
	if f.activeGrant(d) == nil {
		exclusiveOK(t, s.SetExclusiveCurrent(u, d, id, "device:"+d))
	}
	if f.activeGrant(d) == nil {
		t.Fatal("not delivered")
	}
	// A further attempt that fails takes nothing away.
	if _, err := f.refuse(u, d, id, "mail"); err != nil || f.activeGrant(d) == nil {
		t.Fatal("lost it", err)
	}
}

func TestMailSources(t *testing.T) {
	f := newShop(t)
	s := f.st
	add := func(kind, url string) (string, error) {
		f.n++
		return s.CreateExclusive(ExclusiveInput{Email: fmt.Sprintf("m%d@example.test", f.n), Password: demoExclusivePassword, TOTPSecret: demoExclusiveSeed, Plan: "plus", MailSource: kind, InboxURL: url}, "platform")
	}
	shown := func(id string) string {
		t.Helper()
		snap, err := s.BuildSnapshot("platform", "", func(string) bool { return false })
		exclusiveOK(t, err)
		for _, a := range snap.ExclusiveAccounts {
			if a.ID == id {
				return a.MailSource
			}
		}
		return "?"
	}
	const at = "https://codes.example.test/"
	for _, c := range []struct{ kind, url, want string }{{"", "", "manual"}, {"", at, "link"}, {"link", at, "link"}, {"site", at, "site"}, {"manual", at, "manual"}} {
		id, err := add(c.kind, c.url)
		if err != nil || shown(id) != c.want {
			t.Fatal(c, shown(id), err)
		}
	}
	for _, c := range [][2]string{{"site", ""}, {"link", ""}, {"site", "http://codes.example.test"}, {"pigeon", at}} {
		if _, err := add(c[0], c[1]); !errors.Is(err, ErrInvalid) {
			t.Fatal(c, err)
		}
	}
	id, err := add("site", at)
	exclusiveOK(t, err)
	profile := func() (kind, url string) {
		var sealed []byte
		var email string
		exclusiveOK(t, s.db.QueryRow(`SELECT email,enc_profile FROM exclusive_accounts WHERE id=?`, id).Scan(&email, &sealed))
		p, err := s.vault.OpenExclusiveProfile(id, email, sealed)
		exclusiveOK(t, err)
		return mailSource(p, "")
	}
	exclusiveOK(t, s.EditExclusive(id, ExclusiveEdit{MailSource: "site", Password: "another"}, "platform"))
	if kind, url := profile(); kind != "site" || url != at {
		t.Fatal("lost its address", kind, url)
	}
	if err = s.EditExclusive(id, ExclusiveEdit{MailSource: "link"}, "platform"); !errors.Is(err, ErrInvalid) {
		t.Fatal("a link without one", err)
	}
	other := at + "inbox"
	exclusiveOK(t, s.EditExclusive(id, ExclusiveEdit{InboxURL: &other}, "platform")) // as an open page of the last version sends it
	if kind, url := profile(); kind != "link" || url != other || shown(id) != "link" {
		t.Fatal(kind, url)
	}
	exclusiveOK(t, s.EditExclusive(id, ExclusiveEdit{MailSource: "manual"}, "platform"))
	if kind, url := profile(); kind != "manual" || url != "" {
		t.Fatal(kind, url)
	}
}

// A website is a channel by its ID. A server that does not know one leaves the
// card to the administrator, and what an administrator changes there keeps it.
func TestWebsiteAsSource(t *testing.T) {
	was := inbox.Websites
	t.Cleanup(func() { inbox.Websites = was })
	inbox.Websites = []inbox.Website{{ID: "sample", Name: "样例站", Method: inbox.Proof, URL: "https://codes.example.test"},
		{ID: "second", Name: "样例二站", Method: inbox.Visit, Rules: mailsite.Site{URL: "https://box.example.test/x"}}}
	f := newShop(t)
	s := f.st
	in := ExclusiveInput{Email: "p@example.test", Password: demoExclusivePassword, TOTPSecret: demoExclusiveSeed, Plan: "plus", MailSource: "sample", InboxURL: "https://left.example.test/"}
	bare := in
	bare.TOTPSecret = " "
	if _, err := s.CreateExclusive(bare, "platform"); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "「样例站」要用两步验证密钥") {
		t.Fatal(err)
	}
	id, err := s.CreateExclusive(in, "platform")
	exclusiveOK(t, err)
	from := func() MailSource {
		t.Helper()
		m, err := s.ExclusiveMailbox(id)
		exclusiveOK(t, err)
		return m
	}
	if m := from(); m.Kind != inbox.Proof || m.URL != "https://codes.example.test" || m.Website.Name != "样例站" || m.Proof == "" || m.Proof != inbox.ProofOf("p@example.test", demoExclusiveSeed) {
		t.Fatal(m.Kind, m.URL)
	}
	profile := func() vault.ExclusiveProfile {
		t.Helper()
		var sealed []byte
		exclusiveOK(t, s.db.QueryRow(`SELECT enc_profile FROM exclusive_accounts WHERE id=?`, id).Scan(&sealed))
		p, err := s.vault.OpenExclusiveProfile(id, "p@example.test", sealed)
		exclusiveOK(t, err)
		return p
	}
	// An older server reads Inbox, and Source only if it knows the name.
	if p := profile(); p.Inbox != "" || p.Source != "sample" || p.SourceURL != "" {
		t.Fatal("not what an older server can put aside", p.Source)
	}
	inbox.Websites = inbox.Websites[1:]
	exclusiveOK(t, s.EditExclusive(id, ExclusiveEdit{Password: "another"}, "platform"))
	if m := from(); m.Kind != inbox.Person || m.Proof != "" || profile().Source != "sample" || profile().Password != "another" {
		t.Fatal("without the website", m.Kind, profile().Source)
	}
	// Chosen from the list, it needs no setting of an older server, and that one
	// must not take the card to the website that is set there.
	exclusiveOK(t, s.EditExclusive(id, ExclusiveEdit{MailSource: "second"}, "platform"))
	if m := from(); m.Kind != inbox.Visit || m.URL != "https://box.example.test/x" || m.Website.Name != "样例二站" || profile().Source != "second" || m.Proof != "" {
		t.Fatal(m.Kind, m.URL)
	}
}

// Cards from before the list only note that they use the one website that an
// administrator had entered. They go on with the list only if it is the same.
func TestCardsOfTheOldWebsite(t *testing.T) {
	was := inbox.Websites
	t.Cleanup(func() { inbox.Websites = was })
	inbox.Websites = []inbox.Website{{ID: "sample", Name: "样例站", Method: inbox.Proof, URL: "https://box.example.test"},
		{ID: "second", Name: "样例二站", Method: inbox.Visit, Rules: mailsite.Site{URL: "https://box.example.test/mail"}}}
	w := newPoolFixture(t)
	w.signsIn(ClientLoginOn)
	s := w.st
	user := exclusiveUser(t, s, "alice")
	laptop := w.laptop(user)
	add := func(name, source string) string {
		t.Helper()
		id, err := s.CreateExclusive(ExclusiveInput{Email: name + "@example.test", Password: demoExclusivePassword, TOTPSecret: demoExclusiveSeed, Plan: "plus", MailSource: source}, "platform")
		exclusiveOK(t, err)
		exclusiveOK(t, s.AssignExclusive(id, user, "platform"))
		return id
	}
	older, chosen := add("older", "visit"), add("chosen", "second") // the first as an open page of the last version sends it
	set := func(url string) {
		t.Helper()
		value := `{"url":"` + url + `","email":"#e","submit":"#s","code":"#c"}`
		if url == "" {
			value = ""
		}
		_, err := s.db.Exec(`INSERT INTO meta(key,value) VALUES('mail_site',?1) ON CONFLICT(key) DO UPDATE SET value=?1`, value)
		exclusiveOK(t, err)
	}
	look := func(id string) (channel string, gone bool) {
		t.Helper()
		snap, err := s.BuildSnapshot("platform", "", func(string) bool { return false })
		exclusiveOK(t, err)
		for _, a := range snap.ExclusiveAccounts {
			if a.ID == id {
				channel, gone = a.MailSource, a.MailGone
			}
		}
		m, err := s.ExclusiveInbox(user, laptop, id)
		exclusiveOK(t, err)
		start, err := s.StartDeviceLogin(user, laptop, id)
		exclusiveOK(t, err)
		if got := m.Website.ID; got != start.Mail.Website.ID || m.Kind != start.Mail.Kind || got != channel && channel != inbox.Person {
			t.Fatal("not the same everywhere", channel, got, start.Mail.Website.ID)
		}
		email, password, secret, err := s.MailVisit(user, laptop, id, "", true, true)
		if allowed := channel != inbox.Person; allowed != (err == nil) || allowed != (email+password+secret != "") {
			t.Fatal("what the card has", channel, err)
		}
		return channel, gone
	}
	for url, same := range map[string]bool{
		"https://box.example.test/mail": true, "https://BOX.example.test:443/mail": true, "https://box.example.test/mail?a=1": true,
		"": false, "https://box.example.test/": false, "https://box.example.test/mail/": false, "https://box.example.test/Mail": false, "https://box.example.test:8443/mail": false,
		"https://box.example.test.other.example.test/mail": false, "https://other.example.test/mail": false, "http://box.example.test/mail": false,
	} {
		set(url)
		want := inbox.Person
		if same {
			want = "second"
		}
		if channel, gone := look(older); channel != want || gone == same {
			t.Errorf("%q: %s %t", url, channel, gone)
		}
		if channel, gone := look(chosen); channel != "second" || gone {
			t.Errorf("%q: chosen from the list, %s %t", url, channel, gone)
		}
	}
	// What an older server needs is as it was, also after another change.
	exclusiveOK(t, s.EditExclusive(older, ExclusiveEdit{Password: "another"}, "platform"))
	for id, want := range map[string]string{older: "visit", chosen: "second"} {
		var sealed []byte
		var email string
		exclusiveOK(t, s.db.QueryRow(`SELECT email,enc_profile FROM exclusive_accounts WHERE id=?`, id).Scan(&email, &sealed))
		if p, err := s.vault.OpenExclusiveProfile(id, email, sealed); err != nil || p.Source != want || p.Inbox != "" {
			t.Fatal(p.Source, err)
		}
	}
}

// Somebody saw a customer who could not sign in, and asks for another account.
// Meanwhile the customer has signed in.
func TestReissueOfAnUnusedCard(t *testing.T) {
	for _, late := range []bool{false, true} {
		w := newShop(t)
		w.signsIn(ClientLoginOn)
		user := w.user("alice", "")
		laptop := w.laptop(user)
		w.unseen("one", "plus")
		w.fund(user, 2800, 0)
		o := w.buy(user, w.plus(2800), "")
		exclusiveOK(t, w.st.NoteMailWait(o.CardID, "Desk"))
		if m, err := w.st.MailsMissed(); err != nil || len(m) != 1 || m[0].OrderID != o.ID {
			t.Fatal(m, err)
		}
		if late {
			w.signIn(user, laptop, o.CardID, "a")
		}
		box, err := w.st.ExclusiveInbox(user, laptop, o.CardID)
		exclusiveOK(t, err)
		if (box.Order == "") != late {
			t.Fatal(late, box.Order)
		}
		err = w.st.ReissueUnused(o.ID, o.CardID, "", "platform")
		if late {
			wantCode(t, err, "signed_in")
			if now := w.order(o.ID); now.Status != OrderActive || now.CardID != o.CardID {
				t.Fatalf("%+v", now)
			}
			continue
		}
		exclusiveOK(t, err)
		if w.order(o.ID).CardID == o.CardID {
			t.Fatal("nothing happened")
		}
	}
}
