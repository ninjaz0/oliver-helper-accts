package server

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func sampleCredential(t *testing.T, signer crypto.Signer, create bool, challenge, owner string) webCredential {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(signer.Public())
	if err != nil {
		t.Fatal(err)
	}
	kind := "webauthn.get"
	hash := sha256.Sum256([]byte("accts.test"))
	auth := append(hash[:], 5, 0, 0, 0, 0)
	id := []byte("credential")
	in := webCredential{ID: web64.EncodeToString(id), Type: "public-key"}
	if create {
		kind = "webauthn.create"
		auth[32] |= 64
		auth = append(auth, make([]byte, 16)...)
		auth = binary.BigEndian.AppendUint16(auth, uint16(len(id)))
		auth = append(auth, id...)
		auth = append(auth, coseKey(der)...)
		in.PublicKey = web64.EncodeToString(der)
	}
	client, _ := json.Marshal(map[string]any{"origin": "https://accts.test", "crossOrigin": false, "type": kind, "challenge": challenge})
	in.AuthenticatorData = web64.EncodeToString(auth)
	in.ClientData = web64.EncodeToString(client)
	if !create {
		clientHash := sha256.Sum256(client)
		digest := sha256.Sum256(append(auth, clientHash[:]...))
		sig, err := signer.Sign(rand.Reader, digest[:], crypto.SHA256)
		if err != nil {
			t.Fatal(err)
		}
		in.Signature = web64.EncodeToString(sig)
		in.UserHandle = web64.EncodeToString([]byte(owner))
	}
	return in
}

