package store

import (
	"errors"
	"testing"
	"time"
)

// pauseWorld is a sold card with the server's own login, five days on.
type pauseWorld struct {
	*shopFixture
	owner, laptop, card string
	sold                Order
}

func newPauseWorld(t *testing.T, mode string, signedIn bool) *pauseWorld {
	w := &pauseWorld{shopFixture: newShop(t)}
	w.owner = w.user("alice", "")
	w.laptop = w.shopFixture.laptop(w.owner)
	w.card = w.readyCard("one", "plus").ID
	w.fund(w.owner, 2800, 0)
	w.sold = w.buy(w.owner, w.plus(2800), "")
	if w.sold.CardID != w.card {
		t.Fatal("not delivered")
	}
	if signedIn {
		w.signsIn(ClientLoginOn)
		w.signIn(w.owner, w.laptop, w.card, "a")
	}
	w.signsIn(mode)
	w.now = w.now.Add(5 * day)
	w.renewTokens()
	return w
}

func (w *pauseWorld) read() ExclusiveCard { return loadExclusiveTest(w.t, w.st, w.card) }

// own is the sign-in of a computer, as the server reads it before it asks OpenAI.
func (w *pauseWorld) own(device string) OwnLogin {
	w.t.Helper()
	logins, err := w.st.OwnLogins(w.card)
	exclusiveOK(w.t, err)
	for _, l := range logins {
		if l.DeviceID == device {
			return l
		}
	}
	w.t.Fatal("no login")
	return OwnLogin{}
}

// resell finds the card at fault, refunds the order, puts the card back into stock and sells it again.
func (w *pauseWorld) resell(to string) Order {
	w.t.Helper()
	if stands, err := w.st.ConfirmFault(w.own(w.laptop), "plan"); err != nil || !stands {
		w.t.Fatal(stands, err)
	}
	_, err := w.st.RefundOrder(w.sold.ID, "", "platform")
	exclusiveOK(w.t, err)
	w.now = w.now.Add(time.Minute)
	exclusiveOK(w.t, w.st.EditExclusive(w.card, ExclusiveEdit{Password: "a new password"}, "platform"))
	w.fund(to, 2800, 0)
	o := w.buy(to, w.plus(2800), "")
	if o.CardID != w.card {
		w.t.Fatal("another card", o.CardID)
	}
	return o
}

func (w *pauseWorld) untouched(o Order) {
	w.t.Helper()
	a, got := w.read(), w.order(o.ID)
	if a.Fault != "" || a.Status != "assigned" || a.QuotaError != "" || got.Status != OrderActive || got.ends != o.ends || got.paused != 0 {
		w.t.Fatalf("%s %q %q, %+v", a.Status, a.Fault, a.QuotaError, got)
	}
}

