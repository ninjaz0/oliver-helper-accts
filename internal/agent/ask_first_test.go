package agent_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/server"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// watchedApp is a ChatGPT that remembers with which login it was opened.
type watchedApp struct {
	simulatedApp
	path string
	mu   sync.Mutex
	seen []string // "own" or "hosted" for each time it was opened
}

func hostedLogin(raw []byte) bool {
	return strings.Contains(string(raw), vault.PlaceholderRefreshToken)
}

func (a *watchedApp) Relaunch(apps []agent.DesktopApp) error {
	raw, _ := readLive(a.path)
	who := "own"
	if hostedLogin(raw) {
		who = "hosted"
	}
	a.mu.Lock()
	a.seen = append(a.seen, who)
	a.mu.Unlock()
	return a.simulatedApp.Relaunch(apps)
}

func (a *watchedApp) opened() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return strings.Join(a.seen, ",")
}

// The kinds of accounts. The server allows a different silence for each.
const (
	kindServer = "exclusive, login on the server"
	kindOwn    = "exclusive, login on the computer"
	kindShare  = "share"
	kindRental = "rental"
)

var allKinds = []string{kindServer, kindOwn, kindShare, kindRental}

func silence(kind string) time.Duration {
	return map[string]time.Duration{kindServer: 30 * time.Minute, kindShare: 30 * time.Minute, kindRental: 2 * time.Minute, kindOwn: 24 * time.Hour}[kind]
}

// desk is a computer that hosts an account while ChatGPT runs.
type desk struct {
	*exclusiveGateway
	t       *testing.T
	app     *watchedApp
	windows bool
	account string
	device  string
	set     atomic.Int64 // what somebody added to the clock
	slept   atomic.Int64 // time that also passes on the server
	openai  string
}

// awakeClock is the one that does not count sleep, see night.
var awakeClock = func() time.Duration { return 0 }

func (d *desk) prepare(c *agent.Core) {
	c.DesktopRunning = d.app.running.Load
	c.Desktop = agent.NewDesktopManager(d.app)
	c.Desktop.Debounce = 400 * time.Millisecond // like the real one
	c.HostMode = "background"
	c.Now = func() time.Time { return time.Now().Add(time.Duration(d.set.Load() + d.slept.Load())) }
	c.NowMono = time.Now
	uptime := func() time.Duration { return time.Hour + time.Since(testsBegan) + time.Duration(d.slept.Load()) }
	c.Steady = agent.SteadyClock(c.Now, uptime)
	agent.Uptime(c, uptime)
	c.AskFirst = 2 * time.Second
	agent.AwakeClock(c, awakeClock)
	if d.openai != "" {
		c.OpenAI.AuthBaseURL, c.OpenAI.ChatGPTBaseURL = d.openai, d.openai
	}
}

func newDesk(t *testing.T, kind string, windows bool) *desk {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	gatewayConfig = func(c *server.Config) { c.ContactGrace = 30 * time.Minute }
	defer func() { gatewayConfig = nil }()
	d := &desk{t: t, windows: windows}
	var signin *signinGateway
	switch kind {
	case kindOwn:
		signin = newSigninGateway(t)
		d.exclusiveGateway, d.openai = signin.exclusiveGateway, signin.openai.URL
	default:
		d.exclusiveGateway, _ = newIdleGateway(t)
	}
	if kind == kindServer {
		d.account = d.addCard(t, "first", 5)
	}
	d.app = &watchedApp{path: d.path}
	d.app.running.Store(true)
	d.app.cannotAsk.Store(windows)
	d.prepare(d.core)
	d.run(t)
	d.ctx = t.Context()
	switch kind {
	case kindOwn:
		d.account = signin.sell("first", 5)
		signin.login()
		signin.signIn(d.account, "first")
		d.call(t, "set_hosting_intent", `{"intent":"auto"}`)
		d.call(t, "set_exclusive_current", `{"id":"`+d.account+`"}`)
	case kindServer:
		d.signIn(t, d.account)
	default:
		d.tenant = addUser(t, filepath.Join(d.data, "gateway.db"), "pooled", "password-managed-1", store.UserKindPool)
		in := store.AccountUpsertInput{Label: "pooled", ChatGPTAccountID: "cg", ChatGPTUserID: "user", ATExpiresAt: time.Now().Add(240 * time.Hour).Unix(),
			Bundle: vault.TokenBundle{AccessToken: "at-first", RefreshToken: "secret-first", ChatGPTAccountID: "cg"}}
		if kind == kindRental {
			in.DispatchMode = store.GrantLease
		}
		id, _, _, err := d.db.UpsertAccount(in)
		must(err)
		d.account = id
		d.call(t, "login", `{"username":"pooled","password":"password-managed-1"}`)
		create := d.db.CreateShareGrantTerm
		if kind == kindRental {
			create = d.db.CreateRentalGrantTerm
		}
		g, _, err := create(id, d.core.Snapshot().Config.DeviceID, "", store.GrantTerm{Minutes: 5 * 24 * 60}, "platform")
		must(err)
		d.call(t, "set_hosting_intent", `{"intent":"auto"}`)
		d.call(t, "connect", `{"grantId":"`+g.ID+`"}`)
	}
	d.hosts()
	d.waitAck(t, d.account)
	d.device = d.core.Snapshot().Config.DeviceID
	d.until("ChatGPT is open", func() bool { return d.app.running.Load() && d.core.Snapshot().Lifecycle.DesktopPhase == "" })
	d.app.quits.Store(0)
	d.app.opens.Store(0)
	d.app.mu.Lock()
	d.app.seen = nil
	d.app.mu.Unlock()
	return d
}