func TestWebAuthnValidation(t *testing.T) {
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	invalid, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	der, _ := x509.MarshalPKIXPublicKey(invalid.Public())
	if coseKey(der) != nil {
		t.Fatal("unsupported curve")
	}
	for _, key := range []crypto.Signer{ec, rsaKey} {
		for _, create := range []bool{false, true} {
			v := ceremony{Purpose: "login", Challenge: "test", RP: relyingParty{"https://accts.test", "accts.test"}}
			if create {
				v.Purpose = "create"
			}
			original := sampleCredential(t, key, create, v.Challenge, "owner")
			auth, client, ok := v.check(original)
			if !ok {
				t.Fatal("valid credential")
			}
			reject := func(name string, in webCredential) {
				t.Helper()
				if _, _, ok := v.check(in); ok {
					t.Fatal(name)
				}
			}
			for field, val := range map[string]any{"origin": "https://other.test", "challenge": "other", "type": "other", "crossOrigin": true, "topOrigin": "https://other.test"} {
				var data map[string]any
				json.Unmarshal(client, &data)
				data[field] = val
				raw, _ := json.Marshal(data)
				bad := original
				bad.ClientData = web64.EncodeToString(raw)
				reject(field, bad)
			}
			for _, change := range [][2]int{{0, 1}, {32, 1}, {32, 4}, {32, 64}, {32, 16}} {
				b := append([]byte{}, auth...)
				b[change[0]] ^= byte(change[1])
				bad := original
				bad.AuthenticatorData = web64.EncodeToString(b)
				reject("invalid authenticator data", bad)
			}
			bad := original
			bad.Type = "other"
			reject("type", bad)
			bad = original
			bad.AuthenticatorData = ""
			reject("short", bad)
			if create {
				bad = original
				bad.ID = web64.EncodeToString([]byte("altered-id"))
				reject("wrong credential", bad)
				bad = original
				bad.PublicKey = web64.EncodeToString(der)
				reject("wrong curve", bad)
				bad = original
				auth[len(auth)-1] ^= 1
				bad.AuthenticatorData = web64.EncodeToString(auth)
				reject("mismatched embedded key", bad)
				continue
			}
			pub, _ := x509.MarshalPKIXPublicKey(key.Public())
			o := store.PasskeyOwner{ID: "owner", PublicKey: pub, Version: 1}
			if !v.verify(original, o, auth, client) {
				t.Fatal("valid signature")
			}
			bad = original
			bad.Signature = "bad"
			if v.verify(bad, o, auth, client) {
				t.Fatal("bad signature")
			}
			for _, handle := range []string{"", web64.EncodeToString([]byte("another"))} {
				bad = original
				bad.UserHandle = handle
				if v.verify(bad, o, auth, client) {
					t.Fatal("missing or foreign user handle")
				}
			}
			v.Tenant = "another"
			v.Version = 1
			if v.verify(original, o, auth, client) {
				t.Fatal("other tenant")
			}
			v.Tenant = o.ID
			v.Version++
			if v.verify(original, o, auth, client) {
				t.Fatal("old version")
			}
			v.Version = o.Version
			if !v.verify(original, o, auth, client) {
				t.Fatal("matching account")
			}
		}
	}
}
func TestWebAuthnPromptExpiryAndRace(t *testing.T) {
	var c ceremonies
	now := time.Now()
	id := c.issue(ceremony{}, now)
	if _, ok := c.take(id, now.Add(5*time.Minute)); ok {
		t.Fatal("expired prompt")
	}
	id = c.issue(ceremony{}, now)
	var wg sync.WaitGroup
	var won atomic.Int32
	for range 16 {
		wg.Go(func() {
			if _, ok := c.take(id, now); ok {
				won.Add(1)
			}
		})
	}
	wg.Wait()
	if won.Load() != 1 {
		t.Fatalf("accepted %d", won.Load())
	}
}
func TestWebAuthnHTTP(t *testing.T) {
	f := newAuthFixture(t)
	f.publicURL = "https://accts.test"
	id := f.user(t, "manager", true)
	a, b := f.at(t, "192.0.2.1"), f.at(t, "192.0.2.1")
	const login = "/api/auth/passkey/login"
	const get = "/api/auth/passkey/options"
	const start = "/api/admin/passkeys/create/options"
	const finish = "/api/admin/passkeys/create/finish"
	const verify = "/api/admin/passkeys/verify/options"
	const confirm = "/api/admin/passkeys/verify/finish"
	if a.do("GET", "/api/auth/console", nil, 200)["bootstrap"] != true {
		t.Fatal("missing bootstrap")
	}
	a.login("manager", "right-password", 200)
	b.login("manager", "right-password", 200)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	response := func(options map[string]any, create bool) webCredential {
		in := sampleCredential(t, key, create, options["challenge"].(string), id)
		in.Attempt = options["attempt"].(string)
		return in
	}
	reg := response(a.do("POST", start, nil, 200), true)
	b.do("POST", finish, reg, 403)
	a.do("POST", finish, reg, 403)
	a.do("POST", finish, response(a.do("POST", start, nil, 200), true), 200)
	b.do("GET", "/api/state", nil, 401)
	if b.do("GET", "/api/auth/console", nil, 200)["bootstrap"] != false {
		t.Fatal("still bootstrapping")
	}
	if !reflect.DeepEqual(b.login("unknown", "bad", 401), b.login("manager", "bad", 401)) {
		t.Fatal("account enumeration")
	}
	options := b.login("manager", "right-password", 401)
	if options["totp"] != false || options["passkey"] == nil {
		t.Fatal("missing second step")
	}
	b.do("POST", login, response(options["passkey"].(map[string]any), false), 200)
	b.do("POST", login, response(a.do("POST", verify, nil, 200), false), 403)
	a.do("POST", confirm, response(b.do("POST", verify, nil, 200), false), 403)
	public := b.do("POST", get, nil, 200)
	if len(public["ids"].([]any)) != 0 || public["user"] != nil {
		t.Fatal("disclosed accounts")
	}
	proof := response(public, false)
	b.ip = "192.0.2.6"
	b.do("POST", login, proof, 200)
	b.do("POST", login, proof, 403)
	proof = response(b.do("POST", get, nil, 200), false)
	f.now = f.now.Add(11 * time.Minute)
	b.do("POST", login, proof, 403)
	b.do("POST", start, nil, 403)
	b.do("POST", "/api/admin/administrators", nil, 403)
	b.do("POST", confirm, response(b.do("POST", verify, nil, 200), false), 200)
	b.do("POST", "/api/admin/administrators", map[string]string{"name": "New", "username": "second"}, 200)
	for range 2 {
		b.do("POST", "/api/auth/login", map[string]string{"key": "test-admin"}, 200)
	}
	alerts, _ := f.store.Alerts(20)
	if len(alerts) != 2 || alerts[0].Kind != "admin_key_used" {
		t.Fatal(alerts)
	}
	b.do("POST", start, nil, 403)
	if r := a.do("GET", "/api/auth/me", nil, 200); r["selfTenantId"] != id {
		t.Fatal("existing session lost")
	}
	a.do("POST", confirm, response(a.do("POST", verify, nil, 200), false), 200)
	seed := a.do("POST", "/api/auth/totp/start", nil, 200)["secret"].(string)
	a.do("POST", "/api/auth/totp/confirm", map[string]string{"code": testTOTP(t, seed, f.now)}, 200)
	for range 60 {
		if _, err := f.store.Hit("passkey-member:"+id, 60, 5*time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	fallback := b.login("manager", "right-password", 401)
	if fallback["totp"] != true || fallback["passkey"] != nil {
		t.Fatal("missing authenticator fallback")
	}
	f.now = f.now.Add(time.Minute)
	b.do("POST", "/api/auth/login", map[string]string{"username": "manager", "password": "right-password", "code": testTOTP(t, seed, f.now)}, 200)
}
func TestWebAuthnOriginsAndLimits(t *testing.T) {
	f := newAuthFixture(t)
	r := httptest.NewRequest("POST", "https://untrusted.test/", nil)
	r.Header.Set("Origin", "https://untrusted.test")
	for _, url := range []string{"", "http://accts.test", "https://user@accts.test", "https://accts.test/path", "https://127.0.0.1"} {
		f.publicURL = url
		if _, ok := f.relyingParty(r); ok {
			t.Fatal(url)
		}
	}
	f.publicURL = "https://accts.test:8443"
	if rp, ok := f.relyingParty(r); !ok || rp.ID != "accts.test" || rp.Origin != f.publicURL {
		t.Fatal(rp)
	}
	b := f.at(t, "192.0.2.10")
	for range 60 {
		b.do("POST", "/api/auth/passkey/options", nil, 200)
	}
	b.do("POST", "/api/auth/passkey/options", nil, 429)
	for range 30 {
		b.do("POST", "/api/auth/passkey/login", map[string]any{}, 403)
	}
	b.do("POST", "/api/auth/passkey/login", map[string]any{}, 429)
}

func TestAdministratorDirectoryAndSessions(t *testing.T) {
	f := newAuthFixture(t)
	manager := f.at(t, "192.0.2.2")
	manager.do("POST", "/api/auth/login", map[string]string{"key": "test-admin"}, 200)
	id := f.user(t, "customer", false)
	if _, _, _, err := f.store.BindDevice(id, "Office", "", "", "", store.AppInfo{}); err != nil {
		t.Fatal(err)
	}
	user := f.at(t, "192.0.2.5")
	user.login("customer", "right-password", 200)
	const base = "/api/admin/administrators"
	user.do("GET", base, nil, 403)
	user.do("POST", "/api/admin/passkeys/create/options", nil, 403)
	manager.do("POST", base+"/"+id+"/grant", nil, 200)
	user.do("GET", "/api/auth/me", nil, 401)
	user.login("customer", "right-password", 200)
	user.do("GET", base, nil, 403)
	seed := user.do("POST", "/api/auth/totp/start", nil, 200)["secret"].(string)
	user.do("POST", "/api/auth/totp/confirm", map[string]string{"code": testTOTP(t, seed, f.now)}, 200)
	for _, action := range []string{"revoke", "suspend"} {
		user.do("POST", base+"/"+id+"/"+action, nil, 409)
	}
	next := manager.do("POST", base, map[string]string{"name": "Second", "username": "other"}, 200)
	if next["validHours"] != float64(24) {
		t.Fatal("incorrect expiration")
	}
	second := f.at(t, "192.0.2.7")
	temp := next["password"].(string)
	if r := second.login("other", temp, 200); r["restricted"] != "password" {
		t.Fatal("unrestricted temporary password")
	}
	second.do("POST", "/api/admin/passkeys/create/options", nil, 403)
	second.do("POST", "/api/auth/totp/start", nil, 403)
	second.do("POST", "/api/auth/password", map[string]string{"old": temp, "new": "new-operator-password"}, 200)
	second.do("GET", base, nil, 403)
	manager.do("POST", base+"/"+id+"/revoke", nil, 409)
	seed = second.do("POST", "/api/auth/totp/start", nil, 200)["secret"].(string)
	second.do("POST", "/api/auth/totp/confirm", map[string]string{"code": testTOTP(t, seed, f.now)}, 200)
	if out := manager.do("GET", base, nil, 200); len(out["items"].([]any)) != 2 {
		t.Fatal("missing administrator")
	}
	if out := manager.do("GET", "/api/state", nil, 200); len(out["tenants"].([]any)) != 2 {
		t.Fatal("dedicated account counted as customer")
	}
	if out := second.do("GET", "/api/state", nil, 200); out["selfTenant"].(map[string]any)["id"] != next["id"] || len(out["tenants"].([]any)) != 2 || out["summary"].(map[string]any)["totalTenants"] != float64(2) {
		t.Fatal("own portal profile must stay outside customers")
	}
	if out := manager.do("GET", "/api/state", nil, 200); out["selfTenant"] != nil {
		t.Fatal("key session got personal portal profile")
	}
	if out := user.do("GET", "/api/state", nil, 200); out["selfTenant"] != nil {
		t.Fatal("dual identity duplicated in portal")
	}
	manager.do("POST", base+"/"+id+"/suspend", nil, 200)
	user.do("GET", "/api/auth/me", nil, 401)
	manager.do("POST", base+"/"+id+"/restore", nil, 200)
	user.do("GET", "/api/auth/me", nil, 401)
	manager.do("POST", base+"/"+id+"/reset", nil, 200)
	user.login("customer", "right-password", 200)
	manager.do("POST", base+"/"+id+"/revoke", nil, 200)
	user.do("GET", "/api/auth/me", nil, 401)
	if r := user.login("customer", "right-password", 200); r["role"] != "tenant" {
		t.Fatal("customer identity lost")
	}
	f.now = f.now.Add(11 * time.Minute)
	manager.do("POST", base+"/"+id+"/grant", nil, 403)
	manager.do("POST", "/api/auth/verify", map[string]string{"key": "test-admin"}, 200)
	manager.do("POST", base+"/"+id+"/grant", nil, 200)
}

func TestAdministratorEmergencyReenrollment(t *testing.T) {
	f := newAuthFixture(t)
	k := f.at(t, "192.0.2.1")
	k.do("POST", "/api/auth/login", map[string]string{"key": "test-admin"}, 200)
	const base = "/api/admin/administrators"
	item := k.do("POST", base, map[string]string{"name": "One", "username": "first"}, 200)
	id := item["id"].(string)
	a := f.at(t, "192.0.2.3")
	a.login("first", item["password"].(string), 200)
	renewed := k.do("POST", base+"/"+id+"/resume", nil, 200)
	a.do("GET", "/api/auth/me", nil, 401)
	a.login("first", item["password"].(string), 401)
	a.login("first", renewed["password"].(string), 200)
	a.do("POST", "/api/auth/password", map[string]string{"old": renewed["password"].(string), "new": "operator-password"}, 200)
	k.do("POST", base+"/"+id+"/resume", nil, 409)
	seed := a.do("POST", "/api/auth/totp/start", nil, 200)["secret"].(string)
	a.do("POST", "/api/auth/totp/confirm", map[string]string{"code": testTOTP(t, seed, f.now)}, 200)
	a.do("POST", base+"/"+id+"/reset", nil, 409)
	for _, action := range []string{"suspend", "revoke"} {
		k.do("POST", base+"/"+id+"/"+action, nil, 409)
	}
	k.do("POST", base+"/"+id+"/reset", nil, 200)
	if k.do("GET", "/api/auth/console", nil, 200)["bootstrap"] != true {
		t.Fatal("no recovery after reset")
	}
	a.do("GET", "/api/auth/me", nil, 401)
}
func TestWebAuthnAnonymousCapacity(t *testing.T) {
	var c ceremonies
	now := time.Now()
	protected := c.issue(ceremony{Purpose: "password", Tenant: "one"}, now)
	first := c.issue(ceremony{Purpose: "login"}, now)
	var last string
	for i := range 4096 {
		last = c.issue(ceremony{Purpose: "login"}, now.Add(time.Duration(i+1)))
	}
	if last == "" {
		t.Fatal("full public queue rejected new prompt")
	}
	if _, ok := c.take(first, now); ok {
		t.Fatal("oldest not evicted")
	}
	if _, ok := c.take(protected, now); !ok {
		t.Fatal("public queue evicted authenticated challenge")
	}
}

func TestAdministratorDeviceBoundaryAndPasswordReset(t *testing.T) {
	f := newAuthFixture(t)
	id := f.user(t, "operator", true)
	_, _, token, err := f.store.BindDevice(id, "Sample", "", "", "", store.AppInfo{})
	if err != nil {
		t.Fatal(err)
	}
	device := f.at(t, "192.0.2.21")
	device.cookie = token
	device.do("GET", "/api/admin/administrators", nil, 401)
	device.do("POST", "/api/admin/administrators", map[string]string{"name": "Sample", "username": "sample"}, 401)
	k := f.at(t, "192.0.2.20")
	k.do("POST", "/api/auth/login", map[string]string{"key": "test-admin"}, 200)
	for _, logout := range []bool{false, true} {
		reply := k.do("POST", "/api/tenants/"+id+"/reset-password", map[string]bool{"logoutDevices": logout}, 200)
		if _, _, _, err := f.store.LoginDevice("operator", reply["password"].(string), "New", "", "", "", store.AppInfo{}); err == nil {
			t.Fatal("temporary password accepted by desktop")
		}
		_, err = f.store.LookupActiveDeviceByTokenHash(store.HashSHA256(token))
		if (err == nil) == logout {
			t.Fatalf("logout=%v, lookup=%v", logout, err)
		}
	}
}
