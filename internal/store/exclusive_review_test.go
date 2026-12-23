package store

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func (f *poolFixture) activeGrant(device string) *Grant {
	f.t.Helper()
	g, valid, err := f.st.CheckActiveGrantValid(device)
	exclusiveOK(f.t, err)
	if g == nil || !valid {
		return nil
	}
	return g
}

func (f *poolFixture) currentID(tenant string) string {
	f.t.Helper()
	var id string
	exclusiveOK(f.t, f.st.db.QueryRow(`SELECT exclusive_current_id FROM devices WHERE tenant_id=? ORDER BY rowid LIMIT 1`, tenant).Scan(&id))
	return id
}

// Saving a new login for an assigned card delivers it at once. A login whose
// plan is known to be neither Plus nor Pro is refused.
func TestExclusiveReloginDeliversAtOnce(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	u := exclusiveUser(t, s, "owner")
	d := f.device(u)
	id := f.assign(u, "card", "plus")
	ends := loadExclusiveTest(t, s, id).EndsAt
	_, err := s.SaveExclusiveQuota(loadExclusiveTest(t, s, id), "plus", QuotaSnapshot{}, "授权已失效", true)
	exclusiveOK(t, err)
	if f.activeGrant(d) != nil {
		t.Fatal("relogin kept delivery")
	}
	a := loadExclusiveTest(t, s, id)
	in := AccountUpsertInput{
		Email: "card@example.test", ChatGPTAccountID: "ws-" + id, ChatGPTUserID: "user-" + id, PlanType: "free",
		Bundle:      vault.TokenBundle{ChatGPTAccountID: "ws-" + id, AccessToken: "demo-access-2", RefreshToken: "demo-refresh-2"},
		ATExpiresAt: f.unix(time.Hour), SourceKind: "login", Actor: "platform",
	}
	exclusiveOK(t, s.CreateSession("admin", "platform", "", time.Hour))
	guard := NewLoginGuard("admin", Account{})
	in.Login = &guard
	if err := s.SaveExclusiveLogin(id, a.Generation, in); !errors.Is(err, ErrInvalid) {
		t.Fatal("accepted a login without a subscription", err)
	}
	in.PlanType = "" // the token does not say
	exclusiveOK(t, s.SaveExclusiveLogin(id, a.Generation, in))
	a = loadExclusiveTest(t, s, id)
	g := f.activeGrant(d)
	if a.Status != "assigned" || a.PlanType != "plus" || a.EndsAt != ends || g == nil || g.AccountID != id {
		t.Fatal("login not delivered", a.Status, a.PlanType)
	}
	exclusiveOK(t, s.PreparePush(d, g.ID, g.DeviceSeq, a.Generation))
	// A failed reading is only shown.
	_, err = s.SaveExclusiveQuota(a, "plus", QuotaSnapshot{}, "额度暂时读取失败", false)
	exclusiveOK(t, err)
	exclusiveOK(t, s.EvaluateExclusive(u))
	if a = loadExclusiveTest(t, s, id); a.Status != "assigned" || f.activeGrant(d) == nil {
		t.Fatal("failed reading withdrew the card", a.Status)
	}
}

// Cards added before service terms existed keep their end when somebody owns
// them. The others move into stock with a full term.
func TestExclusiveServiceTermMigration(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	owned := f.assign(exclusiveUser(t, s, "owner"), "owned", "plus")
	stock := f.readyCard("stock", "plus").ID
	gone := f.readyCard("gone", "plus").ID
	for id, ends := range map[string]int64{owned: f.unix(50 * time.Hour), stock: f.unix(70 * time.Hour), gone: f.unix(-time.Hour)} {
		_, err := s.db.Exec(`UPDATE exclusive_accounts SET ends_at=?,created_at=? WHERE id=?`, ends, f.unix(-90*time.Hour), id)
		exclusiveOK(t, err)
	}
	for _, c := range []string{"service_days", "service_started_at"} {
		_, err := s.db.Exec(`ALTER TABLE exclusive_accounts DROP COLUMN ` + c)
		exclusiveOK(t, err)
	}
	exclusiveOK(t, s.initialize())
	exclusiveOK(t, s.initialize())
	if a := loadExclusiveTest(t, s, owned); a.EndsAt != FormatTime(f.unix(50*time.Hour)) || a.Status != "assigned" {
		t.Fatal("owned", a.EndsAt, a.Status)
	}
	if a := loadExclusiveTest(t, s, stock); a.EndsAt != "" || a.ServiceDays != DefaultServiceDays || a.Status != "ready" {
		t.Fatal("stock", a.EndsAt, a.ServiceDays, a.Status)
	}
	if a := loadExclusiveTest(t, s, gone); a.Status != "expired" {
		t.Fatal("gone", a.Status)
	}
}