func (d *desk) until(what string, ok func() bool) {
	d.t.Helper()
	for until := time.Now().Add(20 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(until) {
			s := d.core.Snapshot()
			raw, _ := readLive(d.path)
			d.t.Fatalf("%s: state=%s phase=%s error=%s hosted=%v closed=%d opened=%s", what, s.ConnectionState, s.Lifecycle.DesktopPhase, s.LastError, hostedLogin(raw), d.app.quits.Load(), d.app.opened())
		}
	}
}

func (d *desk) onDisk() bool { raw, _ := readLive(d.path); return hostedLogin(raw) }

// hosts waits until the account is in use and confirmed.
func (d *desk) hosts() {
	d.t.Helper()
	d.until("does not host", func() bool {
		s := d.core.Snapshot()
		return s.ConnectionState == "online" && s.Lifecycle.Phase == "active" && s.Lifecycle.DesktopPhase == "" && d.onDisk() && d.app.running.Load()
	})
}

func (d *desk) own() {
	d.t.Helper()
	d.until("the own login is not back", func() bool {
		raw, _ := readLive(d.path)
		return string(raw) == d.personal
	})
}

// untouched makes sure that nobody noticed anything.
func (d *desk) untouched() {
	d.t.Helper()
	d.hosts()
	time.Sleep(700 * time.Millisecond)
	d.hosts()
	if d.app.quits.Load() != 0 || d.app.opens.Load() != 0 {
		d.t.Fatalf("closed ChatGPT %d times, opened it with: %s", d.app.quits.Load(), d.app.opened())
	}
}

// sleep suspends the computer. Its connection is gone afterwards, and the server
// has noticed that.
func (d *desk) sleep(t time.Duration) {
	d.hub.DisconnectWithCode(d.device, hub.CloseCodeServerClosing, "gone", nil)
	d.offset.Add(int64(t))
	d.slept.Add(int64(t))
}

func (d *desk) answer(h http.HandlerFunc) {
	if h == nil {
		d.between.Store(nil)
		return
	}
	d.between.Store(&h)
}

var noServer http.HandlerFunc = func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }

// offline cuts the computer off for a time that it does not sleep through.
func (d *desk) offline(t time.Duration) {
	d.t.Helper()
	d.answer(noServer)
	d.hub.DisconnectWithCode(d.device, hub.CloseCodeServerClosing, "gone", nil)
	d.until("still connected", func() bool { return d.core.Snapshot().ConnectionState == "reconnecting" })
	d.offset.Add(int64(t))
	d.slept.Add(int64(t))
}

func everywhere(t *testing.T, kinds []string, test func(t *testing.T, kind string, windows bool)) {
	for _, kind := range kinds {
		for _, windows := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, windows=%v", kind, windows), func(t *testing.T) { test(t, kind, windows) })
		}
	}
}

