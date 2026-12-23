package scheduler

import (
	"encoding/base64"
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
		f, _, _, card := planWorld(t, store.ClientLoginOn)
		f.advance(5*time.Hour - time.Minute)
		f.set(usageOf("pro"), nil, func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"access_token":%q,"refresh_token":"rt-2","expires_in":21600}`, planToken(card, "pro", f.clock().Add(6*time.Hour).Unix()))
		})
		a, err := f.coord.CheckExclusive(t.Context(), card)
		if err != nil || a.Fault != "plan" || a.PlanType != "plus" || a.Generation != 2 {
			t.Fatal(a.Status, a.Fault, a.PlanType, a.Generation, err)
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

const day = 24 * time.Hour