// Switching to a personal login pauses the device. Card changes, automatic
// switching and repeated evaluation must not deliver to it until the device
// selects the cloud account again.
func TestExclusivePausedDeviceStaysPaused(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	u := exclusiveUser(t, s, "owner")
	d := f.device(u)
	other := f.device(u)
	a := f.assign(u, "first", "plus")
	b := f.assign(u, "second", "plus")
	if g := f.activeGrant(d); g == nil || g.AccountID != a {
		t.Fatal("first card not delivered")
	}
	_, paused, err := s.SwitchActiveGrant(d, "")
	exclusiveOK(t, err)
	if paused == "" || f.activeGrant(d) != nil {
		t.Fatal("not paused")
	}
	var events []ExclusiveDelivery
	s.OnExclusiveDelivery = func(ev ExclusiveDelivery) { events = append(events, ev) }
	exclusiveOK(t, s.SetExclusiveAutoSwitch(u, true, "tenant"))
	exclusiveOK(t, s.EvaluateExclusive(u))
	exclusiveOK(t, s.SetExclusiveCurrent(u, d, b, "tenant"))
	exclusiveOK(t, s.EvaluateExclusive(u))
	if f.activeGrant(d) != nil {
		t.Fatal("paused device received a card")
	}
	for _, ev := range events {
		if ev.DeviceID == d && (ev.Current.Status == GrantStatusActive || ev.Refresh) {
			t.Fatal("paused device was offered credentials", ev)
		}
	}
	if g := f.activeGrant(other); g == nil || g.AccountID != a {
		t.Fatal("other device lost its own card")
	}
	views, err := s.ListOpenGrantsForDevice(d)
	exclusiveOK(t, err)
	if len(views) != 1 || views[0].AccountID != b || views[0].Status != GrantStatusStandby {
		t.Fatal("paused device list", views)
	}
	// An explicit selection on the device resumes delivery.
	exclusiveOK(t, s.UseProtocolV2(d))
	state, err := s.DispatchState(d)
	exclusiveOK(t, err)
	exclusiveOK(t, s.SelectGrant(d, views[0].ID, state.Seq))
	g := f.activeGrant(d)
	if g == nil || g.AccountID != b {
		t.Fatal("resume failed")
	}
	exclusiveOK(t, s.PreparePush(d, g.ID, g.DeviceSeq, loadExclusiveTest(t, s, b).Generation))
	exclusiveOK(t, s.SetExclusiveCurrent(u, d, a, "tenant"))
	if g := f.activeGrant(d); g == nil || g.AccountID != a {
		t.Fatal("resumed device stopped following")
	}
	// Releasing the share from the device is also a pause.
	_, _, err = s.ReleaseGrant(f.activeGrant(d).ID, "", false, DeviceOwner(d))
	exclusiveOK(t, err)
	exclusiveOK(t, s.EvaluateExclusive(u))
	if f.activeGrant(d) != nil {
		t.Fatal("released device received the card again")
	}
}