// Sleep, however long, does not close ChatGPT as long as the grant is good.
func TestSleepLeavesChatGPTAlone(t *testing.T) {
	everywhere(t, allKinds, func(t *testing.T, kind string, windows bool) {
		d := newDesk(t, kind, windows)
		for _, nap := range []time.Duration{time.Minute, 10 * time.Minute, 2 * time.Hour, 25 * time.Hour} {
			d.sleep(nap)
			time.Sleep(300 * time.Millisecond)
			d.untouched()
		}
	})
}

// night chooses the clock of Windows or of the others for a computer that is
// about to start. tells: Windows says how long the computer was awake. It does not
// if that goes on in modern standby.
func night(t *testing.T, windows, tells bool) {
	undo := agent.MonoSleeps(windows)
	awakeClock = func() time.Duration { return 0 }
	if tells {
		awakeClock = func() time.Duration { return time.Hour + time.Since(testsBegan) }
	}
	t.Cleanup(func() { undo(); awakeClock = func() time.Duration { return 0 } }) // after the computer has ended
}

// With its lid closed a Mac wakes up by itself every quarter of an hour, for a few
// seconds and often without a network. These moments must not add up until the
// login is taken back during the night.
func TestShortWakesDuringANightLeaveChatGPTAlone(t *testing.T) {
	everywhere(t, []string{kindServer, kindRental}, func(t *testing.T, kind string, windows bool) {
		night(t, windows, true)
		d := newDesk(t, kind, windows)
		d.answer(noServer)
		for range 14 {
			d.sleep(16 * time.Minute)
			time.Sleep(400 * time.Millisecond)
			if s := d.core.Snapshot(); !d.onDisk() || s.Lifecycle.DesktopPhase != "" {
				t.Fatal("took the login back at night", s.Lifecycle.DesktopPhase)
			}
		}
		// In the morning the network needs a moment as well.
		d.sleep(16 * time.Minute)
		time.Sleep(time.Second)
		d.answer(nil)
		d.untouched()
	})
}

// If there are too many of these moments for Windows, the login waits for ChatGPT
// to quit. Nobody closes that, and hosting goes on by itself afterwards.
func TestTooManyWakesLeaveChatGPTOpenOnWindows(t *testing.T) {
	night(t, true, false)
	d := newDesk(t, kindServer, true)
	d.answer(noServer)
	waits := func() bool { return d.core.Snapshot().Lifecycle.DesktopPhase == "waiting_cleanup" }
	for i := 0; i < 20 && !waits(); i++ {
		d.sleep(16 * time.Minute)
		time.Sleep(400 * time.Millisecond)
	}
	d.until("asks without end", waits)
	d.answer(nil)
	for range 40 {
		d.core.TriggerGrantsRefresh()
		time.Sleep(50 * time.Millisecond)
	}
	if n := d.app.quits.Load(); n != 0 || !d.app.running.Load() || !d.onDisk() {
		t.Fatalf("closed ChatGPT %d times, hosted=%v", n, d.onDisk())
	}
	d.app.running.Store(false) // its user quits it
	d.until("does not host again", func() bool { return d.core.Snapshot().ConnectionState == "online" && d.onDisk() })
	if n := d.app.quits.Load(); n != 0 {
		t.Fatalf("closed ChatGPT %d times", n)
	}
}

// The time that is set on the computer says nothing about the grant.
func TestClockChangesLeaveChatGPTAlone(t *testing.T) {
	everywhere(t, allKinds, func(t *testing.T, kind string, windows bool) {
		d := newDesk(t, kind, windows)
		for _, by := range []time.Duration{-50 * time.Millisecond, -time.Second, -3 * time.Hour, 26 * time.Hour, 48 * time.Hour} {
			d.set.Add(int64(by))
			time.Sleep(250 * time.Millisecond)
			if s := d.core.Snapshot(); s.ConnectionState != "online" {
				t.Fatalf("%v: lost the connection: %s %s", by, s.ConnectionState, s.LastError)
			}
		}
		d.untouched()
	})
}

