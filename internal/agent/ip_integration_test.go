package agent_test

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/egress"
	"github.com/ninjaz0/oliver-helper-accts/internal/egressstore"
	"github.com/ninjaz0/oliver-helper-accts/internal/geoip"
	"github.com/ninjaz0/oliver-helper-accts/internal/ipwatch"
	"github.com/ninjaz0/oliver-helper-accts/internal/server"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/testutil"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

const (
	goodExit = "8.8.8.8"
	badExit  = "223.5.5.5"
)

// ipTrial is a real computer in front of a real server that pauses it by the
// address that the entry sees.
type ipTrial struct {
	*exclusiveGateway
	entry   *egressEntry
	ids     []string
	score   atomic.Int64 // of every address
	console *http.Client
	mute    chan struct{} // the service that knows it answers once this is closed
	own     string        // the login of the user, as it was last written
}

// newIPTrial builds one. It must not run in parallel, what follows may. set
// changes the computer before it runs, or is nil.
func newIPTrial(t *testing.T, set func(*agent.Core)) *ipTrial {
	t.Helper()
	return ipTrialOn(t, set, func() (*exclusiveGateway, []string) { return newIdleGateway(t, "first") })
}

func ipTrialOn(t *testing.T, set func(*agent.Core), gateway func() (*exclusiveGateway, []string)) *ipTrial {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var upstream atomic.Pointer[url.URL]
	p := &ipTrial{mute: make(chan struct{}), entry: newEgressEntry(t, "127.0.0.1:0", goodExit, &upstream)}
	geo := filepath.Join(t.TempDir(), "geo.mmdb")
	check(os.WriteFile(geo, testutil.BuildMMDB(testutil.MMDBFile{Built: time.Now().Add(-24 * time.Hour), Records: map[string]testutil.MMDBPlace{
		"223.5.5.0/24":        {ISO: "CN", Country: testutil.NamesZH("中国", "China")},
		"8.8.8.0/24":          {ISO: "US", Country: testutil.NamesZH("美国", "United States")},
		"2001:4860:4860::/48": {ISO: "US", Country: testutil.NamesZH("美国", "United States")},
	}}), 0o600))
	places := geoip.Open(geo, nil)
	t.Cleanup(places.Close)
	source, err := server.ParseEgressSource("X-Exit-Source", "127.0.0.1")
	check(err)
	var db *store.Store
	history, err := egressstore.Open(filepath.Join(t.TempDir(), "egress.db"), egressstore.Config{Locate: places.Lookup,
		Active: func(ctx context.Context, ids []string) (map[string]bool, error) { return db.ActiveDevices(ctx, ids) }})
	check(err)
	t.Cleanup(func() { history.Close() })
	gatewayConfig = func(c *server.Config) {
		c.Egress = &server.EgressConfig{Store: history, Geo: places, Source: source, Entries: map[egress.Family]string{egress.V4: p.entry.URL},
			CheckTLS: &tls.Config{RootCAs: p.entry.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs}}
		// Two samples make a series.
		c.IP = &server.IPConfig{Source: p, Timing: ipwatch.Timing{Region: time.Second, Score: time.Second, Use: time.Second, Resume: time.Second, ResumeAgain: time.Second}}
	}
	defer func() { gatewayConfig = nil }()
	p.exclusiveGateway, p.ids = gateway()
	// A login that says whose it is, like the ones that ChatGPT writes.
	p.personal = personalLogin("personal", "personal-rt")
	check(os.WriteFile(p.path, []byte(p.personal), 0o600))
	db, p.own = p.db, p.personal
	main, err := url.Parse(p.server.URL)
	check(err)
	upstream.Store(main)
	p.entry.Config.Handler.(*httputil.ReverseProxy).Transport = p.server.Client().Transport
	rules, err := db.IPRules()
	check(err)
	rules.Region, rules.Score = store.IPPause, store.IPOff
	_, _, err = db.SetIPRules(rules, nil, "platform")
	check(err)

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for _, run := range []func(context.Context){p.srv.RunEgress, p.srv.RunIPWatch, p.srv.RunIPRelease} {
		wg.Go(func() { run(ctx) })
	}
	t.Cleanup(func() { cancel(); wg.Wait() })
	if set != nil {
		set(p.core)
	}
	p.run(t)
	p.ctx = t.Context()
	return p
}

