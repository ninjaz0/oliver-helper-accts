package store

import (
	"errors"
	"fmt"
	"slices"
	"strings"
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

func (w *pauseWorld) status(status string) error {
	return w.st.UpdateTenant(w.owner, TenantInput{Name: "alice", Username: "alice", MaxDevices: 5, Status: status}, "platform")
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
	// A renewal does not change what was sold. A card in stock follows it.
	t.Run("renewed with another plan", func(t *testing.T) {
		for _, tc := range []struct {
			mode, want string
			stock      bool
		}{{ClientLoginOn, "plus", false}, {ClientLoginOff, "plus", false}, {ClientLoginOn, "pro", true}, {ClientLoginOff, "pro", true}} {
			mode, want := tc.mode, tc.want
			w := newPauseWorld(t, mode, false)
			if tc.stock {
				w.card = w.readyCard("two", "plus").ID
			}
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
			exclusiveOK(t, w.status("suspended"))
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

// Whatever the order of events, the clock runs again exactly when the card can
// be used, and never while a computer cannot get it.
func TestClockFollowsTheCard(t *testing.T) {
	steps := map[string]func(*pauseWorld) error{
		"suspend": func(w *pauseWorld) error { return w.status("suspended") },
		"restore": func(w *pauseWorld) error { return w.status("active") },
		"correct": func(w *pauseWorld) error { return w.st.EditExclusive(w.card, ExclusiveEdit{}, "platform") },
		"sweep":   func(w *pauseWorld) error { _, err := w.st.EndDeviceLogins(); return err },
	}
	var orders [][]string
	var arrange func(done, left []string)
	arrange = func(done, left []string) {
		if len(left) == 0 {
			if slices.Index(done, "suspend") < slices.Index(done, "restore") {
				orders = append(orders, done)
			}
			return
		}
		for i := range left {
			arrange(append(slices.Clone(done), left[i]), slices.Delete(slices.Clone(left), i, i+1))
		}
	}
	arrange(nil, []string{"suspend", "restore", "correct", "sweep"})
	for _, login := range []string{"computer", "server", "both"} {
		for _, mode := range []string{ClientLoginOn, ClientLoginOff} {
			for _, order := range orders {
				t.Run(fmt.Sprint(login, " ", mode, " ", strings.Join(order, " ")), func(t *testing.T) {
					w := newPauseWorld(t, mode, true)
					_, err := w.st.ConfirmFault(w.own(w.laptop), "plan")
					exclusiveOK(t, err)
					switch login { // what is left to deliver it with
					case "computer":
						_, err = w.st.db.Exec(`UPDATE exclusive_accounts SET needs_relogin=1`)
					case "server":
						err = w.st.LoseDeviceLogin(w.owner, w.laptop, w.card, 1)
					}
					exclusiveOK(t, err)
					stopped := w.unix(0)
					var resumed int64
					suspended, corrected, own := false, false, login != "server"
					for _, step := range order {
						w.now = w.now.Add(time.Minute)
						exclusiveOK(t, steps[step](w))
						switch step {
						case "suspend":
							suspended = true
						case "restore":
							suspended = false
						case "correct":
							corrected = true
						case "sweep":
							own = own && !suspended
						}
						if resumed == 0 && corrected && !suspended && (own || login != "computer") {
							resumed = w.unix(0)
						}
						o, used := w.order(w.sold.ID), w.activeGrant(w.laptop) != nil
						if resumed == 0 && (o.Status != OrderAftersale || o.paused != stopped || used) {
							t.Fatalf("after %s: runs too early, in use %v, %+v", step, used, o)
						}
						if resumed > 0 && (o.Status != OrderActive || o.ends != resumed+int64(23*day/time.Second)) {
							t.Fatalf("after %s: stands still, in use %v, %+v", step, used, o)
						}
					}
				})
			}
		}
	}
}

// OpenAI's answers that come after the administrator changed the card, or after
// it was sold again, say nothing about the card of today.
func TestAnswerAboutTheCardOfBefore(t *testing.T) {
	good := QuotaSnapshot{HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, PrimaryUsedPercent: 50, HasSecondaryWindow: true, SecondaryWindowSeconds: 604800}
	for name, late := range map[string]func(*Store, ExclusiveCard) error{
		"not accepted": func(s *Store, a ExclusiveCard) error {
			_, err := s.SaveExclusiveQuota(a, "", QuotaSnapshot{}, "授权已失效，请重新授权", true)
			return err
		},
		"no answer": func(s *Store, a ExclusiveCard) error {
			_, err := s.SaveExclusiveQuota(a, "", QuotaSnapshot{}, "额度暂时读取失败，请稍后重试", false)
			return err
		},
		"a reading": func(s *Store, a ExclusiveCard) error {
			_, err := s.SaveExclusiveQuota(a, "plus", good, "", false)
			return err
		},
	} {
		for _, mode := range []string{ClientLoginOn, ClientLoginOff} {
			w := newPauseWorld(t, mode, true)
			card := w.read()
			o := w.resell(w.user("bob", ""))
			before := w.read()
			if err := late(w.st, card); !errors.Is(err, ErrConflict) {
				t.Fatal(name, mode, err)
			}
			if a, got := w.read(), w.order(o.ID); a.ServerLogin != "active" || a.QuotaError != before.QuotaError || a.QuotaUpdatedAt != before.QuotaUpdatedAt || got.Status != OrderActive || got.ends != o.ends {
				t.Fatalf("%s: %+v, %+v", name, a, got)
			}
		}
	}
	// The plan was entered wrongly and is corrected while the server asks.
	w := newPauseWorld(t, ClientLoginOn, true)
	card, own := w.read(), w.own(w.laptop)
	_, err := w.st.ConfirmFault(own, "plan")
	exclusiveOK(t, err)
	exclusiveOK(t, w.st.EditExclusive(w.card, ExclusiveEdit{Plan: "pro"}, "platform"))
	if stands, err := w.st.ConfirmFault(own, "plan"); err != nil || stands {
		t.Fatal("not plus, as everybody knows", stands, err)
	}
	if _, err = w.st.SaveExclusiveQuota(card, "pro", QuotaSnapshot{}, "", false); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if a, o := w.read(), w.order(w.sold.ID); a.PlanType != "pro" || a.Fault != "" || a.ServerLogin != "active" || o.Status != OrderActive {
		t.Fatalf("%+v, %+v", a, o)
	}
}

func TestOwnQuotaBelongsToCurrentHolder(t *testing.T) {
	q := QuotaSnapshot{HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, PrimaryUsedPercent: 50, HasSecondaryWindow: true, SecondaryWindowSeconds: 604800}
	for name, change := range map[string]func(*pauseWorld) error{
		"resold":     func(w *pauseWorld) error { w.resell(w.user("bob", "")); return nil },
		"same buyer": func(w *pauseWorld) error { w.resell(w.owner); return nil },
		"suspended":  func(w *pauseWorld) error { return w.status("suspended") },
		"signed out": func(w *pauseWorld) error { return w.st.LogoutDevice(w.laptop) },
		"lost":       func(w *pauseWorld) error { return w.st.LoseDeviceLogin(w.owner, w.laptop, w.card, 1) },
		"corrected": func(w *pauseWorld) error {
			_, err := w.st.ConfirmFault(w.own(w.laptop), "plan")
			exclusiveOK(w.t, err)
			return w.st.EditExclusive(w.card, ExclusiveEdit{Plan: "pro"}, "platform")
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newPauseWorld(t, ClientLoginOn, true)
			l := w.own(w.laptop)
			exclusiveOK(t, w.st.SaveOwnQuota(l, q, ""))
			if a := w.read(); !a.hasSample || a.readMs != w.now.UnixMilli() {
				t.Fatal("missing current sample")
			}
			exclusiveOK(t, change(w))
			before := w.read()
			w.now = w.now.Add(time.Second)
			for _, problem := range []string{"", "failed"} {
				exclusiveOK(t, w.st.SaveOwnQuota(l, q, problem))
				if a := w.read(); a.hasSample != before.hasSample || a.AutoCandidate != before.AutoCandidate || a.QuotaError != before.QuotaError || a.readMs != before.readMs || a.dueAt != before.dueAt || a.checkedAt != before.checkedAt {
					t.Fatal("stale reading changed quota state")
				}
			}
		})
	}
}

func TestQuotaCannotCrossDelivery(t *testing.T) {
	for _, delivery := range []string{"assigned", "sold", "same buyer same second"} {
		t.Run(delivery, func(t *testing.T) {
			f := newShop(t)
			u := f.user("alice", "")
			card := f.readyCard("stock", "plus")
			f.now = f.now.Add(time.Minute)
			if delivery == "assigned" {
				exclusiveOK(t, f.st.AssignExclusive(card.ID, exclusiveUser(t, f.st, "manual"), "platform"))
			} else {
				f.fund(u, 2800, 0)
				p := f.plus(2800)
				o := f.buy(u, p, "")
				if delivery == "same buyer same second" {
					card = loadExclusiveTest(t, f.st, card.ID)
					f.signsIn(ClientLoginOn)
					d := f.laptop(u)
					f.signIn(u, d, card.ID, "one")
					_, err := f.refuse(u, d, card.ID, "blocked")
					exclusiveOK(t, err)
					_, err = f.st.RefundOrder(o.ID, "", "platform")
					exclusiveOK(t, err)
					exclusiveOK(t, f.st.EditExclusive(card.ID, ExclusiveEdit{Password: "changed"}, "platform"))
					o = f.buy(u, p, "")
				}
				if o.CardID != card.ID || o.Status != OrderActive {
					t.Fatal("missing sale")
				}
			}
			_, err := f.st.SaveExclusiveQuota(card, "", QuotaSnapshot{}, "old error", false)
			if !errors.Is(err, ErrConflict) || loadExclusiveTest(t, f.st, card.ID).QuotaError != "" {
				t.Fatal("reading crossed delivery", err)
			}
		})
	}
}

func TestSuspensionDoesNotResolveAftersale(t *testing.T) {
	for _, mode := range []string{ClientLoginOff, ClientLoginOn} {
		t.Run(mode, func(t *testing.T) {
			w := newPauseWorld(t, mode, true)
			exclusiveOK(t, w.status("suspended"))
			w.now = w.now.Add(time.Minute)
			if o := w.order(w.sold.ID); o.Status != OrderActive || o.ends != w.sold.ends || o.paused != 0 {
				t.Fatal("suspension changed the running clock")
			}
			stopped := w.unix(0)
			_, err := w.st.SaveExclusiveQuota(w.read(), "free", QuotaSnapshot{}, "", false)
			exclusiveOK(t, err)
			w.now = w.now.Add(time.Minute)
			exclusiveOK(t, w.status("active"))
			if o := w.order(w.sold.ID); o.Status != OrderAftersale || o.paused != stopped || w.read().Fault != "plan" {
				t.Fatal("reactivation alone resolved a confirmed plan mismatch", o.Status, w.read().Fault)
			}
			exclusiveOK(t, w.status("suspended"))
			exclusiveOK(t, w.st.EditExclusive(w.card, ExclusiveEdit{}, "platform"))
			if o := w.order(w.sold.ID); o.Status != OrderAftersale || o.paused != stopped {
				t.Fatal("resumed while suspended")
			}
			w.now = w.now.Add(time.Minute)
			exclusiveOK(t, w.status("active"))
			if o := w.order(w.sold.ID); o.Status != OrderActive || o.ends != w.sold.ends+w.unix(0)-stopped {
				t.Fatal("wrong remaining time", o)
			}
		})
	}
}
