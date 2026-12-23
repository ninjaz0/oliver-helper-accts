package scheduler

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// planToken is an access token that names a subscription.
func planToken(card, plan string, exp int64) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"RS256"}`)) + "." + enc(fmt.Appendf(nil, `{"exp":%d,"email":"one@example.test","https://api.openai.com/auth":{"chatgpt_account_id":%q,"chatgpt_user_id":%q,"chatgpt_plan_type":%q}}`, exp, card, card, plan)) + ".sig"
}

// planWorld is one sold card, whose login the server has.
func planWorld(t *testing.T, mode string) (f *healthFixture, owner, computer, card string) {
	t.Helper()
	f = newHealthFixture(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	owner = f.tenant(nil)
	must(f.st.UpdateTenant(owner, store.TenantInput{Name: "owner", MaxDevices: 2, UserKind: store.UserKindExclusive}, "platform"))
	computer, _ = f.device(owner)
	must(f.st.SetDeviceFeatures(owner, computer, true))
	card, err := f.st.CreateExclusive(store.ExclusiveInput{Email: "one@example.test", Password: "fake-password", TOTPSecret: "JBSWY3DPEHPK3PXP", ValidDays: 28}, "platform")
	must(err)
	must(f.st.SaveExclusiveLogin(card, 0, store.AccountUpsertInput{Email: "one@example.test", PlanType: "plus", ChatGPTAccountID: card, ChatGPTUserID: card, ATExpiresAt: f.clock().Add(5 * time.Hour).Unix(),
		Bundle: vault.TokenBundle{AccessToken: "at", RefreshToken: "rt", ChatGPTAccountID: card}, SourceKind: "login", Actor: "platform"}))
	must(f.st.AssignExclusive(card, owner, "platform"))
	must(f.st.SetClientLogin(mode, "platform"))
	return f, owner, computer, card
}

func usageOf(plan string) http.HandlerFunc {
	return jsonStatus(200, fmt.Sprintf(`{"plan_type":%q,"rate_limit":{"primary_window":{"limit_window_seconds":18000,"used_percent":1},"secondary_window":{"limit_window_seconds":604800,"used_percent":1}}}`, plan))
}

func TestServerTakesAnotherPlanAtItsWord(t *testing.T) {
	for _, mode := range []string{store.ClientLoginOn, store.ClientLoginOff} {
		status, fault := "fault", "plan"
		if mode == store.ClientLoginOff {
			status, fault = "needs_relogin", ""
		}
		for _, plan := range []string{"free", "pro"} {
			t.Run(mode+" usage "+plan, func(t *testing.T) {
				f, _, _, card := planWorld(t, mode)
				f.set(usageOf(plan), nil, nil)
				a, err := f.coord.CheckExclusive(t.Context(), card)
				if err != nil || a.Status != status || a.Fault != fault {
					t.Fatal(a.Status, a.Fault, err)
				}
			})
		}
		t.Run(mode+" renewal", func(t *testing.T) {
			f, _, _, card := planWorld(t, mode)
			f.advance(5*time.Hour - time.Minute)
			f.set(usageOf("plus"), nil, func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"access_token":%q,"refresh_token":"rt-2","expires_in":21600}`, planToken(card, "free", f.clock().Add(6*time.Hour).Unix()))
			})
			a, err := f.coord.CheckExclusive(t.Context(), card)
			if err != nil || a.Status != status || a.Fault != fault {
				t.Fatal(a.Status, a.Fault, err)
			}
		})
	}
	t.Run("renewed with the other plan", func(t *testing.T) {
		for mode, status := range map[string]string{store.ClientLoginOn: "fault", store.ClientLoginOff: "needs_relogin"} {
			f, _, _, card := planWorld(t, mode)
			f.advance(5*time.Hour - time.Minute)
			// The renewal says enough. Nothing is asked after it.
			f.set(jsonStatus(503, `{}`), nil, func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"access_token":%q,"refresh_token":"rt-2","expires_in":21600}`, planToken(card, "pro", f.clock().Add(6*time.Hour).Unix()))
			})
			a, err := f.coord.CheckExclusive(t.Context(), card)
			if err != nil || a.Status != status || a.PlanType != "plus" || a.Generation != 2 {
				t.Fatal(mode, a.Status, a.Fault, a.PlanType, a.Generation, err)
			}
		}
	})
	for name, answer := range map[string]http.HandlerFunc{
		"no plan":            jsonStatus(200, `{"rate_limit":{"primary_window":{"limit_window_seconds":18000,"used_percent":1},"secondary_window":{"limit_window_seconds":604800,"used_percent":1}}}`),
		"login not accepted": jsonStatus(401, `{}`),
	} {
		t.Run(name, func(t *testing.T) {
			f, _, _, card := planWorld(t, store.ClientLoginOn)
			f.set(answer, nil, jsonStatus(400, `{"error":"invalid_grant"}`))
			if a, err := f.coord.CheckExclusive(t.Context(), card); err != nil || a.Status != "assigned" || a.Fault != "" {
				t.Fatal(a.Status, a.Fault, err)
			}
		})
	}
}

// The computer signs out while OpenAI is still answering.
func TestVerdictForALoginThatEnded(t *testing.T) {
	for _, leaves := range []bool{true, false} {
		f, owner, computer, card := planWorld(t, store.ClientLoginOn)
		start, err := f.st.StartDeviceLogin(owner, computer, card)
		if err != nil {
			t.Fatal(err)
		}
		if err = f.st.SaveDeviceLogin(owner, computer, card, start.Flow, store.DeviceLoginInput{Version: 1, Email: "one@example.test", AccountID: card, UserID: card, PlanType: "plus",
			ATExpiresAt: f.clock().Add(day).Unix(), Bundle: vault.TokenBundle{AccessToken: "own-at", RefreshToken: "own-rt", ChatGPTAccountID: card}}); err != nil {
			t.Fatal(err)
		}
		f.set(func(w http.ResponseWriter, r *http.Request) {
			if leaves {
				if err := f.st.LogoutDevice(computer); err != nil {
					t.Error(err)
				}
			}
			usageOf("free")(w, r)
		}, nil, nil)
		if err = f.coord.VerifyOwnPlan(t.Context(), card, computer); err != nil {
			t.Fatal(err)
		}
		a, err := f.st.Exclusive(card)
		if err != nil || (a.Fault == "") != leaves || leaves && a.QuotaError != "" {
			t.Fatal(leaves, a.Status, a.Fault, a.QuotaError, err)
		}
	}
}

// The administrator had entered the wrong plan. A computer that signed in
// before the correction still has the old one with its login.
func TestCorrectedPlanIsWhatCounts(t *testing.T) {
	for plan, want := range map[string]string{"pro": "", "plus": "plan", "free": "plan"} {
		f, owner, computer, card := planWorld(t, store.ClientLoginOn)
		start, err := f.st.StartDeviceLogin(owner, computer, card)
		if err != nil {
			t.Fatal(err)
		}
		if err = f.st.SaveDeviceLogin(owner, computer, card, start.Flow, store.DeviceLoginInput{Version: 1, Email: "one@example.test", AccountID: card, UserID: card, PlanType: "plus",
			ATExpiresAt: f.clock().Add(day).Unix(), Bundle: vault.TokenBundle{AccessToken: "own-at", RefreshToken: "own-rt", ChatGPTAccountID: card}}); err != nil {
			t.Fatal(err)
		}
		f.set(usageOf("pro"), nil, nil)
		if a, err := f.coord.InspectExclusive(t.Context(), card); err != nil || a.Fault != "plan" {
			t.Fatal("sold as plus, but it is pro", a.Fault, err)
		}
		if err = f.st.EditExclusive(card, store.ExclusiveEdit{Plan: "pro"}, "platform"); err != nil {
			t.Fatal(err)
		}
		f.advance(time.Minute)
		f.set(usageOf(plan), nil, nil)
		a, err := f.coord.InspectExclusive(t.Context(), card)
		if err != nil || a.PlanType != "pro" || a.Fault != want {
			t.Fatalf("OpenAI says %s: %s %q %v", plan, a.PlanType, a.Fault, err)
		}
		// Pro has no 5-hour limit, so its reading is complete with one window.
		if want == "" && (a.Status != "assigned" || a.QuotaError != "" || len(a.Quota) != 1) {
			t.Fatal(a.Status, a.QuotaError, a.Quota)
		}
	}
}

// The administrator renews the login of a computer that is away.
func TestRenewalForAComputerNamesThePlan(t *testing.T) {
	for plan, fault := range map[string]string{"plus": "", "": "", "pro": "plan", "free": "plan"} {
		f, owner, computer, card := planWorld(t, store.ClientLoginOn)
		start, err := f.st.StartDeviceLogin(owner, computer, card)
		if err != nil {
			t.Fatal(err)
		}
		if err = f.st.SaveDeviceLogin(owner, computer, card, start.Flow, store.DeviceLoginInput{Version: 1, Email: "one@example.test", AccountID: card, UserID: card, PlanType: "plus",
			ATExpiresAt: f.clock().Add(time.Hour).Unix(), Bundle: vault.TokenBundle{AccessToken: "own-at", RefreshToken: "own-rt", ChatGPTAccountID: card}}); err != nil {
			t.Fatal(err)
		}
		f.advance(2 * time.Hour)
		f.set(nil, nil, func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"access_token":%q,"refresh_token":"own-rt-2","expires_in":21600}`, planToken(card, plan, f.clock().Add(6*time.Hour).Unix()))
		})
		own, err := f.st.OwnLogins(card)
		if err != nil || len(own) != 1 {
			t.Fatal(own, err)
		}
		if err = f.coord.RenewOwnLogin(t.Context(), card, own[0].ID, "platform"); err != nil {
			t.Fatal(plan, err)
		}
		a, err := f.st.Exclusive(card)
		if err != nil || a.Fault != fault {
			t.Fatalf("%q: %s %q %v", plan, a.Status, a.Fault, err)
		}
		if own, err = f.st.OwnLogins(card); err != nil || len(own) != 1 || own[0].Version != 2 || own[0].Bundle.RefreshToken != "own-rt-2" {
			t.Fatal("the new login is lost", err)
		}
	}
}