// Ready and Check stand in for the service that knows the scores.
func (p *ipTrial) Ready() bool { return true }

func (p *ipTrial) Check(ctx context.Context, a netip.Addr) (egressstore.Lookup, error) {
	if p.score.Load() == 0 {
		select {
		case <-ctx.Done():
			return egressstore.Lookup{}, ctx.Err()
		case <-p.mute:
		}
	}
	score := int(p.score.Load())
	return egressstore.Lookup{Addr: a, Source: "test", Score: &score, DataAt: time.Now(), Raw: []byte("{}")}, nil
}

// scores has the score judged instead of the region.
func (p *ipTrial) scores(t *testing.T, score int64) {
	t.Helper()
	p.score.Store(score)
	rules, err := p.db.IPRules()
	if err == nil {
		rules.Region, rules.Score = store.IPOff, store.IPPause
		_, _, err = p.db.SetIPRules(rules, nil, "platform")
	}
	if err != nil {
		t.Fatal(err)
	}
	p.judging(t)
}

func personalLogin(user, refresh string) string {
	claims := `{"email":"` + user + `@example.test","https://api.openai.com/auth":{"chatgpt_account_id":"` + user + `","chatgpt_user_id":"user-` + user + `"}}`
	id := "e30." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".sig"
	return `{"auth_mode":"chatgpt","tokens":{"id_token":"` + id + `","access_token":"personal-at","refresh_token":"` + refresh + `","account_id":"` + user + `"}}`
}

// pool signs in as a user of the pool, with a fixed account or a chosen one.
func (p *ipTrial) pool(t *testing.T, single bool) {
	t.Helper()
	id, _, _, err := p.db.UpsertAccount(store.AccountUpsertInput{Label: "fixture", Email: "pool@example.test", ChatGPTAccountID: "cg", ChatGPTUserID: "user",
		ATExpiresAt: time.Now().Add(9 * time.Hour).Unix(), Bundle: vault.TokenBundle{AccessToken: "at-pool", RefreshToken: "secret-pool", ChatGPTAccountID: "cg"}})
	if err != nil {
		t.Fatal(err)
	}
	mode := &store.TenantModeConfig{AccessMode: store.AccessPoolFree}
	if single {
		mode = &store.TenantModeConfig{AccessMode: store.AccessSingle, SingleAccountID: id}
	}
	if _, err = p.db.CreateTenant(store.TenantInput{Name: "pool", Username: "pool", Password: "password-managed-1", MaxDevices: 2, Mode: mode}, "platform"); err != nil {
		t.Fatal(err)
	}
	p.call(t, "login", `{"username":"pool","password":"password-managed-1"}`)
	p.call(t, "set_hosting_intent", `{"intent":"auto"}`)
	params := ""
	if !single {
		grant, _, err := p.db.CreateShareGrant(id, p.device(), "", 600, "platform")
		if err != nil {
			t.Fatal(err)
		}
		params = `{"grantId":"` + grant.ID + `"}`
	}
	p.call(t, "connect", params)
}

// admin does what the console does.
func (p *ipTrial) admin(t *testing.T, method, path, body string) {
	t.Helper()
	if p.console == nil {
		p.console = p.server.Client()
		jar, err := cookiejar.New(nil)
		if err != nil {
			t.Fatal(err)
		}
		p.console = &http.Client{Transport: p.console.Transport, Jar: jar}
		p.admin(t, "POST", "/api/auth/login", `{"key":"admin-fixture-12345678901234567"}`)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, p.server.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := p.console.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(res.Body)
		t.Fatal(method, path, res.StatusCode, string(raw))
	}
}

// briefly has a paused computer connect again while the server takes it for one
// that still has the login, so that it is confirmed for ten seconds only.
func (p *ipTrial) briefly(t *testing.T) {
	t.Helper()
	was := p.hub.Current(p.device()).ID
	p.hub.DisconnectWithCode(p.device(), 1013, "trial", nil)
	for until := time.Now().Add(15 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if err := p.db.RecordClientPresence(p.device(), "installed"); err != nil {
			t.Fatal(err)
		}
		if now := p.hub.Current(p.device()); now.ID != was && now.Activated {
			return
		}
		if time.Now().After(until) {
			t.Fatal("does not connect again")
		}
	}
}

func (p *ipTrial) device() string { return p.core.Snapshot().Config.DeviceID }