// A proxy, the sign-in page of a network or a protection service can say what
// they want. So can a server that has trouble.
func TestAnswersOfOthersLeaveChatGPTAlone(t *testing.T) {
	say := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status); _, _ = w.Write([]byte(body)) }
	}
	for name, h := range map[string]http.HandlerFunc{
		"no network": noServer, "sign-in page": say(200, "<html>Wi-Fi</html>"), "redirect": func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/login", 302) },
		"401": say(401, `{"error":"proxy"}`), "403": say(403, "blocked"), "404": say(404, "404 page not found"), "407": say(407, ""), "500": say(500, ""), "502": say(502, ""), "503": say(503, ""),
	} {
		t.Run(name, func(t *testing.T) {
			d := newDesk(t, kindServer, false)
			d.answer(h)
			d.hub.DisconnectWithCode(d.device, hub.CloseCodeServerClosing, "gone", nil)
			d.until("still connected", func() bool { return d.core.Snapshot().ConnectionState != "online" })
			time.Sleep(2500 * time.Millisecond)
			if !d.onDisk() || d.app.quits.Load() != 0 {
				t.Fatal("took the login back", d.core.Snapshot().ConnectionState, d.core.Snapshot().LastError)
			}
			d.answer(nil)
			d.untouched()
		})
	}
	t.Run("error on the stream", func(t *testing.T) {
		d := newDesk(t, kindServer, false)
		d.hub.Send(d.device, hub.ServerMessage{Type: "error", Error: "x"})
		time.Sleep(300 * time.Millisecond)
		d.untouched()
	})
}

// Without the server the login goes once its time is over. If it returns right
// afterwards, ChatGPT closes once and never shows the own login.
func TestReturnAfterTheLimitRestartsOnce(t *testing.T) {
	everywhere(t, allKinds, func(t *testing.T, kind string, windows bool) {
		d := newDesk(t, kind, windows)
		d.offline(silence(kind) + time.Minute)
		if windows {
			// It cannot ask about running tasks, so it stays open, and the login too.
			d.until("no cleanup waits", func() bool { return d.core.Snapshot().Lifecycle.DesktopPhase == "waiting_cleanup" })
			d.answer(nil)
			for i := 0; i < 400 && d.core.Snapshot().ConnectionState != "online"; i++ {
				d.core.TriggerGrantsRefresh()
				time.Sleep(20 * time.Millisecond)
			}
			d.hosts()
			if d.app.opens.Load() != 0 {
				t.Fatal("restarted ChatGPT", d.app.opened())
			}
			return
		}
		d.own()
		d.answer(nil)
		d.hosts()
		if d.app.quits.Load() != 1 || d.app.opened() != "hosted" {
			t.Fatalf("closed %d times, opened with: %s", d.app.quits.Load(), d.app.opened())
		}
	})
}

// ChatGPT for the Mac may refuse to close, for example because of unsent work or
// an error message. The login is still there when the server answers again.
func TestRefusedQuitKeepsTheLogin(t *testing.T) {
	d := newDesk(t, kindServer, false)
	d.app.refuse.Store(true)
	d.offline(31 * time.Minute)
	d.until("no cleanup waits", func() bool { return d.core.Snapshot().Lifecycle.DesktopPhase == "waiting_cleanup" })
	asked := d.app.quits.Load()
	d.answer(nil)
	for i := 0; i < 400 && d.core.Snapshot().ConnectionState != "online"; i++ {
		d.core.TriggerGrantsRefresh()
		time.Sleep(20 * time.Millisecond)
	}
	d.hosts()
	time.Sleep(500 * time.Millisecond)
	if d.app.quits.Load() != asked || d.app.opens.Load() != 0 {
		t.Fatal("asked ChatGPT to close again")
	}
}

// The server renewed the login while the computer slept. Only the file changes.
func TestRenewedLoginDuringSleep(t *testing.T) {
	d := newDesk(t, kindServer, false)
	d.answer(noServer)
	d.sleep(time.Hour)
	card, err := d.db.Exclusive(d.account)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.db.SaveExclusiveLogin(d.account, card.Generation, store.AccountUpsertInput{Email: "first@example.test", PlanType: "pro", ChatGPTAccountID: d.account, ChatGPTUserID: d.account,
		ATExpiresAt: time.Now().Add(240 * time.Hour).Unix(), Bundle: vault.TokenBundle{AccessToken: "at-first-renewed", RefreshToken: "secret-first-2", ChatGPTAccountID: d.account}, SourceKind: "login", Actor: "platform"}); err != nil {
		t.Fatal(err)
	}
	d.answer(nil)
	d.until("the old tokens stay", func() bool { raw, _ := readLive(d.path); return strings.Contains(string(raw), "at-first-renewed") })
	d.untouched()
}