// A release without carrier checks can grant a carrier row to another user.
// The database refuses such a grant, and startup closes one made earlier.
func TestExclusiveCarrierStaysWithOwner(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	u := exclusiveUser(t, s, "owner")
	f.device(u)
	id := f.assign(u, "card", "plus")
	other := f.tenant("regular")
	pd := f.device(other)
	insert := func() error {
		_, err := s.db.Exec(`INSERT INTO grants(id,tenant_id,account_id,device_id,kind,status,starts_at,ends_at,created_at)
            VALUES('grt_stray',?,?,?,'share','active',?,?,?)`, other, id, pd, f.unix(0), f.unix(time.Hour), f.unix(0))
		return err
	}
	if err := insert(); err == nil || !strings.Contains(err.Error(), "exclusive_carrier_owner") {
		t.Fatal("cross-user carrier grant accepted", err)
	}
	// A database written before the guard existed.
	_, err := s.db.Exec(`DROP TRIGGER grants_exclusive_owner; DROP TRIGGER grants_exclusive_owner_update`)
	exclusiveOK(t, err)
	exclusiveOK(t, insert())
	views, err := s.ListOpenGrantsForDevice(pd)
	exclusiveOK(t, err)
	if len(views) != 0 {
		t.Fatal("card identity listed to another user", views)
	}
	if f.activeGrant(pd) != nil {
		t.Fatal("stray grant considered valid")
	}
	if _, err := s.DeliveryAccount(id, other, pd); !errors.Is(err, ErrConflict) {
		t.Fatal("card described to another user", err)
	}
	if _, _, err := s.DeliveryTokens(id, other, pd); err == nil {
		t.Fatal("card tokens readable for another user")
	}
	exclusiveOK(t, s.initialize())
	if status, _, _, _ := f.grantRow("grt_stray"); status != GrantStatusRevoked {
		t.Fatal("stray grant still open", status)
	}
	if err := insert(); err == nil {
		t.Fatal("guard not reinstalled")
	}
}

// A manual switch must not drop a working card for one that cannot be
// delivered right now.
func TestExclusiveManualSwitchNeedsDeliverableTarget(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	u := exclusiveUser(t, s, "owner")
	d := f.device(u)
	b := f.assign(u, "older", "plus")
	f.now = f.now.Add(30 * time.Minute)
	a := f.assign(u, "newer", "plus")
	exclusiveOK(t, f.setCurrent(u, a))
	f.now = f.now.Add(31 * time.Minute)
	if err := f.setCurrent(u, b); !errors.Is(err, ErrConflict) {
		t.Fatal("switched to a lapsed access token", err)
	}
	if f.currentID(u) != a {
		t.Fatal("current card changed")
	}
	g := f.activeGrant(d)
	if g == nil || g.AccountID != a {
		t.Fatal("working grant lost")
	}
	if _, _, err := s.DeliveryTokens(a, u, d); err != nil {
		t.Fatal(err)
	}
}

// Another write before the expiry scan must not pin an untrusted fallback.
func TestExclusiveExpiryChoiceSurvivesOtherWrites(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	u := exclusiveUser(t, s, "owner")
	f.device(u)
	a, b, c := f.assign(u, "a", "plus"), f.assign(u, "b", "plus"), f.assign(u, "c", "plus")
	for id, ends := range map[string]time.Duration{a: time.Second, b: time.Hour, c: 2 * time.Hour} {
		_, err := s.db.Exec("UPDATE exclusive_accounts SET ends_at=? WHERE id=?", f.unix(ends), id)
		exclusiveOK(t, err)
	}
	exclusiveOK(t, s.SetExclusiveAutoSwitch(u, true, "tenant"))
	f.wantCurrent(u, a, true, false)
	_, err := s.SaveExclusiveQuota(loadExclusiveTest(t, s, b), "plus", QuotaSnapshot{}, "额度暂时读取失败", false)
	exclusiveOK(t, err)
	f.sample(c, 10, 10)
	f.now = f.now.Add(2 * time.Second)
	f.wantCurrent(u, c, true, false)
	exclusiveOK(t, s.UpdateTenant(u, TenantInput{Name: "owner", Status: "active", MaxDevices: 3}, "platform"))
	if f.currentID(u) != c {
		t.Fatal("pinned", f.currentID(u))
	}
	var detail string
	exclusiveOK(t, s.db.QueryRow(`SELECT detail FROM audit_logs WHERE action='exclusive.auto_switch'`).Scan(&detail))
	if !strings.Contains(detail, "from="+a+" to="+c+" 原因=账号到期") {
		t.Fatal(detail)
	}
	exclusiveOK(t, s.EvaluateExclusive(u))
	f.wantCurrent(u, c, true, false)
}