func (p *ipTrial) disk(t *testing.T) string {
	t.Helper()
	raw, err := readLive(p.path)
	switch text := string(raw); {
	case err != nil && !os.IsNotExist(err):
		t.Fatal(err)
	case text == p.own:
		return "own"
	case strings.Contains(text, "secret-"):
		t.Fatal("real refresh token delivered")
	case strings.Contains(text, "at-first") || strings.Contains(text, "at-pool"):
		return "hosted"
	case text != "" && strings.Contains(text, "personal"):
		t.Fatal("the own login was changed: ", text)
	}
	return "none"
}

func (p *ipTrial) until(t *testing.T, what, disk string, limit time.Duration) {
	t.Helper()
	from := time.Now()
	for p.disk(t) != disk {
		if time.Since(from) > limit {
			s := p.core.Snapshot()
			record, _ := os.ReadFile(agent.ProcessLog(p.dir, "agent").Path)
			t.Fatalf("%s: the disk has %s, want %s. state=%s status=%q error=%q phase=%q ChatGPT: closed %d, opened %d. Its log:\n%s", what, p.disk(t), disk,
				s.ConnectionState, s.View.StatusText, s.LastError, s.Lifecycle.DesktopPhase, p.app.quits.Load(), p.app.opens.Load(), record)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Logf("%s: %s after %.1fs", what, disk, time.Since(from).Seconds())
}

// says waits until the window shows a status and a notice.
func (p *ipTrial) says(t *testing.T, status, notice string) agent.DesktopNotice {
	t.Helper()
	for until := time.Now().Add(25 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		v := p.core.Snapshot().View
		for _, n := range v.Notices {
			if v.StatusText == status && n.Text == notice {
				return n
			}
		}
		if time.Now().After(until) {
			t.Fatalf("the window says %q %+v", v.StatusText, v.Notices)
		}
	}
}

func (p *ipTrial) stays(t *testing.T, what, disk string, d time.Duration) {
	t.Helper()
	for from := time.Now(); time.Since(from) < d; time.Sleep(50 * time.Millisecond) {
		if got := p.disk(t); got != disk {
			t.Fatalf("%s: the disk has %s after %.1fs, want %s", what, got, time.Since(from).Seconds(), disk)
		}
	}
}

func (p *ipTrial) waitHold(t *testing.T, want bool) {
	t.Helper()
	for until := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		holds, err := p.db.IPHoldsOf(p.device())
		if err != nil {
			t.Fatal(err)
		}
		if (len(holds) > 0) == want {
			return
		}
		if time.Now().After(until) {
			t.Fatal("paused is not", want)
		}
	}
}

// renewOwn writes a newer login of the same user, as ChatGPT does now and then.
func (p *ipTrial) renewOwn(t *testing.T) {
	t.Helper()
	p.write(t, personalLogin("personal", "personal-rt-2"))
}

func (p *ipTrial) write(t *testing.T, own string) {
	t.Helper()
	p.own = own
	if err := os.WriteFile(p.path, []byte(p.own), 0o600); err != nil {
		t.Fatal(err)
	}
}

// judging waits for the self-check of the entry, five seconds after the start.
// Before that every address is good enough.
func (p *ipTrial) judging(t *testing.T) {
	t.Helper()
	for until := time.Now().Add(15 * time.Second); p.entry.requests.Load() == 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("the entry was never checked")
		}
	}
	time.Sleep(500 * time.Millisecond)
}

// pausedByAddress pauses a computer that has the login, and checks what is left.
func (p *ipTrial) pausedByAddress(t *testing.T) {
	t.Helper()
	p.entry.source.Store(badExit)
	p.waitHold(t, true)
	p.until(t, "paused", "own", 60*time.Second)
	p.says(t, "已暂停", "当前 IP 在中国大陆。换到支持的地区后自动恢复。")
	if g, err := p.db.GetActiveGrantForDevice(p.device()); err != nil || g == nil {
		t.Fatal("the grant is gone", err)
	}
	if active, err := p.db.ActiveDevices(t.Context(), []string{p.device()}); err != nil || !active[p.device()] {
		t.Fatal("the computer was signed out", err)
	}
}