const day = 24 * time.Hour

// A card is given to somebody while the server reads it. That reading is void,
// but nothing failed, and the next one counts.
func TestReadingDuringDelivery(t *testing.T) {
	for _, manual := range []bool{false, true} {
		f := newHealthFixture(t)
		owner := f.tenant(nil)
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		must(f.st.UpdateTenant(owner, store.TenantInput{Name: "owner", MaxDevices: 2, UserKind: store.UserKindExclusive}, "platform"))
		card, err := f.st.CreateExclusive(store.ExclusiveInput{Email: "one@example.test", Password: "fake-password", TOTPSecret: "JBSWY3DPEHPK3PXP", ValidDays: 28}, "platform")
		must(err)
		must(f.st.SaveExclusiveLogin(card, 0, store.AccountUpsertInput{Email: "one@example.test", PlanType: "plus", ChatGPTAccountID: card, ChatGPTUserID: card, ATExpiresAt: f.clock().Add(5 * time.Hour).Unix(),
			Bundle: vault.TokenBundle{AccessToken: "at", RefreshToken: "rt", ChatGPTAccountID: card}, SourceKind: "login", Actor: "platform"}))
		reads := 0
		f.set(func(w http.ResponseWriter, r *http.Request) {
			if reads++; reads == 1 {
				must(f.st.AssignExclusive(card, owner, "platform"))
			}
			usageOf("plus")(w, r)
		}, nil, nil)
		if manual {
			if _, err := f.coord.CheckExclusive(t.Context(), card); !errors.Is(err, store.ErrConflict) {
				t.Fatal(err)
			}
		} else {
			f.coord.runExclusivePass(t.Context())
		}
		a, err := f.st.Exclusive(card)
		if err != nil || a.QuotaUpdatedAt != "" || a.Status != "assigned" || a.QuotaError != "" || !f.coord.canAttempt(card) {
			t.Fatal(manual, a.QuotaUpdatedAt, a.Status, a.QuotaError, err)
		}
		f.coord.runExclusivePass(t.Context())
		if a, err = f.st.Exclusive(card); err != nil || a.QuotaUpdatedAt == "" || reads != 2 {
			t.Fatal(manual, a.QuotaUpdatedAt, reads, err)
		}
	}
}