// A device release is not a credential event of the carrier row.
func TestExclusiveReleaseKeepsTokenHistoryClean(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	u := exclusiveUser(t, s, "owner")
	d := f.device(u)
	id := f.assign(u, "card", "plus")
	_, _, err := s.ReleaseGrant(f.activeGrant(d).ID, "", false, DeviceOwner(d))
	exclusiveOK(t, err)
	var n int
	exclusiveOK(t, s.db.QueryRow(`SELECT count(*) FROM token_events WHERE account_id=?`, id).Scan(&n))
	if n != 0 {
		t.Fatal("carrier token event recorded", n)
	}
	// Earlier builds recorded such events. Keep them out of the admin view.
	tx, err := s.db.Begin()
	exclusiveOK(t, err)
	exclusiveOK(t, s.recordTokenEventTx(tx, id, 1, DeviceOwner(d), "wipe", "legacy", f.unix(0)))
	exclusiveOK(t, tx.Commit())
	for _, ev := range mustSnap(t, s, "platform", "").TokenEvents {
		if ev.AccountID == id {
			t.Fatal("carrier token event listed", ev)
		}
	}
}

// Quiet periodic evaluation, indexed owner reads and no exclusive work for
// pool users.
func TestExclusiveOwnerReadsStayCheap(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	u := exclusiveUser(t, s, "owner")
	f.device(u)
	f.assign(u, "card", "plus")
	exclusiveOK(t, s.SetExclusiveAutoSwitch(u, true, "tenant"))
	var events int
	s.OnExclusiveDelivery = func(ExclusiveDelivery) { events++ }
	exclusiveOK(t, s.EvaluateExclusive(u))
	exclusiveOK(t, s.EvaluateExclusive(u))
	if events != 0 {
		t.Fatal("unchanged evaluation notified devices", events)
	}
	for _, query := range []string{
		`SELECT ` + exclusiveColumns + ` FROM exclusive_accounts WHERE tenant_id=? AND (ends_at>? OR id=?) ORDER BY created_at DESC,rowid DESC`,
		`SELECT ` + exclusiveColumns + ` FROM exclusive_accounts WHERE tenant_id=? AND ends_at>? AND EXISTS(SELECT 1 FROM tenants WHERE id=? AND status='active') ORDER BY created_at DESC,rowid DESC`,
	} {
		rows, err := s.db.Query(`EXPLAIN QUERY PLAN `+query, u, f.unix(0), u)
		exclusiveOK(t, err)
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			exclusiveOK(t, rows.Scan(&id, &parent, &unused, &detail))
			plan = append(plan, detail)
		}
		exclusiveOK(t, rows.Err())
		if !strings.Contains(strings.Join(plan, "\n"), "idx_exclusive_owner") {
			t.Fatal("owner query scans", plan)
		}
	}
	state, err := s.ExclusiveState(f.tenant("regular"), "")
	if err != nil || state.UserKind != UserKindPool || state.ExclusiveAccounts != nil {
		t.Fatal("pool state", state, err)
	}
}

// Automatic switching records leaving a card that needs a new login, though
// no quota reading chose the replacement.
func TestExclusiveAutoSwitchAuditsLostCard(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	u := exclusiveUser(t, s, "owner")
	a := f.assign(u, "first", "plus")
	b := f.assign(u, "second", "plus")
	exclusiveOK(t, f.setCurrent(u, a))
	exclusiveOK(t, s.SetExclusiveAutoSwitch(u, true, "tenant"))
	if id := f.currentID(u); id != a {
		t.Fatal("want first card current", id)
	}
	_, err := s.SaveExclusiveQuota(loadExclusiveTest(t, s, a), "plus", QuotaSnapshot{}, "授权已失效", true)
	exclusiveOK(t, err)
	exclusiveOK(t, s.EvaluateExclusive(u))
	if id := f.currentID(u); id != b {
		t.Fatal("want second card current", id)
	}
	var count int
	var detail string
	exclusiveOK(t, s.db.QueryRow(`SELECT count(*),coalesce(group_concat(detail),'') FROM audit_logs WHERE action='exclusive.auto_switch' AND tenant_id=?`, u).Scan(&count, &detail))
	if count != 1 || detail != "device="+f.only(u)+" from="+a+" to="+b+" 原因=当前账号需重新授权" {
		t.Fatal(count, detail)
	}
}

