package scheduler

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func TestExclusiveDeliveryFollowsTwoDevices(t *testing.T) {
	f := newHealthFixture(t)
	u := f.tenant(nil)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(f.st.UpdateTenant(u, store.TenantInput{Name: "owner", MaxDevices: 3, UserKind: "exclusive"}, "platform"))
	first, one := f.device(u)
	second, two := f.device(u)
	idToken := map[string]string{}
	login := func(id string, gen int64, at string) {
		a, err := f.st.Exclusive(id)
		check(err)
		source := "login"
		if gen > 0 {
			source = "refresh"
		}
		// One card keeps a stored id_token that Codex could not parse.
		idToken[id] = "not-a-jwt"
		if at != "one" {
			idToken[id] = idTokenFor(a.Email, id)
		}
		check(f.st.SaveExclusiveLogin(id, gen, store.AccountUpsertInput{Email: a.Email, PlanType: "pro", ChatGPTAccountID: id, ChatGPTUserID: id, ATExpiresAt: f.clock().Add(72 * time.Hour).Unix(), Bundle: vault.TokenBundle{AccessToken: at, RefreshToken: "rt-" + at, IDToken: idToken[id], ChatGPTAccountID: id}, SourceKind: source, Actor: "test"}))
	}
	sample := func(id string, used float64) {
		a, err := f.st.Exclusive(id)
		check(err)
		_, err = f.st.SaveExclusiveQuota(a, "pro", store.QuotaSnapshot{HasPrimaryWindow: true, PrimaryWindowSeconds: 604800, PrimaryUsedPercent: used}, "", false)
		check(err)
	}
	add := func(name string, days int64) string {
		id, err := f.st.CreateExclusive(store.ExclusiveInput{Email: name + "@example.test", Password: "fake-password", TOTPSecret: "JBSWY3DPEHPK3PXP", ValidDays: days}, "test")
		check(err)
		login(id, 0, name)
		sample(id, 0)
		check(f.st.AssignExclusive(id, u, "platform"))
		return id
	}
	assertPush := func(id, at string, gen int64, chans ...chan hub.ServerMessage) {
		t.Helper()
		if chans == nil {
			chans = []chan hub.ServerMessage{one, two}
		}
		for _, ch := range chans {
			m := f.wantPush(ch, id)
			if m.Mode != "share" || m.AccessToken != at || m.Generation != gen || m.RefreshToken != vault.PlaceholderRefreshToken {
				t.Fatal("unexpected delivery")
			}
			// Codex reads auth.json only with a three-part id_token for this card.
			claims, err := oauth.DecodeJWTClaims(m.IDToken)
			if err != nil || claims.Email != m.Email || claims.OpenAIAuth == nil || claims.OpenAIAuth.ChatGPTAccountID != id || claims.OpenAIAuth.ChatGPTUserID != id {
				t.Fatalf("id_token %q does not describe %s: %v", m.IDToken, id, err)
			}
			if stored := idToken[id]; strings.Count(stored, ".") == 2 && m.IDToken != stored {
				t.Fatal("stored id_token was not delivered")
			} else if strings.Count(stored, ".") != 2 && claims.OpenAIAuth.ChatGPTPlanType != "pro" {
				t.Fatal("generated id_token lost the plan")
			}
			f.drain(ch)
		}
	}
	a := add("one", 1)
	for _, d := range []string{first, second} {
		if ok, err := f.host(d); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	assertPush(a, "one", 1)
	b := add("two", 2)
	quiet := func(ch chan hub.ServerMessage) {
		t.Helper()
		f.deliver()
		for len(ch) > 0 {
			if m := <-ch; m.Type != "grants_updated" {
				t.Fatal("another computer's switch reached this one", m.Type)
			}
		}
	}
	check(f.st.SetExclusiveCurrent(u, first, b, "tenant"))
	assertPush(b, "two", 1, one)
	quiet(two)
	check(f.st.SetExclusiveCurrent(u, second, b, "tenant"))
	assertPush(b, "two", 1, two)
	quiet(one)
	login(b, 1, "fresh")
	assertPush(b, "fresh", 2)
	sample(b, 100)
	check(f.st.SetExclusiveAutoSwitch(u, true, "tenant"))
	assertPush(a, "one", 1)
	f.advance(24 * time.Hour)
	sample(b, 0)
	f.coord.runExpiryPass(t.Context())
	assertPush(b, "fresh", 2)
	check(f.st.SetExclusiveAutoSwitch(u, false, "tenant"))
	add("third", 3)
	f.advance(24 * time.Hour)
	f.coord.runExpiryPass(t.Context())
	check(f.st.EvaluateExclusive(u))
	f.deliver()
	// A computer that was just wiped would not hear of another card.
	for _, d := range []string{first, second} {
		if got := activeAccount(t, f.st, d); got != "" {
			t.Fatal("disabled auto switch gave out another card", got)
		}
	}
	for _, ch := range []chan hub.ServerMessage{one, two} {
		wiped := false
		for len(ch) > 0 {
			m := <-ch
			if m.Type == "token_push" {
				t.Fatal("disabled auto switch replaced an expired login")
			}
			if m.Type == "wipe" && m.AccountID == b {
				wiped = true
			}
		}
		if !wiped {
			t.Fatal("missing expiry wipe")
		}
	}
}

// idTokenFor returns a signed-looking login id_token for the account.
func idTokenFor(email, account string) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"RS256"}`)) + "." + enc([]byte(`{"email":"`+email+`","https://api.openai.com/auth":{"chatgpt_account_id":"`+account+`","chatgpt_user_id":"`+account+`","chatgpt_plan_type":"pro"}}`)) + ".sig"
}