func TestServerFindsAnotherPlan(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		signedIn   bool
	}{{"signed in", ClientLoginOn, true}, {"may sign in", ClientLoginOn, false}, {"signed in before the switch went off", ClientLoginOff, true}} {
		for _, plan := range []string{"pro", "free"} {
			t.Run(tc.name+" "+plan, func(t *testing.T) {
				w := newPauseWorld(t, tc.mode, tc.signedIn)
				if w.activeGrant(w.laptop) == nil {
					t.Fatal("not in use")
				}
				at := w.unix(0)
				_, err := w.st.SaveExclusiveQuota(w.read(), plan, QuotaSnapshot{}, "", false)
				exclusiveOK(t, err)
				if a, o := w.read(), w.order(w.sold.ID); a.Status != "fault" || a.Fault != "plan" || a.FaultAt != FormatTime(at) || o.Status != OrderAftersale || o.paused != at || w.activeGrant(w.laptop) != nil {
					t.Fatalf("%s %q, %+v", a.Status, a.Fault, o)
				}
				w.now = w.now.Add(day)
				_, err = w.st.SaveExclusiveQuota(w.read(), plan, QuotaSnapshot{}, "", false)
				if !errors.Is(err, ErrGenerationConflict) || w.read().FaultAt != FormatTime(at) || w.order(w.sold.ID).paused != at {
					t.Fatal("written twice", err)
				}
				if q, err := w.st.RefundQuote(w.sold.ID); err != nil || q.Cash != 2300 {
					t.Fatalf("23 days are left: %+v, %v", q, err)
				}
			})
		}
	}
	t.Run("switch off", func(t *testing.T) {
		w := newPauseWorld(t, ClientLoginOff, false)
		_, err := w.st.SaveExclusiveQuota(w.read(), "pro", QuotaSnapshot{}, "", false)
		exclusiveOK(t, err)
		if a, o := w.read(), w.order(w.sold.ID); a.Status != "needs_relogin" || a.Fault != "" || o.Status != OrderAftersale || o.paused != w.unix(0) {
			t.Fatalf("%s %q, %+v", a.Status, a.Fault, o)
		}
		w.relogin(w.card)
		if o := w.order(w.sold.ID); o.Status != OrderActive || o.ends != w.sold.ends {
			t.Fatalf("%+v", o)
		}
	})
	// Only the server's login is gone. OpenAI said nothing about the plan.
	t.Run("no plan in the answer", func(t *testing.T) {
		for _, mode := range []string{ClientLoginOn, ClientLoginOff} {
			w := newPauseWorld(t, mode, true)
			_, err := w.st.SaveExclusiveQuota(w.read(), "", QuotaSnapshot{}, "授权已失效，请重新授权", true)
			exclusiveOK(t, err)
			if a, o := w.read(), w.order(w.sold.ID); a.Status != "assigned" || a.Fault != "" || o.Status != OrderActive || o.ends != w.sold.ends || w.activeGrant(w.laptop) == nil {
				t.Fatalf("%s %q, %+v", a.Status, a.Fault, o)
			}
		}
	})
	// A renewal does not change what was sold. The reading after it decides.
	t.Run("renewed with another plan", func(t *testing.T) {
		for mode, want := range map[string]string{ClientLoginOn: "plus", ClientLoginOff: "pro"} {
			w := newPauseWorld(t, mode, false)
			a := w.read()
			in := w.login(w.card, "server", 1)
			in.Bundle.ChatGPTAccountID = a.AccountID
			exclusiveOK(t, w.st.SaveExclusiveLogin(w.card, a.Generation, AccountUpsertInput{Email: a.Email, ChatGPTAccountID: a.AccountID, ChatGPTUserID: a.UserID, PlanType: "pro", ATExpiresAt: w.unix(day), Bundle: in.Bundle, SourceKind: "refresh", Actor: "scheduler"}))
			if got := w.read(); got.PlanType != want || got.Generation != a.Generation+1 {
				t.Fatalf("switch %s: %s", mode, got.PlanType)
			}
		}
	})
}