// A database from before login_verified keeps delivering logins whose
// quota check already passed; an unchecked login still waits.
func TestExclusiveLoginVerifiedBackfill(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	u := exclusiveUser(t, s, "owner")
	checked := f.assign(u, "checked", "plus")
	fresh, in := newExclusiveTest(t, s, "fresh@example.test")
	exclusiveOK(t, s.SaveExclusiveLogin(fresh.ID, 0, in))
	_, err := s.db.Exec(`ALTER TABLE exclusive_accounts DROP COLUMN login_verified`)
	exclusiveOK(t, err)
	exclusiveOK(t, s.initialize())
	for id, want := range map[string]bool{checked: true, fresh.ID: false} {
		var verified bool
		exclusiveOK(t, s.db.QueryRow(`SELECT login_verified FROM exclusive_accounts WHERE id=?`, id).Scan(&verified))
		if verified != want {
			t.Fatal(id, verified)
		}
	}
	if a := loadExclusiveTest(t, s, checked); a.Status != "assigned" {
		t.Fatal(a.Status)
	}
}

// Go's JSON and base64 decoders accept tokens that Codex refuses. Those get
// the generated token instead, so Codex can always read auth.json.
func TestDeliveryIDTokenMatchesCodexParser(t *testing.T) {
	a := Account{Email: "card@example.test", ChatGPTAccountID: "ws-1", ChatGPTUserID: "user-1", PlanType: "plus"}
	enc := func(v string) string { return base64.RawURLEncoding.EncodeToString([]byte(v)) }
	jwt := func(payload string) string { return enc(`{"alg":"RS256"}`) + "." + enc(payload) + ".sig" }
	good := jwt(`{"email":"Card@Example.test","https://api.openai.com/profile":{"email":"card@example.test"},` +
		`"https://api.openai.com/auth":{"chatgpt_account_id":"ws-1","chatgpt_plan_type":"plus","chatgpt_account_is_fedramp":false}}`)
	for name, ok := range map[string]string{
		"login":   good,
		"spacing": jwt(` { "email" : "card@example.test" , "https://api.openai.com/profile" : null , "https://api.openai.com/auth" : { "chatgpt_account_is_fedramp" : true , "chatgpt_plan_type" : null } } `),
		// serde matches names exactly, so a differently cased one is just unknown.
		"other case":       jwt(`{"EMAIL":5,"Email":"other@example.test","email":"card@example.test"}`),
		"profile identity": jwt(`{"https://api.openai.com/profile":{"email":"CARD@example.test"}}`),
	} {
		if deliveryIDToken(ok, a) != ok {
			t.Fatal("readable login token replaced:", name)
		}
	}
	p := strings.Split(good, ".")
	for name, bad := range map[string]string{
		"padding":       p[0] + "." + p[1] + "==." + p[2],
		"line break":    p[0] + "." + p[1][:4] + "\n" + p[1][4:] + "." + p[2],
		"trailing bits": p[0] + ".e31." + p[2],
		"no signature":  p[0] + "." + p[1] + ".",
		"four parts":    good + ".x",
		"null":          jwt(`null`),
		"array":         jwt(`[]`),
		"email type":    jwt(`{"email":5}`),
		"auth type":     jwt(`{"https://api.openai.com/auth":"x"}`),
		"fedramp type":  jwt(`{"https://api.openai.com/auth":{"chatgpt_account_is_fedramp":"no"}}`),
		"profile type":  jwt(`{"https://api.openai.com/profile":{"email":1}}`),
		"invalid utf8":  jwt("{\"email\":\"\xff\"}"),
		"workspace":     jwt(`{"https://api.openai.com/auth":{"chatgpt_account_id":"ws-2"}}`),
		"owner":         jwt(`{"email":"other@example.test"}`),
		"profile owner": jwt(`{"https://api.openai.com/profile":{"email":"other@example.test"}}`),
		"fedramp null":  jwt(`{"https://api.openai.com/auth":{"chatgpt_account_is_fedramp":null}}`),
		"plan type":     jwt(`{"https://api.openai.com/auth":{"chatgpt_plan_type":7}}`),
		"repeated":      jwt(`{"email":"card@example.test","email":"other@example.test"}`),
		"repeated auth": jwt(`{"https://api.openai.com/auth":{"chatgpt_account_id":"ws-1","chatgpt_account_id":"ws-2"}}`),
		"two values":    jwt(`{} {}`),
	} {
		got := deliveryIDToken(bad, a)
		if got == bad || !codexReadable(got, a) {
			t.Fatal(name, got)
		}
	}
}
