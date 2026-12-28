package server

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// An administrator with an account of their own, from the console to the
// computer. The computer gets what any user gets, and nothing of the console.
func TestAdministratorUsesAnAccount(t *testing.T) {
	f := newAuthFixture(t)
	manager := f.at(t, "192.0.2.2")
	manager.do("POST", "/api/auth/login", map[string]string{"key": "test-admin"}, 200)
	const people = "/api/admin/administrators"
	made := manager.do("POST", people, map[string]string{"name": "Helper", "username": "helper"}, 200)
	id := made["id"].(string)
	card := func(email string) string {
		t.Helper()
		line := strings.Replace(fakeProfile, "example@example.test", email, 1)
		card, err := f.store.CreateExclusive(store.ExclusiveInput{Line: line, ValidDays: 28}, "platform")
		if err != nil {
			t.Fatal(err)
		}
		if err = f.store.SaveExclusiveLogin(card, 0, store.AccountUpsertInput{Email: email, PlanType: "pro", ChatGPTAccountID: card, ChatGPTUserID: card, ATExpiresAt: f.now.Add(time.Hour).Unix(),
			Bundle: vault.TokenBundle{AccessToken: "at", RefreshToken: "rt-" + card, ChatGPTAccountID: card}, SourceKind: "login", Actor: "test"}); err != nil {
			t.Fatal(err)
		}
		return card
	}
	own := card("own@example.test")
	manager.do("POST", "/api/admin/exclusive/"+own+"/assign", map[string]any{"tenantId": id, "validDays": 28}, 200)

	desktop := f.at(t, "192.0.2.3")
	login := func(password string, status int) *http.Client {
		t.Helper()
		out := desktop.do("POST", "/agent/v1/login", map[string]string{"username": "helper", "password": password, "name": "Mac"}, status)
		if status != 200 {
			return nil
		}
		if out["tenantId"] != id || out["tenantName"] != "Helper" {
			t.Fatal(out)
		}
		token := out["token"].(string)
		// It opens nothing of the console, whichever way it is shown.
		thief := f.at(t, "192.0.2.4")
		thief.cookie = token
		for _, path := range []string{"/api/state", people, "/api/audit-logs", "/api/admin/methods"} {
			thief.do("GET", path, nil, 401)
		}
		client := f.clientFor(token)
		for _, path := range []string{"/api/state", people} {
			res, err := client.Get(f.agent.URL + path)
			if err != nil || res.StatusCode != 401 {
				t.Fatal(path, err, res.StatusCode)
			}
			res.Body.Close()
		}
		return client
	}
	login(made["password"].(string), 403) // still the temporary password
	helper := f.at(t, "192.0.2.5")
	helper.login("helper", made["password"].(string), 200)
	helper.do("POST", "/api/auth/password", map[string]string{"old": made["password"].(string), "new": "helper-password"}, 200)
	seed := helper.do("POST", "/api/auth/totp/start", nil, 200)["secret"].(string)
	helper.do("POST", "/api/auth/totp/confirm", map[string]string{"code": testTOTP(t, seed, f.now)}, 200)

	f.client = login("helper-password", 200)
	const secret = "/agent/v1/exclusive/secret"
	state := f.call(t, "/agent/v1/state", nil, 200)
	cards := state["exclusiveAccounts"].([]any)
	if state["userKind"] != "exclusive" || len(cards) != 1 || cards[0].(map[string]any)["id"] != own || state["isAdmin"] != nil || state["role"] != nil {
		t.Fatal(state)
	}
	f.call(t, "/agent/v1/exclusive/current", map[string]string{"id": own}, 200)
	if got := f.call(t, secret, map[string]string{"id": own, "field": "password"}, 200); got["value"] != strings.Split(fakeProfile, "----")[1] {
		t.Fatal(got)
	}
	f.call(t, secret, map[string]string{"id": own, "field": "code"}, 200)

	// Somebody else's account stays closed, also to an administrator's computer.
	customer := f.user(t, "customer", false)
	if err := f.store.UpdateTenant(customer, store.TenantInput{Name: "customer", UserKind: store.UserKindExclusive, MaxDevices: 3}, "platform"); err != nil {
		t.Fatal(err)
	}
	theirs := card("theirs@example.test")
	manager.do("POST", "/api/admin/exclusive/"+theirs+"/assign", map[string]any{"tenantId": customer, "validDays": 28}, 200)
	f.call(t, secret, map[string]string{"id": theirs, "field": "password"}, 404)
	person := f.at(t, "192.0.2.6")
	person.login("customer", "right-password", 200)
	seen := person.do("GET", "/api/state", nil, 200)
	if list := seen["exclusiveAccounts"].([]any); len(list) != 1 || list[0].(map[string]any)["id"] != theirs || len(seen["tenants"].([]any)) != 1 {
		t.Fatal(seen)
	}
	ids, err := f.store.ListTenantActiveDevices(id)
	if err != nil || len(ids) != 1 {
		t.Fatal(ids, err)
	}
	person.do("POST", "/api/exclusive/current", map[string]string{"id": own, "deviceId": ids[0], "tenantId": id}, 403)
	person.do("POST", "/api/exclusive/current", map[string]string{"id": own, "deviceId": ids[0]}, 404)

	// On the website the administrator works with their own account.
	mine := helper.do("GET", "/api/state", nil, 200)
	if mine["tenantId"] != id || !slices.ContainsFunc(mine["tenants"].([]any), func(v any) bool { return v.(map[string]any)["id"] == id }) {
		t.Fatal(mine["tenantId"])
	}
	helper.do("POST", "/api/exclusive/current", map[string]string{"id": own, "deviceId": ids[0], "tenantId": id}, 200)
	helper.do("GET", "/api/shop", nil, 403)

	// Editing works as for a user, and does not stop the account.
	manager.do("PATCH", "/api/tenants/"+id, map[string]any{"name": "Helper 2", "username": "helper", "maxDevices": 3, "status": "active"}, 200)
	f.call(t, secret, map[string]string{"id": own, "field": "code"}, 200)
	owner := manager.do("POST", people, map[string]string{"name": "Owner", "username": "owner"}, 200)
	boss := f.at(t, "192.0.2.8")
	boss.login("owner", owner["password"].(string), 200)
	boss.do("POST", "/api/auth/password", map[string]string{"old": owner["password"].(string), "new": "owner-password"}, 200)
	seed = boss.do("POST", "/api/auth/totp/start", nil, 200)["secret"].(string)
	boss.do("POST", "/api/auth/totp/confirm", map[string]string{"code": testTOTP(t, seed, f.now)}, 200)

	boss.do("POST", people+"/"+id+"/suspend", nil, 200)
	f.call(t, secret, map[string]string{"id": own, "field": "code"}, 403)
	desktop.do("POST", "/agent/v1/login", map[string]string{"username": "helper", "password": "helper-password", "name": "Mac"}, 403)
	boss.do("POST", people+"/"+id+"/restore", nil, 200)
	f.call(t, secret, map[string]string{"id": own, "field": "code"}, 200)
	boss.do("POST", people+"/"+id+"/reset", nil, 200) // only about the console
	f.call(t, secret, map[string]string{"id": own, "field": "code"}, 200)
	boss.do("POST", people+"/"+id+"/revoke", nil, 200)
	f.call(t, secret, map[string]string{"id": own, "field": "code"}, 200)
	helper.cookie = ""
	if got := helper.login("helper", "helper-password", 200); got["role"] != "tenant" {
		t.Fatal(got)
	}
	helper.do("GET", people, nil, 403)
	boss.do("POST", people+"/"+id+"/grant", nil, 200)
	f.call(t, secret, map[string]string{"id": own, "field": "code"}, 200)
	if got := boss.do("POST", "/api/tenants/"+id+"/reset-password", map[string]bool{"logoutDevices": true}, 200); got["devicesLeft"] != float64(0) {
		t.Fatal(got)
	}
	f.call(t, secret, map[string]string{"id": own, "field": "code"}, 403)
}