// If the server stays away, ChatGPT opens again with the own login.
func TestOwnLoginAfterTheLimit(t *testing.T) {
	d := newDesk(t, kindServer, false)
	d.offline(31 * time.Minute)
	d.until("ChatGPT stays closed", func() bool { return d.app.opened() == "own" })
	d.own()
}

// What the server decided meanwhile counts as soon as the computer is back, and
// a term that is over does not wait for any answer.
func TestDecisionsDuringAnAbsence(t *testing.T) {
	everywhere(t, allKinds, func(t *testing.T, kind string, windows bool) {
		d := newDesk(t, kind, windows)
		d.answer(noServer)
		d.sleep(time.Minute)
		if _, err := d.db.RevokeDevice(d.device, "", "", "platform"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(300 * time.Millisecond)
		if d.app.quits.Load() != 0 {
			t.Fatal("ended before the server could say so")
		}
		d.answer(nil)
		d.own()
		d.until("ChatGPT stays closed", func() bool { return d.app.opened() == "own" })
		if d.app.quits.Load() != 1 {
			t.Fatal("closed", d.app.quits.Load())
		}
	})
	t.Run("another card", func(t *testing.T) {
		d := newDesk(t, kindServer, false)
		second := d.addCard(t, "second", 5)
		d.answer(noServer)
		d.sleep(time.Minute)
		if err := d.db.SetExclusiveCurrent(d.tenant, d.device, second, "platform"); err != nil {
			t.Fatal(err)
		}
		d.answer(nil)
		d.until("the other card is not in use", func() bool { return d.core.Snapshot().Grant.AccountID == second })
		d.hosts()
		if d.app.quits.Load() != 1 || d.app.opened() != "hosted" {
			t.Fatalf("closed %d times, opened with: %s", d.app.quits.Load(), d.app.opened())
		}
	})
	t.Run("no card is left", func(t *testing.T) {
		d := newDesk(t, kindServer, false)
		d.answer(noServer)
		d.sleep(6 * 24 * time.Hour)
		d.own()
		d.until("ChatGPT stays closed", func() bool { return d.app.opened() == "own" })
	})
	t.Run("the term is over", func(t *testing.T) {
		d := newDesk(t, kindOwn, false)
		d.core.AskFirst = time.Hour // nobody waits for that
		d.answer(noServer)
		d.sleep(6 * 24 * time.Hour)
		d.own()
	})
}

// crash ends the program without a chance to do anything, and starts it again.
func (d *desk) crash(meanwhile func()) {
	d.t.Helper()
	keep := d.t.TempDir()
	home := filepath.Dir(d.path)
	copyState(d.t, d.dir, filepath.Join(keep, "dir"))
	copyState(d.t, home, filepath.Join(keep, "home"))
	running := d.app.running.Swap(false)
	if err := d.core.ShutdownLocal(d.t.Context()); err != nil {
		d.t.Fatal(err)
	}
	copyState(d.t, filepath.Join(keep, "dir"), d.dir)
	copyState(d.t, filepath.Join(keep, "home"), home)
	d.app.running.Store(running)
	d.app.quits.Store(0)
	if meanwhile != nil {
		meanwhile()
	}
	c, err := agent.NewCore(d.dir, []string{home})
	if err != nil {
		d.t.Fatal(err)
	}
	d.prepare(c)
	d.core = c
	d.run(d.t)
	d.ctx = d.t.Context()
}

func TestCrashLeavesChatGPTAlone(t *testing.T) {
	everywhere(t, allKinds, func(t *testing.T, kind string, windows bool) {
		d := newDesk(t, kind, windows)
		d.crash(nil)
		d.untouched()
		// A power cut lasts longer.
		d.crash(func() { d.sleep(5 * time.Hour) })
		d.untouched()
	})
	t.Run("without a network", func(t *testing.T) {
		d := newDesk(t, kindServer, false)
		d.crash(func() { d.answer(noServer) })
		d.own()
		d.answer(nil)
		d.hosts()
		if d.app.quits.Load() != 1 || d.app.opened() != "hosted" {
			t.Fatalf("closed %d times, opened with: %s", d.app.quits.Load(), d.app.opened())
		}
	})
	t.Run("revoked meanwhile", func(t *testing.T) {
		d := newDesk(t, kindServer, false)
		d.crash(func() { _, _ = d.db.RevokeDevice(d.device, "", "", "platform") })
		d.own()
	})
}

// The same login that comes again is not written again.
func TestSameLoginIsNotWrittenAgain(t *testing.T) {
	d := newDesk(t, kindServer, false)
	before, err := os.Stat(d.path)
	if err != nil {
		t.Fatal(err)
	}
	d.sleep(time.Minute)
	time.Sleep(200 * time.Millisecond)
	d.untouched()
	after, _ := os.Stat(d.path)
	if !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("wrote the login file again")
	}
}