// The sweep that ends sign-ins has not run in any of these cases.
func TestOnlyALoginInServiceStartsTheClock(t *testing.T) {
	for name, leave := range map[string]func(*testing.T, *pauseWorld){
		"signed out": func(t *testing.T, w *pauseWorld) { exclusiveOK(t, w.st.LogoutDevice(w.laptop)) },
		"revoked": func(t *testing.T, w *pauseWorld) {
			_, err := w.st.RevokeDevice(w.laptop, "", "test", "platform")
			exclusiveOK(t, err)
		},
		"suspended": func(t *testing.T, w *pauseWorld) {
			exclusiveOK(t, w.st.UpdateTenant(w.owner, TenantInput{Name: "alice", Username: "alice", MaxDevices: 5, Status: "suspended"}, "platform"))
		},
	} {
		for _, mode := range []string{ClientLoginOn, ClientLoginOff} {
			t.Run(name+" "+mode, func(t *testing.T) {
				w := newPauseWorld(t, mode, true)
				w.breakCard(w.card) // the server's login cannot deliver it either
				stands, err := w.st.ConfirmFault(w.own(w.laptop), "plan")
				if err != nil || !stands {
					t.Fatal(stands, err)
				}
				stopped := w.unix(0)
				leave(t, w)
				if state, _, _ := w.loginRow(w.card, w.laptop); state != "active" {
					t.Fatal("already swept", state)
				}
				w.now = w.now.Add(2 * day)
				exclusiveOK(t, w.st.EditExclusive(w.card, ExclusiveEdit{}, "platform"))
				if a, o := w.read(), w.order(w.sold.ID); a.Fault != "" || o.Status != OrderAftersale || o.paused != stopped || a.endsUnix != stockEndsAt {
					t.Fatalf("%q, %+v", a.Fault, o)
				}
			})
		}
	}
	t.Run("another computer goes on", func(t *testing.T) {
		w := newPauseWorld(t, ClientLoginOn, true)
		w.breakCard(w.card)
		second := w.shopFixture.laptop(w.owner)
		w.signIn(w.owner, second, w.card, "b")
		_, err := w.st.ConfirmFault(w.own(second), "plan")
		exclusiveOK(t, err)
		exclusiveOK(t, w.st.LogoutDevice(w.laptop))
		w.now = w.now.Add(2 * day)
		exclusiveOK(t, w.st.EditExclusive(w.card, ExclusiveEdit{}, "platform"))
		if o := w.order(w.sold.ID); o.Status != OrderActive || o.ends != w.unix(23*day) {
			t.Fatalf("%+v", o)
		}
	})
	// The same leftover must not keep the clock running when nothing is left.
	t.Run("the server's login ends last", func(t *testing.T) {
		w := newPauseWorld(t, ClientLoginOff, true)
		exclusiveOK(t, w.st.LogoutDevice(w.laptop))
		w.breakCard(w.card)
		if o := w.order(w.sold.ID); o.Status != OrderAftersale || o.paused != w.unix(0) {
			t.Fatalf("%+v", o)
		}
	})
}

// OpenAI's answer about a login can take longer than the login lasts.
func TestLateVerdictLeavesTheNextOrderAlone(t *testing.T) {
	for _, same := range []bool{true, false} {
		w := newPauseWorld(t, ClientLoginOn, true)
		asked, card := w.own(w.laptop), w.read()
		to := w.owner
		if !same {
			to = w.user("bob", "")
		}
		o := w.resell(to)
		stands, err := w.st.ConfirmFault(asked, "plan")
		if err != nil || stands {
			t.Fatal("still believed", stands, err)
		}
		w.untouched(o)
		// The server's own login goes on with the card, so its number is the same.
		if _, err = w.st.SaveExclusiveQuota(card, "free", QuotaSnapshot{}, "", false); !errors.Is(err, ErrConflict) {
			t.Fatal(err)
		}
		w.untouched(o)
		_, err = w.st.SaveExclusiveQuota(w.read(), "free", QuotaSnapshot{}, "", false)
		exclusiveOK(t, err)
		if w.read().Fault != "plan" || w.order(o.ID).Status != OrderAftersale {
			t.Fatal("a new answer counts")
		}
	}
	for name, end := range map[string]func(*pauseWorld) error{
		"signed out": func(w *pauseWorld) error { return w.st.LogoutDevice(w.laptop) },
		"lost":       func(w *pauseWorld) error { return w.st.LoseDeviceLogin(w.owner, w.laptop, w.card, 1) },
		"ended":      func(w *pauseWorld) error { return w.st.EndDeviceLogin(w.card, w.own(w.laptop).ID, "platform") },
	} {
		w := newPauseWorld(t, ClientLoginOn, true)
		asked := w.own(w.laptop)
		exclusiveOK(t, end(w))
		if stands, err := w.st.ConfirmFault(asked, "plan"); err != nil || stands {
			t.Fatal(name, stands, err)
		}
		w.untouched(w.sold)
	}
}