// The login of the user comes back in every situation that a computer can be
// in, byte for byte, and the hosted one returns with a good address.
func TestPausedByAddressKeepsTheOwnLogin(t *testing.T) {
	if testing.Short() {
		t.Skip("takes about a minute")
	}
	// The clock for terms lags behind the other one, on Windows by up to 16 ms.
	// Whichever sees the end of a confirmation first, the login has to go.
	lagging := func(c *agent.Core) {
		from := time.Now()
		c.Steady = func() time.Time { return from.Add(time.Since(from) * 98 / 100) }
	}
	scenarios := []struct {
		name string
		run  func(t *testing.T, p *ipTrial)
	}{
		{"one clock lags", func(t *testing.T, p *ipTrial) {
			p.signIn(t, p.ids[0])
			p.until(t, "start", "hosted", 15*time.Second)
			p.pausedByAddress(t)
		}},
		// Each new connection must not give the computer its seconds again.
		{"the connection keeps breaking", func(t *testing.T, p *ipTrial) { p.keepsBreaking(t) }},
		{"one clock lags and the connection keeps breaking", func(t *testing.T, p *ipTrial) { p.keepsBreaking(t) }},
		{"ChatGPT is closed", func(t *testing.T, p *ipTrial) {
			p.signIn(t, p.ids[0])
			p.until(t, "start", "hosted", 15*time.Second)
			p.pausedByAddress(t)
			p.stays(t, "still paused", "own", 12*time.Second)
			// The login of the user is renewed. That one is kept from now on.
			p.renewOwn(t)
			p.entry.source.Store(goodExit)
			p.until(t, "good address", "hosted", 30*time.Second)
			p.pausedByAddress(t)
		}},
		{"an administrator steps in", func(t *testing.T, p *ipTrial) {
			p.signIn(t, p.ids[0])
			p.until(t, "start", "hosted", 15*time.Second)
			p.pausedByAddress(t)
			// Let through by hand, then not any more.
			p.admin(t, "PUT", "/api/admin/ip/passes/"+p.tenant, `{"days":1}`)
			p.until(t, "let through", "hosted", 30*time.Second)
			p.stays(t, "let through", "hosted", 12*time.Second)
			p.admin(t, "DELETE", "/api/admin/ip/passes/"+p.tenant, "")
			p.pausedByAddress(t)
			// The rule is switched off.
			rules, err := p.db.IPRules()
			if err != nil {
				t.Fatal(err)
			}
			rules.Region = store.IPObserve
			raw, _ := json.Marshal(rules)
			p.admin(t, "PUT", "/api/admin/ip/rules", string(raw))
			p.until(t, "rule off", "hosted", 30*time.Second)
			p.stays(t, "rule off", "hosted", 12*time.Second)
		}},
		// A confirmation of seconds is still running when the pause ends. It must
		// not take the login away once more.
		{"let through before it rests", func(t *testing.T, p *ipTrial) {
			p.app.running.Store(true)
			p.signIn(t, p.ids[0])
			p.until(t, "start", "hosted", 15*time.Second)
			quits := p.app.quits.Load()
			p.entry.source.Store(badExit)
			p.waitHold(t, true)
			p.briefly(t)
			p.admin(t, "PUT", "/api/admin/ip/passes/"+p.tenant, `{"days":1}`)
			p.stays(t, "let through", "hosted", 14*time.Second)
			if n := p.app.quits.Load() - quits; n != 0 {
				t.Fatal("closed ChatGPT", n, "times")
			}
		}},
		{"let through as soon as it rests", func(t *testing.T, p *ipTrial) {
			p.signIn(t, p.ids[0])
			p.until(t, "start", "hosted", 15*time.Second)
			p.pausedByAddress(t)
			p.briefly(t)
			p.admin(t, "PUT", "/api/admin/ip/passes/"+p.tenant, `{"days":1}`)
			p.until(t, "let through", "hosted", 30*time.Second)
			p.stays(t, "let through", "hosted", 14*time.Second)
		}},
		{"ChatGPT is open", func(t *testing.T, p *ipTrial) {
			p.app.running.Store(true)
			p.signIn(t, p.ids[0])
			p.until(t, "start", "hosted", 15*time.Second)
			restarts := func(what string, want int32) {
				t.Helper()
				for until := time.Now().Add(15 * time.Second); p.app.opens.Load() < want || !p.app.running.Load(); time.Sleep(20 * time.Millisecond) {
					if time.Now().After(until) {
						t.Fatalf("%s: ChatGPT was opened %d times, want %d", what, p.app.opens.Load(), want)
					}
				}
				time.Sleep(2 * time.Second)
				if quits, opens := p.app.quits.Load(), p.app.opens.Load(); quits != want || opens != want {
					t.Fatalf("%s: closed ChatGPT %d times and opened it %d times, want %d", what, quits, opens, want)
				}
			}
			restarts("start", 1)
			p.pausedByAddress(t)
			restarts("paused", 2)
			p.stays(t, "still paused", "own", 12*time.Second)
			restarts("still paused", 2)
			p.entry.source.Store(goodExit)
			p.until(t, "good address", "hosted", 30*time.Second)
			restarts("good address", 3)
		}},
		{"ChatGPT for Windows is open", func(t *testing.T, p *ipTrial) {
			p.app.running.Store(true)
			p.app.cannotAsk.Store(true)
			p.signIn(t, p.ids[0])
			p.until(t, "start", "hosted", 15*time.Second)
			p.pausedByAddress(t)
			p.entry.source.Store(goodExit)
			p.waitHold(t, false)
			// A running task may not be interrupted: this waits for the user.
			p.stays(t, "ChatGPT still open", "own", 5*time.Second)
			text := "IP 已合格。ChatGPT 未退出，请先处理它的提示。"
			if runtime.GOOS == "windows" {
				text = "IP 已合格。恢复会重启 ChatGPT，运行中的任务会中断。"
			}
			if n := p.says(t, "待退出", text); n.ActionLabel != "恢复" || n.Action != "retry_desktop" || !p.core.Snapshot().View.PauseOver {
				t.Fatalf("%+v", n)
			}
			p.call(t, "retry_desktop", "")
			p.until(t, "the button", "hosted", 30*time.Second)
			// And without the button, by closing it.
			p.pausedByAddress(t)
			p.entry.source.Store(goodExit)
			p.waitHold(t, false)
			p.app.running.Store(false)
			p.until(t, "ChatGPT was closed", "hosted", 30*time.Second)
		}},
		{"ChatGPT refuses to quit", func(t *testing.T, p *ipTrial) {
			p.app.running.Store(true)
			p.signIn(t, p.ids[0])
			p.until(t, "start", "hosted", 15*time.Second)
			p.app.refuse.Store(true)
			p.entry.source.Store(badExit)
			p.waitHold(t, true)
			time.Sleep(25 * time.Second)
			p.disk(t) // either login, but no other content
			p.app.refuse.Store(false)
			p.app.running.Store(false)
			p.pausedByAddress(t)
			p.entry.source.Store(goodExit)
			p.until(t, "good address", "hosted", 30*time.Second)
		}},
		{"the connection breaks", func(t *testing.T, p *ipTrial) {
			p.signIn(t, p.ids[0])
			p.until(t, "start", "hosted", 15*time.Second)
			p.entry.source.Store(badExit)
			p.waitHold(t, true)
			p.hub.DisconnectWithCode(p.device(), 1013, "trial", nil)
			p.pausedByAddress(t)
			p.entry.source.Store(goodExit)
			p.until(t, "good address", "hosted", 30*time.Second)
		}},
		{"a pool account", func(t *testing.T, p *ipTrial) {
			p.app.running.Store(true)
			p.pool(t, true)
			p.until(t, "start", "hosted", 15*time.Second)
			p.pausedByAddress(t)
			// Signing out during the pause leaves the own login alone.
			p.call(t, "logout", "")
			p.stays(t, "signed out", "own", 3*time.Second)
		}},
		{"a chosen pool account", func(t *testing.T, p *ipTrial) {
			p.pool(t, false)
			p.until(t, "start", "hosted", 15*time.Second)
			p.pausedByAddress(t)
			p.entry.source.Store(goodExit)
			p.until(t, "good address", "hosted", 30*time.Second)
		}},
		{"bad from the start", func(t *testing.T, p *ipTrial) {
			p.judging(t)
			p.entry.source.Store(badExit)
			p.pool(t, true)
			p.stays(t, "nothing is delivered", "own", 15*time.Second)
			// ChatGPT renews the login of the user meanwhile.
			p.renewOwn(t)
			p.entry.source.Store(goodExit)
			p.until(t, "good address", "hosted", 30*time.Second)
			p.pausedByAddress(t)
		}},
		{"choosing a card with a bad address", func(t *testing.T, p *ipTrial) {
			p.judging(t)
			p.entry.source.Store(badExit)
			p.call(t, "login", `{"username":"demo","password":"password-managed-1"}`)
			p.call(t, "set_hosting_intent", `{"intent":"auto"}`)
			time.Sleep(6 * time.Second) // the first sample
			if _, err := p.core.Call(p.ctx, "set_exclusive_current", json.RawMessage(`{"id":"`+p.ids[0]+`"}`)); err == nil || !strings.Contains(err.Error(), "当前 IP 在中国大陆") {
				t.Fatal(err)
			}
			p.stays(t, "refused", "own", 3*time.Second)
			p.entry.source.Store(goodExit)
			time.Sleep(6 * time.Second)
			p.call(t, "set_exclusive_current", `{"id":"`+p.ids[0]+`"}`)
			p.until(t, "good address", "hosted", 15*time.Second)
		}},
		{"another account of their own", func(t *testing.T, p *ipTrial) {
			p.signIn(t, p.ids[0])
			p.until(t, "start", "hosted", 15*time.Second)
			p.pausedByAddress(t)
			p.write(t, personalLogin("personal-other", "personal-rt-3"))
			p.entry.source.Store(goodExit)
			p.waitHold(t, false)
			// Whether to give that one up again is for the user to say.
			p.stays(t, "kept", "own", 8*time.Second)
			p.call(t, "resolve_conflict", `{"action":"keep_local"}`)
			p.call(t, "set_hosting_intent", `{"intent":"auto"}`)
			p.call(t, "set_exclusive_current", `{"id":"`+p.ids[0]+`"}`)
			p.until(t, "chosen again", "hosted", 15*time.Second)
			p.pausedByAddress(t)
		}},
		{"signing in with a low score", func(t *testing.T, p *ipTrial) {
			p.app.running.Store(true)
			p.scores(t, 41)
			p.signIn(t, p.ids[0])
			p.says(t, "已暂停", "停用时 IP 评分 41，低于 60。换 IP 后自动恢复。")
			p.stays(t, "nothing is installed", "own", 5*time.Second)
			pause := p.core.Snapshot().View.Pause
			if p.app.quits.Load() != 0 || pause == nil || !pause.CanContinue || pause.CardID != p.ids[0] {
				t.Fatal(p.app.quits.Load(), pause)
			}
			raw, _ := json.Marshal(map[string]any{"cardId": pause.CardID, "heldAt": pause.HeldAt})
			p.call(t, "ip_continue", string(raw))
			p.until(t, "went on", "hosted", 20*time.Second)
		}},
		{"signing in while nobody knows the score", func(t *testing.T, p *ipTrial) {
			p.scores(t, 0)
			p.signIn(t, p.ids[0])
			p.until(t, "handed out all the same", "hosted", 12*time.Second)
			// The answer comes in the end.
			p.score.Store(41)
			close(p.mute)
			p.until(t, "paused by the rule", "own", 60*time.Second)
			p.says(t, "已暂停", "停用时 IP 评分 41，低于 60。换 IP 后自动恢复。")
		}},
		// Last: it starts the background service again, with the settings of
		// the environment that the latest trial left behind.
		{"the computer restarts", func(t *testing.T, p *ipTrial) {
			p.signIn(t, p.ids[0])
			p.until(t, "start", "hosted", 15*time.Second)
			p.pausedByAddress(t)
			if err := p.core.ShutdownLocal(t.Context()); err != nil {
				t.Fatal(err)
			}
			core, err := agent.NewCore(p.dir, []string{filepath.Dir(p.path)})
			if err != nil {
				t.Fatal(err)
			}
			core.DesktopRunning, core.Desktop, core.HostMode = p.app.running.Load, agent.NewDesktopManager(p.app), "background"
			p.core = core
			p.run(t)
			p.stays(t, "after the restart", "own", 12*time.Second)
			p.entry.source.Store(goodExit)
			p.until(t, "good address", "hosted", 30*time.Second)
		}},
	}
	trials := make([]*ipTrial, len(scenarios))
	for n, sc := range scenarios {
		var set func(*agent.Core)
		if strings.HasPrefix(sc.name, "one clock lags") {
			set = lagging
		}
		trials[n] = newIPTrial(t, set)
	}
	for n, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			t.Parallel()
			p := trials[n]
			p.ctx = t.Context()
			sc.run(t, p)
			if raw, err := readLive(p.path); err != nil || len(raw) == 0 {
				t.Fatal("no login on disk", err)
			}
		})
	}
}