// The database of the server fails while the computer moves on to another card.
// The old card is over then, but ChatGPT still restarts only once.
func TestServerFailureDuringAChangeOfCards(t *testing.T) {
	d := newDesk(t, kindServer, false)
	second := d.addCard(t, "second", 5)
	db, err := sql.Open("sqlite", filepath.Join(d.data, "gateway.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TRIGGER fail_contact BEFORE UPDATE OF last_seen_at ON devices BEGIN SELECT RAISE(ABORT, 'disk failure'); END"); err != nil {
		t.Fatal(err)
	}
	if err := d.db.SetExclusiveCurrent(d.tenant, d.device, second, "platform"); err != nil {
		t.Fatal(err)
	}
	d.until("the failure was not met", func() bool { return d.core.Snapshot().ConnectionState != "online" })
	if _, err := db.Exec("DROP TRIGGER fail_contact"); err != nil {
		t.Fatal(err)
	}
	d.until("the other card is not in use", func() bool { return d.core.Snapshot().Grant.AccountID == second })
	d.hosts()
	if d.app.quits.Load() != 1 || d.app.opened() != "hosted" {
		t.Fatalf("closed %d times, opened with: %s", d.app.quits.Load(), d.app.opened())
	}
}

// An update or an orderly restart of the service in the middle of a check goes on
// with it. Only after a crash nobody knows how much of the time was used.
func TestRestartDuringCheck(t *testing.T) {
	for _, how := range []string{"update", "update right after a start", "orderly end", "orderly end right after a start"} {
		t.Run(how, func(t *testing.T) {
			// Set only while no core runs: a running one reads it.
			old := agent.Build
			t.Cleanup(func() { agent.Build = old })
			if strings.HasPrefix(how, "update") {
				agent.Build = "720"
			}
			d := newDesk(t, kindServer, false)
			d.answer(noServer)
			checks := func() {
				t.Helper()
				d.until("no check", func() bool {
					raw, _ := readLive(filepath.Join(d.dir, "lifecycle.json"))
					return strings.Contains(string(raw), "checkSpent")
				})
			}
			if strings.HasSuffix(how, "start") {
				d.crash(nil)
			} else {
				d.sleep(time.Hour)
			}
			checks()
			if strings.HasPrefix(how, "update") {
				app := filepath.Join(d.dir, "Test.app")
				raw, _ := json.Marshal(map[string]any{"force": true, "record": agent.UpdateRecord{HostPID: os.Getpid(), HelperPID: os.Getpid(), App: app, Stage: agent.StagePath(app, 730),
					Kept: agent.StagePath(app, 730), FromBuild: 720, Build: 730, FromVersion: "0.7.2", Version: "0.7.3", Nonce: "nonce", Phase: agent.UpdatePrepared}})
				out, err := d.core.Call(t.Context(), "prepare_update", raw)
				if r, _ := out.(agent.PrepareUpdateResult); err != nil || !r.Hosting {
					t.Fatal("hosting would end", err)
				}
			}
			if err := d.core.ShutdownLocal(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := agent.ClearUpdateRecord(d.dir); err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(how, "update") {
				agent.Build = "730"
			}
			d.answer(nil)
			c, err := agent.NewCore(d.dir, []string{filepath.Dir(d.path)})
			if err != nil {
				t.Fatal(err)
			}
			d.prepare(c)
			d.core = c
			d.run(t)
			d.ctx = t.Context()
			d.untouched()
		})
	}
}
