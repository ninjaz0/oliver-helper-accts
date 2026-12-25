package agent_test

import (
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// poolUser is a computer of a user who gets their account from the administrator
// or the pool, without a choice.
type poolUser struct {
	*exclusiveGateway
	t              *testing.T
	tenant         string
	in             store.TenantInput
	account, other string
	device         string
}

func newPoolUser(t *testing.T, mode string) *poolUser {
	t.Helper()
	g, _ := newIdleGateway(t)
	p := &poolUser{exclusiveGateway: g, t: t}
	g.app.running.Store(true)
	g.run(t)
	g.ctx = t.Context()
	account := func(name string) string {
		id, _, _, err := g.db.UpsertAccount(store.AccountUpsertInput{Label: name, Email: name + "@example.test", ChatGPTAccountID: name, ChatGPTUserID: name,
			ATExpiresAt: time.Now().Add(240 * time.Hour).Unix(), Bundle: vault.TokenBundle{AccessToken: "at-" + name, RefreshToken: "secret-" + name, ChatGPTAccountID: name}})
		p.must(err)
		return id
	}
	a, b := account("first"), account("second")
	p.in = store.TenantInput{Name: "pool", Username: "pool", Password: "password-managed-1", MaxDevices: 2, MaxSharedGrants: 1, Mode: &store.TenantModeConfig{AccessMode: mode}}
	if mode == store.AccessSingle {
		p.in.Mode.SingleAccountID = a
	} else {
		pool, err := g.db.CreatePool("pool", "", []string{a, b}, "platform")
		p.must(err)
		p.in.Pools = []store.TenantPoolInput{{PoolID: pool}}
	}
	var err error
	p.tenant, err = g.db.CreateTenant(p.in, "platform")
	p.must(err)
	p.in.Password = ""
	g.call(t, "login", `{"username":"pool","password":"password-managed-1"}`)
	g.call(t, "set_hosting_intent", `{"intent":"auto"}`)
	g.call(t, "connect", "")
	p.until("does not host", func() bool { return p.hosts("") })
	access, err := g.db.GetTenantAccess(p.tenant)
	p.must(err)
	p.account, p.other = a, b
	if access.TargetAccountID() == b {
		p.account, p.other = b, a
	}
	p.device = g.core.Snapshot().Config.DeviceID
	p.until("ChatGPT stays closed", g.app.running.Load)
	g.app.quits.Store(0)
	g.app.opens.Store(0)
	return p
}

func (p *poolUser) must(err error) {
	p.t.Helper()
	if err != nil {
		p.t.Fatal(err)
	}
}

func (p *poolUser) until(what string, ok func() bool) {
	p.t.Helper()
	for until := time.Now().Add(15 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(until) {
			s := p.core.Snapshot()
			p.t.Fatalf("%s: state=%s error=%q account=%s phase=%s", what, s.ConnectionState, s.LastError, s.Grant.AccountID, s.Lifecycle.DesktopPhase)
		}
		p.core.TriggerGrantsRefresh()
	}
}

// hosts reports whether an account is in use, any if it is empty.
func (p *poolUser) hosts(account string) bool {
	raw, _ := readLive(p.path)
	s := p.core.Snapshot()
	return hostedLogin(raw) && s.ConnectionState == "online" && !s.Grant.OfflineWiped && (account == "" || s.Grant.AccountID == account)
}

func (p *poolUser) own() bool { raw, _ := readLive(p.path); return string(raw) == p.personal }

// away does something while the computer has no network.
func (p *poolUser) away(do func()) {
	p.t.Helper()
	p.between.Store(&noServer)
	p.hub.DisconnectWithCode(p.device, hub.CloseCodeServerClosing, "gone", nil)
	p.until("still connected", func() bool { return p.core.Snapshot().ConnectionState == "reconnecting" })
	do()
	p.sched.SyncTenantDevices(p.t.Context(), p.tenant)
	p.between.Store(nil)
}

func (p *poolUser) move() {
	p.t.Helper()
	if p.in.Mode.AccessMode == store.AccessSingle {
		p.in.Mode.SingleAccountID = p.other
		p.must(p.db.UpdateTenant(p.tenant, p.in, "platform"))
		return
	}
	p.must(p.db.SetTenantCurrentAccount(p.tenant, p.account, p.other, "platform"))
}

// The user gets another account while the computer is away. Its login goes back as
// soon as the computer hears of that, and hosting goes on with the new one.
func TestAccountChangedWhileAway(t *testing.T) {
	for _, mode := range []string{store.AccessSingle, store.AccessPoolManaged} {
		t.Run(mode, func(t *testing.T) {
			p := newPoolUser(t, mode)
			p.away(p.move)
			p.until("does not go on", func() bool { return p.hosts(p.other) && p.app.running.Load() })
			if quits, opens := p.app.quits.Load(), p.app.opens.Load(); quits != 1 || opens != 1 {
				t.Fatal("closed and opened ChatGPT", quits, opens)
			}
		})
	}
}

// The address of the computer is no good at the same time. The new account waits
// until the pause is over.
func TestAccountChangedDuringAPause(t *testing.T) {
	p := newPoolUser(t, store.AccessSingle)
	rules, err := p.db.IPRules()
	p.must(err)
	rules.Score = store.IPPause
	rules, _, err = p.db.SetIPRules(rules, nil, "platform")
	p.must(err)
	p.away(func() {
		got, err := p.db.PauseIP(store.IPPauseRequest{DeviceID: p.device, TenantID: p.tenant, Rule: store.IPScore, Score: 41, Mark: "m", Version: rules.Version, Limit: -1})
		if err != nil || got != store.IPPaused {
			t.Fatal(got, err)
		}
		p.move()
	})
	p.until("keeps the login", p.own)
	p.until("does not hear of the pause", func() bool { return p.core.Snapshot().Pause != nil })
	for range 60 {
		p.core.TriggerGrantsRefresh()
		time.Sleep(20 * time.Millisecond)
	}
	if !p.own() || p.core.Snapshot().ConnectionState == "online" {
		t.Fatal("hosts during the pause", p.core.Snapshot().ConnectionState)
	}
	if ok, err := p.db.ResumeIP(p.device, store.IPScore, "score"); err != nil || !ok {
		t.Fatal(ok, err)
	}
	p.until("does not go on after the pause", func() bool { return p.hosts(p.other) })
}

// Everything else ends hosting as before: nobody but the person starts it again.
func TestGrantEndedWhileAway(t *testing.T) {
	for name, end := range map[string]func(*poolUser){
		"revoked by the administrator": func(p *poolUser) {
			_, _, err := p.db.ReleaseGrant(p.core.Snapshot().Grant.GrantID, "", true, "platform")
			p.must(err)
		},
		"stopped for this computer": func(p *poolUser) { p.move(); p.must(p.db.StopDispatch(p.device)) },
		"no account any more": func(p *poolUser) {
			p.must(p.db.SetTenantCurrentAccount(p.tenant, p.account, "", "platform"))
		},
		"user suspended": func(p *poolUser) { p.in.Status = "suspended"; p.must(p.db.UpdateTenant(p.tenant, p.in, "platform")) },
	} {
		t.Run(name, func(t *testing.T) {
			p := newPoolUser(t, store.AccessPoolManaged)
			p.away(func() { end(p) })
			p.until("keeps the login", p.own)
			for range 60 {
				p.core.TriggerGrantsRefresh()
				time.Sleep(20 * time.Millisecond)
			}
			if !p.own() || p.core.Snapshot().ConnectionState == "online" {
				t.Fatal("hosts by itself", p.core.Snapshot().ConnectionState)
			}
		})
	}
	t.Run("stopped by the person since", func(t *testing.T) {
		p := newPoolUser(t, store.AccessSingle)
		p.app.running.Store(false)
		p.away(func() {
			p.move()
			p.call(t, "stop_hosting", `{}`)
		})
		p.until("keeps the login", p.own)
		for range 60 {
			p.core.TriggerGrantsRefresh()
			time.Sleep(20 * time.Millisecond)
		}
		if !p.own() || p.core.Snapshot().Lifecycle.Intent != "stopped" {
			t.Fatal("hosts by itself")
		}
	})
}
