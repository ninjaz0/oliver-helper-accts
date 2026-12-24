package store

import (
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// ipShop is a user with a card in use on one computer, and the rules on.
func ipShop(t *testing.T) (f *shopFixture, user, device string, o Order) {
	t.Helper()
	f = newShop(t)
	user = f.user("alice", "")
	device = f.device(user)
	f.fund(user, 100000, 0)
	f.readyCard("one", "plus")
	o = f.buy(user, f.plus(1000), "")
	f.ipRules(IPPause, IPPause)
	return f, user, device, o
}

func (f *shopFixture) ipRules(region, score string) []string {
	f.t.Helper()
	r, err := f.st.IPRules()
	exclusiveOK(f.t, err)
	r.Region, r.Score = region, score
	_, free, err := f.st.SetIPRules(r, nil, "platform")
	exclusiveOK(f.t, err)
	return free
}

func (f *shopFixture) ask(user, device, rule string) IPPauseRequest {
	f.t.Helper()
	r, err := f.st.IPRules()
	exclusiveOK(f.t, err)
	in := IPPauseRequest{DeviceID: device, TenantID: user, Rule: rule, Country: "CN", Mark: "m", Version: r.Version, Limit: -1}
	if rule == IPScore {
		in.Country, in.Score = "", 41
	}
	return in
}

func (f *shopFixture) pause(user, device, rule string) IPPauseResult {
	f.t.Helper()
	got, err := f.st.PauseIP(f.ask(user, device, rule))
	exclusiveOK(f.t, err)
	return got
}

func (f *shopFixture) ipHeld(device string) (rules []string) {
	f.t.Helper()
	list, err := f.st.IPHoldsOf(device)
	exclusiveOK(f.t, err)
	for _, h := range list {
		rules = append(rules, h.Rule)
	}
	slices.Sort(rules)
	return rules
}

func (f *shopFixture) says(device, state string) {
	f.t.Helper()
	exclusiveOK(f.t, f.st.RecordClientPresence(device, state))
}

func (f *shopFixture) contact(device, kind string) Verdict {
	f.t.Helper()
	g := f.activeGrant(device)
	d, err := f.st.DispatchState(device)
	exclusiveOK(f.t, err)
	v, err := f.st.CheckContact(device, Contact{Type: kind, Intent: "resume", GrantID: g.ID, AccountID: g.AccountID, Mode: GrantShare, Seq: d.Seq})
	exclusiveOK(f.t, err)
	return v
}

// A paused computer is confirmed for seconds while it has the login, and gets
// none. Its grant, term and account stay as they are.
func TestPausedComputerKeepsEverythingButTheLogin(t *testing.T) {
	f, u, d, o := ipShop(t)
	f.says(d, "installed")
	before := *f.activeGrant(d)
	usual := f.contact(d, "heartbeat")
	if usual.IPPaused || usual.VerifyBy != 0 || usual.Decision != "active" {
		t.Fatalf("%+v", usual)
	}
	if got := f.pause(u, d, IPRegion); got != IPPaused {
		t.Fatal(got)
	}
	for _, kind := range []string{"verify", "activate", "heartbeat"} {
		v := f.contact(d, kind)
		if v.Decision != "active" || !v.IPPaused || v.EndsAt != f.unix(ipShortTerm*time.Second) || v.VerifyBy != v.EndsAt {
			t.Fatalf("%s: %+v", kind, v)
		}
	}
	deliver := func() error {
		g := f.activeGrant(d)
		s, err := f.st.DispatchState(d)
		exclusiveOK(t, err)
		acc, err := f.st.DeliveryAccount(g.AccountID, u, d)
		exclusiveOK(t, err)
		return f.st.PreparePush(d, g.ID, s.Seq, acc.Generation)
	}
	wantCode(t, deliver(), "ip_paused")
	// What the client said before does not count, and neither does another word.
	f.says(d, "clean")
	if v := f.contact(d, "heartbeat"); v.VerifyBy == 0 {
		t.Fatal("a report from the second of the pause may be older than it")
	}
	f.now = f.now.Add(2 * time.Second)
	for _, state := range []string{"installed", "cleanup", "conflict", "unconfirmed", "switching", "", "waiting"} {
		f.says(d, state)
		if v := f.contact(d, "heartbeat"); v.VerifyBy == 0 {
			t.Fatal("confirmed for long although the client said", state)
		}
	}
	f.says(d, "clean")
	if v := f.contact(d, "heartbeat"); v.VerifyBy != 0 || v.Decision != "active" || !v.IPPaused {
		t.Fatalf("%+v", v)
	}
	wantCode(t, deliver(), "ip_paused")
	f.now = f.now.Add(time.Minute)
	f.says(d, "installed") // a push that was under way
	if v := f.contact(d, "heartbeat"); v.VerifyBy == 0 {
		t.Fatal("the login is back, so the short term has to be as well")
	}
	if got := *f.activeGrant(d); got != before {
		t.Fatalf("the grant changed: %+v %+v", before, got)
	}
	f.is(o.ID, OrderActive, o.CardID, o.started, o.ends)
	free, err := f.st.ResumeIP(d, IPRegion, "")
	if err != nil || !free {
		t.Fatal(free, err)
	}
	if v := f.contact(d, "heartbeat"); v.IPPaused || v.VerifyBy != 0 {
		t.Fatalf("%+v", v)
	}
	exclusiveOK(t, deliver())
}

// The end of the service comes first if it is nearer.
func TestShortTermNeverExtendsTheService(t *testing.T) {
	f, u, d, o := ipShop(t)
	f.now = time.Unix(o.ends-4, 0)
	f.renewTokens()
	f.pause(u, d, IPRegion)
	if v := f.contact(d, "heartbeat"); v.EndsAt != o.ends {
		t.Fatal(v.EndsAt-f.unix(0), v.VerifyBy)
	}
}

func TestPauseIsRefused(t *testing.T) {
	for name, change := range map[string]func(f *shopFixture, u, d string, in *IPPauseRequest){
		"other rules since": func(f *shopFixture, _, _ string, _ *IPPauseRequest) { f.ipRules(IPPause, IPPause) },
		"only observed":     func(f *shopFixture, _, _ string, in *IPPauseRequest) { f.ipRules(IPObserve, IPPause); in.Version++ },
		"switched off":      func(f *shopFixture, _, _ string, in *IPPauseRequest) { f.ipRules(IPOff, IPPause); in.Version++ },
		"let through": func(f *shopFixture, u, _ string, _ *IPPauseRequest) {
			_, err := f.st.SetIPPass(u, 1, "platform")
			exclusiveOK(f.t, err)
		},
		"stopped by its user": func(f *shopFixture, _, d string, _ *IPPauseRequest) { exclusiveOK(f.t, f.st.StopDispatch(d)) },
		"signed out":          func(f *shopFixture, _, d string, _ *IPPauseRequest) { exclusiveOK(f.t, f.st.LogoutDevice(d)) },
		"another user's":      func(f *shopFixture, _, _ string, in *IPPauseRequest) { in.TenantID = f.user("bob", "") },
		"its own login": func(f *shopFixture, _, d string, _ *IPPauseRequest) {
			_, err := f.st.db.Exec(`INSERT INTO exclusive_logins(id,card_id,device_id,tenant_id,version,state,enc_tokens,created_at,uploaded_at) SELECT 'l',account_id,device_id,tenant_id,1,'active',x'00',1,1 FROM grants WHERE device_id=?`, d)
			exclusiveOK(f.t, err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, u, d, _ := ipShop(t)
			in := f.ask(u, d, IPRegion)
			change(f, u, d, &in)
			got, err := f.st.PauseIP(in)
			if err != nil || got != IPSkipped || len(f.ipHeld(d)) != 0 {
				t.Fatal(got, err, f.ipHeld(d))
			}
		})
	}
	// A client that looks after its own logins can be paused.
	f, u, d, _ := ipShop(t)
	_, err := f.st.db.Exec(`INSERT INTO exclusive_logins(id,card_id,device_id,tenant_id,version,state,enc_tokens,created_at,uploaded_at) SELECT 'l','another',device_id,tenant_id,1,'active',x'00',1,1 FROM grants WHERE device_id=?`, d)
	exclusiveOK(t, err)
	if got := f.pause(u, d, IPRegion); got != IPSkipped {
		t.Fatal("a login to another card counts as well", got)
	}
	exclusiveOK(t, f.st.SetIPClient(d, true))
	if got := f.pause(u, d, IPRegion); got != IPPaused {
		t.Fatal(got)
	}
	exclusiveOK(t, f.st.SetIPClient(d, false))
}

func TestBothRulesHaveToEnd(t *testing.T) {
	f, u, d, _ := ipShop(t)
	f.pause(u, d, IPRegion)
	f.pause(u, d, IPScore)
	if got := f.pause(u, d, IPScore); got != IPSkipped {
		t.Fatal("paused twice", got)
	}
	if free, err := f.st.ResumeIP(d, IPRegion, ""); err != nil || free {
		t.Fatal(free, err)
	}
	if v := f.contact(d, "heartbeat"); !v.IPPaused {
		t.Fatal("went on although the score rule holds it")
	}
	if free, err := f.st.ResumeIP(d, IPScore, ""); err != nil || !free {
		t.Fatal(free, err)
	}
	if free, err := f.st.ResumeIP(d, IPScore, ""); err != nil || free {
		t.Fatal("nothing left to end", free, err)
	}
}

// Letting a user through and switching a rule off take effect at once.
func TestEveryWayBack(t *testing.T) {
	setup := func(t *testing.T) (*shopFixture, string, string, string) {
		f, u, d, _ := ipShop(t)
		d2 := f.device(u)
		f.dispatch()
		exclusiveOK(t, f.st.EnsureExclusiveDeviceGrant(u, d2))
		f.pause(u, d, IPRegion)
		f.pause(u, d2, IPScore)
		if len(f.ipHeld(d)) != 1 || len(f.ipHeld(d2)) != 1 {
			t.Fatal("not paused")
		}
		return f, u, d, d2
	}
	want := func(t *testing.T, f *shopFixture, got []string, devices ...string) {
		t.Helper()
		slices.Sort(got)
		slices.Sort(devices)
		if !slices.Equal(got, devices) {
			t.Fatalf("free %v, want %v", got, devices)
		}
		for _, d := range devices {
			if len(f.ipHeld(d)) != 0 {
				t.Fatal("still paused", d)
			}
		}
	}
	t.Run("pass", func(t *testing.T) {
		f, u, d, d2 := setup(t)
		free, err := f.st.SetIPPass(u, 7, "platform")
		exclusiveOK(t, err)
		want(t, f, free, d, d2)
		f.now = f.now.Add(7 * day)
		if p, err := f.st.IPPasses(); err != nil || len(p) != 0 {
			t.Fatal("outlived its week", p, err)
		}
		f.renewTokens()
		if got := f.pause(u, d, IPRegion); got != IPPaused {
			t.Fatal(got)
		}
		free, err = f.st.SetIPPass(u, 0, "platform")
		exclusiveOK(t, err)
		want(t, f, free, d)
		f.now = f.now.Add(400 * day)
		if p, err := f.st.IPPasses(); err != nil || len(p) != 1 {
			t.Fatal(p, err)
		}
		exclusiveOK(t, f.st.EndIPPass(u, "platform"))
		exclusiveOK(t, f.st.EndIPPass(u, "platform"))
	})
	t.Run("both rules off", func(t *testing.T) {
		f, _, d, d2 := setup(t)
		want(t, f, f.ipRules(IPObserve, IPOff), d, d2)
	})
	t.Run("one rule off", func(t *testing.T) {
		f, _, d, d2 := setup(t)
		want(t, f, f.ipRules(IPObserve, IPPause), d)
		if len(f.ipHeld(d2)) != 1 {
			t.Fatal("the other rule still applies")
		}
	})
	t.Run("other terms", func(t *testing.T) {
		f, _, d, d2 := setup(t)
		r, err := f.st.IPRules()
		exclusiveOK(t, err)
		r.Countries, r.Line = []string{"hk", "RU", "HK"}, 41
		next, free, err := f.st.SetIPRules(r, nil, "platform")
		exclusiveOK(t, err)
		want(t, f, free, d, d2)
		if !slices.Equal(next.Countries, []string{"HK", "RU"}) {
			t.Fatal(next.Countries)
		}
		_, _, err = f.st.SetIPRules(r, nil, "platform")
		wantCode(t, err, "rules_changed")
	})
	t.Run("nobody could judge", func(t *testing.T) {
		f, _, d, d2 := setup(t)
		f.now = f.now.Add(40 * time.Minute)
		exclusiveOK(t, f.st.JudgedIP(d2, IPScore))
		f.now = f.now.Add(20*time.Minute - time.Second)
		if free, err := f.st.ResumeUnjudgedIP(); err != nil || len(free) != 0 {
			t.Fatal(free, err)
		}
		f.now = f.now.Add(time.Second)
		free, err := f.st.ResumeUnjudgedIP()
		exclusiveOK(t, err)
		want(t, f, free, d)
		if len(f.ipHeld(d2)) != 1 {
			t.Fatal("this one could be judged")
		}
	})
}

func TestLimitCountsEveryComputerOnce(t *testing.T) {
	f, u, first, _ := ipShop(t)
	devices := []string{first}
	for range 4 {
		d := f.device(u)
		exclusiveOK(t, f.st.EnsureExclusiveDeviceGrant(u, d))
		devices = append(devices, d)
	}
	pause := func(d string, limit int) IPPauseResult {
		t.Helper()
		in := f.ask(u, d, IPRegion)
		in.Limit = limit
		got, err := f.st.PauseIP(in)
		exclusiveOK(t, err)
		return got
	}
	if pause(devices[0], 2) != IPPaused || pause(devices[1], 2) != IPPaused || pause(devices[2], 2) != IPLimited {
		t.Fatal("the limit is wrong")
	}
	// One that went on still counts, but may be paused again.
	_, err := f.st.ResumeIP(devices[0], IPRegion, "")
	exclusiveOK(t, err)
	if pause(devices[2], 2) != IPLimited || pause(devices[0], 2) != IPPaused {
		t.Fatal("a computer that went on was forgotten")
	}
	// The administrator has seen this one. It takes no room from others.
	exclusiveOK(t, f.st.ConfirmIP([]string{devices[2]}, "platform"))
	if pause(devices[2], 2) != IPPaused || pause(devices[3], 3) != IPPaused || pause(devices[4], 3) != IPLimited {
		t.Fatal("a confirmed computer counted")
	}
	f.now = f.now.Add(time.Hour)
	if pause(devices[4], 1) != IPPaused {
		t.Fatal("an hour later there is room again")
	}
	// The word of the administrator does not last.
	exclusiveOK(t, f.st.ConfirmIP([]string{devices[0]}, "platform"))
	_, err = f.st.ResumeIP(devices[0], IPRegion, "")
	exclusiveOK(t, err)
	f.now = f.now.Add(ipConfirmTTL * time.Second)
	if pause(devices[0], 1) != IPLimited {
		t.Fatal("confirmed for too long")
	}
}

func TestLimitUnderContention(t *testing.T) {
	f, u, _, _ := ipShop(t)
	var devices []string
	for range 8 {
		d := f.device(u)
		exclusiveOK(t, f.st.EnsureExclusiveDeviceGrant(u, d))
		devices = append(devices, d)
	}
	ask := f.ask(u, "", IPRegion)
	ask.Limit = 3
	var wg sync.WaitGroup
	got := make([]IPPauseResult, len(devices))
	for n, d := range devices {
		in := ask
		in.DeviceID = d
		wg.Go(func() { got[n], _ = f.st.PauseIP(in) })
	}
	wg.Wait()
	n := 0
	for _, r := range got {
		if r == IPPaused {
			n++
		}
	}
	if n != 3 {
		t.Fatal(got)
	}
}

func TestIPRulesAreChecked(t *testing.T) {
	f := newShop(t)
	r, err := f.st.IPRules()
	if err != nil || r.Region != IPObserve || r.Score != IPObserve || r.Line != 60 || !slices.Equal(r.Countries, []string{"CN", "HK", "MO"}) {
		t.Fatalf("a new server must only observe: %+v %v", r, err)
	}
	for name, change := range map[string]func(*IPRules){
		"stage": func(r *IPRules) { r.Region = "on" }, "other stage": func(r *IPRules) { r.Score = "" }, "line": func(r *IPRules) { r.Line = 0 }, "high line": func(r *IPRules) { r.Line = 101 },
		"country": func(r *IPRules) { r.Countries = []string{"China"} }, "no country": func(r *IPRules) { r.Region, r.Countries = IPPause, nil },
	} {
		bad := r
		change(&bad)
		if _, _, err := f.st.SetIPRules(bad, nil, "platform"); err == nil {
			t.Error("accepted", name)
		}
	}
}

func TestIPHitsAreWrittenOnce(t *testing.T) {
	f, u, d, _ := ipShop(t)
	c := IPChange{DeviceID: d, TenantID: u, Rule: IPRegion, Country: "CN"}
	for _, hit := range []bool{false, true, true, false, false, true} {
		exclusiveOK(t, f.st.RecordIPHit(c, hit))
	}
	list, err := f.st.IPChanges(t.Context(), u, f.now.Add(-time.Hour), 10)
	exclusiveOK(t, err)
	var kinds []string
	for _, c := range list {
		kinds = append(kinds, c.Kind)
	}
	if fmt.Sprint(kinds) != "[hit clear hit]" {
		t.Fatal(kinds)
	}
	if open, err := f.st.OpenIPHits(); err != nil || !open[[2]string{d, IPRegion}] || len(open) != 1 {
		t.Fatal(open, err)
	}
}

func TestIPMarkTellsNothing(t *testing.T) {
	f := newShop(t)
	a, b := netip.MustParseAddr("203.0.113.7"), netip.MustParseAddr("203.0.113.8")
	if f.st.IPMark(a) == "" || f.st.IPMark(a) != f.st.IPMark(a) || f.st.IPMark(a) == f.st.IPMark(b) {
		t.Fatal("not a mark")
	}
}

// A database of 0.7.0 or 0.7.1 gets the tables, and going back and forth
// between the versions leaves nothing broken. The earlier server knows neither
// the tables nor their content.
func TestIPTablesInAnExistingDatabase(t *testing.T) {
	path := t.TempDir() + "/accts.db"
	v, err := vault.New(make([]byte, 32))
	exclusiveOK(t, err)
	open := func() *Store {
		t.Helper()
		s, err := Open(path, v)
		exclusiveOK(t, err)
		return s
	}
	tables := []string{"ip_exclusions", "ip_uses", "ip_waivers", "ip_clients", "ip_passes", "ip_changes", "ip_holds"}
	s := open()
	_, err = s.CreateTenant(TenantInput{Name: "alice", Username: "alice", Password: "password-123456"}, "platform")
	exclusiveOK(t, err)
	for _, name := range tables {
		_, err := s.db.Exec("DROP TABLE " + name)
		exclusiveOK(t, err)
	}
	exclusiveOK(t, s.Close())
	for range 2 {
		s = open()
		var version, tenants, found int
		exclusiveOK(t, s.db.QueryRow("SELECT (SELECT user_version FROM pragma_user_version),(SELECT count(*) FROM tenants),(SELECT count(*) FROM sqlite_schema WHERE type='table' AND name LIKE 'ip\\_%' ESCAPE '\\')").Scan(&version, &tenants, &found))
		if version != 700 || tenants != 1 || found != len(tables) {
			t.Fatal(version, tenants, found)
		}
		exclusiveOK(t, s.Close())
	}
}

func TestIPOwnLoginBecomesActiveDuringPause(t *testing.T) {
	for _, downgrade := range []bool{false, true} {
		f, u, d, o := ipShop(t)
		if downgrade {
			exclusiveOK(t, f.st.SetIPClient(d, true))
		}
		f.signsIn(ClientLoginOn)
		exclusiveOK(t, f.st.SetDeviceFeatures(u, d, true))
		flow := f.attempt(d, o.CardID)
		if f.pause(u, d, IPRegion) != IPPaused {
			t.Fatal("expected a pause")
		}
		exclusiveOK(t, f.st.SaveDeviceLogin(u, d, o.CardID, flow, f.login(o.CardID, "own", 1)))
		if downgrade {
			if len(f.ipHeld(d)) != 1 {
				t.Fatal("a capable client should retain its pause")
			}
			exclusiveOK(t, f.st.SetIPClient(d, false))
		}
		if len(f.ipHeld(d)) != 0 {
			t.Errorf("unsupported client with own login still paused, downgrade=%t", downgrade)
		}
		if state, _, sealed := f.loginRow(o.CardID, d); state != "active" || !sealed {
			t.Fatal("own login changed")
		}
	}
}

func TestIPPausesCountEpisodesAcrossRules(t *testing.T) {
	f, u, d, _ := ipShop(t)
	for n := 1; n <= 3; n++ {
		f.pause(u, d, IPRegion)
		f.pause(u, d, IPScore)
		counts, err := f.st.IPPausesToday()
		exclusiveOK(t, err)
		if counts[d] != n {
			t.Fatalf("pause %d with two causes counted %d times", n, counts[d])
		}
		_, err = f.st.ResumeIP(d, IPScore, "ok")
		exclusiveOK(t, err)
		_, err = f.st.ResumeIP(d, IPRegion, "ok")
		exclusiveOK(t, err)
	}
}
