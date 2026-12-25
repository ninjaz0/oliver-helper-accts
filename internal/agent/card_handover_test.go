package agent_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// holdRenewal has the next renewal wait after OpenAI has replaced the refresh
// token, and before the computer hears of the new one.
func (g *restingGateway) holdRenewal() (used <-chan struct{}, answer func()) {
	begun, gate := make(chan struct{}, 9), make(chan struct{})
	hold := func(w http.ResponseWriter, r *http.Request, inner http.Handler) {
		if r.URL.Path != "/oauth/token" {
			inner.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		inner.ServeHTTP(rec, r)
		begun <- struct{}{}
		<-gate
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}
	g.openai.between.Store(&hold)
	answer = sync.OnceFunc(func() { close(gate) })
	g.t.Cleanup(answer) // or the server never closes when a test ends before that
	return begun, answer
}

func (g *restingGateway) later(d time.Duration) {
	g.skew.Store(int64(d))
	g.offset.Store(int64(d))
}

// issued counts what OpenAI has given out: the sign-ins and the renewals.
func (g *restingGateway) issued() int {
	g.openai.mu.Lock()
	defer g.openai.mu.Unlock()
	return g.openai.n
}

func (g *restingGateway) version2() bool {
	v, _ := g.file(g.id)
	own, err := g.db.OwnLogins(g.id)
	return v == 2 && err == nil && len(own) == 1 && own[0].Version == 2
}

// restart begins again with what is on the disk.
func (g *restingGateway) restart() {
	g.t.Helper()
	core, err := agent.NewCore(g.dir, []string{filepath.Dir(g.path)})
	g.must(err)
	core.DesktopRunning, core.Desktop, core.HostMode = g.app.running.Load, agent.NewDesktopManager(g.app), "background"
	core.OpenAI.AuthBaseURL, core.OpenAI.ChatGPTBaseURL = g.openai.URL, g.openai.URL
	core.Now, core.NowMono, core.Steady = g.core.Now, g.core.NowMono, g.core.Steady
	agent.ShowsPage(core, g.page)
	g.core = core
	g.run(g.t)
	g.ctx = g.t.Context()
}

// over ends the pause the way the server does, which also delivers again.
func (g *restingGateway) over() {
	g.t.Helper()
	g.resume()
	g.sched.SyncGrantTerms([]string{g.device()})
}

const renewalDue = 7*24*time.Hour + time.Hour

// halfway begins a renewal and stops it halfway.
func (g *restingGateway) halfway() (answer func()) {
	g.t.Helper()
	used, answer := g.holdRenewal()
	g.later(renewalDue)
	g.core.TriggerGrantsRefresh()
	select {
	case <-used:
	case <-time.After(8 * time.Second):
		g.t.Fatal("no renewal")
	}
	return answer
}

// A renewal uses the old refresh token up. Whatever happens meanwhile, the new
// one must end up on this computer and on the server.
func TestRenewalUnderWay(t *testing.T) {
	if testing.Short() {
		t.Skip("takes about half a minute")
	}
	t.Run("paused", func(t *testing.T) {
		g := newRestingGateway(t)
		answer := g.halfway()
		g.pause()
		g.until("the pause does not arrive", func() bool { return g.core.Snapshot().Pause != nil })
		answer()
		g.until("lost the renewed login", g.version2)
		g.rests()
		g.over()
		g.slow("does not come back", func(agent.LocalSnapshot) bool { return g.installed("one") })
		if g.issued() != 2 || g.openai.open() != 1 {
			t.Fatal("issued", g.issued(), "open", g.openai.open())
		}
	})
	t.Run("the program ends", func(t *testing.T) {
		g := newRestingGateway(t)
		answer := g.halfway()
		ended := make(chan error, 1)
		go func() { ended <- g.core.ShutdownLocal(context.Background()) }()
		time.Sleep(300 * time.Millisecond)
		select {
		case <-ended:
			t.Fatal("ended without the renewed login")
		default:
		}
		g.cut.Store(true) // it cannot tell the server any more
		answer()
		g.must(<-ended)
		if v, _ := g.file(g.id); v != 2 {
			t.Fatal("lost the renewed login", v)
		}
		g.cut.Store(false)
		g.restart()
		g.until("the server does not get it", g.version2)
		g.until("does not come back", func() bool { return g.installed("one") })
		if g.issued() != 2 || g.openai.open() != 1 {
			t.Fatal("issued", g.issued(), "open", g.openai.open())
		}
	})
	t.Run("revoked", func(t *testing.T) {
		g := newRestingGateway(t)
		answer := g.halfway()
		g.revokeDevice(true)
		g.slow("the own login is not back", func(agent.LocalSnapshot) bool { return g.disk() == g.personal })
		answer()
		g.stays(g.personal, 2*time.Second)
		// The server only knows the login before, which this one has replaced.
		g.until("nobody revokes the renewed login", func() bool { return g.openai.open() == 0 })
		g.login()
		g.until("keeps the login of the revoked computer", func() bool { v, _ := g.file(g.id); return v == 0 })
		g.signIn(g.id, "one")
		g.host(g.id)
		g.slow("does not host again", func(agent.LocalSnapshot) bool { return g.installed("one") })
		if v, _ := g.file(g.id); v != 1 || g.issued() != 3 {
			t.Fatal("not the new login", v, g.issued())
		}
	})
}

// Ending the program in the middle of a renewal would lose the login: OpenAI has
// replaced it already. So whoever ends it waits, for longer than usual, and the
// report to the server is left for the next time.
func TestProgramEndsDuringARenewal(t *testing.T) {
	if testing.Short() {
		t.Skip("takes ten seconds")
	}
	g := newRestingGateway(t)
	answer := g.halfway()
	if !g.core.Renewing() {
		t.Fatal("not renewing")
	}
	timer := time.AfterFunc(7*time.Second, answer)
	defer timer.Stop()
	from := time.Now()
	if err := g.core.ShutdownLocal(context.Background()); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(from); took < 6*time.Second || took > 14*time.Second || g.core.Renewing() {
		t.Fatal("ended after", took, g.core.Renewing())
	}
	if v, _ := g.file(g.id); v != 2 {
		t.Fatal("lost the renewed login", v)
	}
	g.restart()
	g.until("the server does not get it", g.version2)
	if g.issued() != 2 || g.openai.open() != 1 {
		t.Fatal("not one good login", g.issued(), g.openai.open())
	}
}

// needsFullDisk goes first in a test that uses fullDisk.
func needsFullDisk(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs a folder that nobody can write to")
	}
}

// fullDisk keeps the program from saving a login.
func (g *restingGateway) fullDisk() (undo func()) {
	g.t.Helper()
	dir := filepath.Join(g.dir, "logins")
	g.must(os.Chmod(dir, 0o500))
	undo = func() { _ = os.Chmod(dir, 0o700) }
	g.t.Cleanup(undo)
	return undo
}

// The renewed login cannot be saved here, and the answer of the server gets lost.
// That does not say that the server has not got it: it may be the only copy.
func TestRenewedLoginThatOnlyTheServerHas(t *testing.T) {
	needsFullDisk(t)
	g := newRestingGateway(t)
	answer := g.halfway()
	undo := g.fullDisk()
	var reports atomic.Int32
	lose := func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if !strings.HasSuffix(r.URL.Path, "/exclusive/login/tokens") {
			next.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(httptest.NewRecorder(), r)
		reports.Add(1)
		panic(http.ErrAbortHandler)
	}
	g.tamper.Store(&lose)
	answer()
	g.until("not reported", func() bool { return reports.Load() > 0 && !g.core.Renewing() })
	time.Sleep(300 * time.Millisecond)
	own, err := g.db.OwnLogins(g.id)
	g.must(err)
	if len(own) != 1 || own[0].Version != 2 || g.openai.open() != 1 {
		t.Fatal("revoked the login that the server has", len(own), g.openai.open())
	}
	undo()
	g.tamper.Store(nil)
	g.until("the computer does not get it back", g.version2)
	if g.issued() != 2 || g.openai.open() != 1 {
		t.Fatal("not one good login", g.issued(), g.openai.open())
	}
}

// Without a copy on the disk the login is only safe once the server has it.
func TestProgramEndsWhileOnlyTheServerCanSaveALogin(t *testing.T) {
	needsFullDisk(t)
	if testing.Short() {
		t.Skip("takes ten seconds")
	}
	g := newRestingGateway(t)
	answer := g.halfway()
	g.fullDisk()
	reached, gate := make(chan struct{}, 1), make(chan struct{})
	hold := func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if strings.HasSuffix(r.URL.Path, "/exclusive/login/tokens") {
			reached <- struct{}{}
			<-gate
		}
		next.ServeHTTP(w, r)
	}
	g.tamper.Store(&hold)
	answer()
	<-reached
	open := sync.OnceFunc(func() { close(gate) })
	defer open()
	time.AfterFunc(7*time.Second, open)
	if !g.core.Renewing() {
		t.Error("the program may end")
	}
	if err := g.core.ShutdownLocal(context.Background()); err != nil {
		t.Fatal(err)
	}
	if own, err := g.db.OwnLogins(g.id); err != nil || len(own) != 1 || own[0].Version != 2 {
		t.Fatal("lost the renewed login", err)
	}
}

// An update ends the program too. It comes again later, and nothing is renewed
// once it has begun.
func TestUpdateWaitsForARenewal(t *testing.T) {
	old := agent.Build
	t.Cleanup(func() { agent.Build = old })
	agent.Build = "730"
	g := newRestingGateway(t)
	app := filepath.Join(g.dir, "Test.app")
	update := func(force bool) error {
		raw, _ := json.Marshal(map[string]any{"force": force, "record": agent.UpdateRecord{HostPID: os.Getpid(), HelperPID: os.Getpid(), App: app, Stage: agent.StagePath(app, 740),
			Kept: agent.StagePath(app, 740), FromBuild: 730, Build: 740, FromVersion: "0.7.3", Version: "0.7.4", Nonce: "nonce", Phase: agent.UpdatePrepared}})
		_, err := g.core.Call(t.Context(), "prepare_update", raw)
		return err
	}
	answer := g.halfway()
	if err := update(false); err == nil || err.Error() != agent.ErrUpdateBusy.Error() {
		t.Fatal("does not wait", err)
	}
	time.AfterFunc(time.Second, answer)
	from := time.Now()
	g.must(update(true))
	if took := time.Since(from); took < 800*time.Millisecond || took > 5*time.Second {
		t.Fatal("waited for", took)
	}
	if v, _ := g.file(g.id); v != 2 {
		t.Fatal("lost the renewed login", v)
	}
	g.later(3 * renewalDue)
	g.core.TriggerGrantsRefresh()
	time.Sleep(time.Second)
	if g.issued() != 2 {
		t.Fatal("renewed a login during the update")
	}
	g.must(g.core.ShutdownLocal(context.Background()))
}

// The computer renewed its login, could not tell the server, and was off until
// the new access token had ended as well.
func TestRenewalReportedTooLate(t *testing.T) {
	g := newRestingGateway(t)
	answer := g.halfway()
	g.unplug()
	answer()
	g.until("not kept", func() bool { g.unplug(); v, _ := g.file(g.id); return v == 2 && g.busy.Load() == 0 })
	g.later(renewalDue + 11*24*time.Hour)
	g.cut.Store(false)
	g.slow("lost the login", func(agent.LocalSnapshot) bool {
		g.core.TriggerGrantsRefresh()
		v, _ := g.file(g.id)
		if v == 0 {
			t.Fatal("threw the login away")
		}
		// It has the new login first and tells the server right afterwards.
		own, err := g.db.OwnLogins(g.id)
		return v == 3 && g.installed("one") && err == nil && len(own) == 1 && own[0].Version == 3
	})
	own, err := g.db.OwnLogins(g.id)
	g.must(err)
	if len(own) != 1 || own[0].Version != 3 || g.issued() != 3 || g.openai.open() != 1 {
		t.Fatal("not one good login", len(own), g.issued(), g.openai.open())
	}
}

// The computer falls asleep while it reports the renewed login, and the report
// arrives when the access token in it has ended.
func TestRenewalReportSleeps(t *testing.T) {
	g := newRestingGateway(t)
	var once sync.Once
	sleep := func(r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/exclusive/login/tokens") {
			once.Do(func() { g.later(renewalDue + 11*24*time.Hour) })
		}
	}
	g.asked.Store(&sleep)
	answer := g.halfway()
	answer()
	g.slow("lost the login", func(agent.LocalSnapshot) bool {
		g.core.TriggerGrantsRefresh()
		v, _ := g.file(g.id)
		if v == 0 {
			t.Fatal("threw the login away")
		}
		// It has the new login first and tells the server right afterwards.
		own, err := g.db.OwnLogins(g.id)
		return v == 3 && g.installed("one") && err == nil && len(own) == 1 && own[0].Version == 3
	})
	if own, err := g.db.OwnLogins(g.id); err != nil || len(own) != 1 || own[0].Version != 3 || g.openai.open() != 1 {
		t.Fatal("not one good login", own, err, g.openai.open())
	}
}

// Whatever refuses the report of a renewed login, this computer has the only
// copy. It goes only if the server says that the login is over.
func TestRenewedLoginOutlivesRefusals(t *testing.T) {
	refuse := func(g *restingGateway, times int32, status int, kind, body string) *atomic.Int32 {
		seen := new(atomic.Int32)
		f := func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.HasSuffix(r.URL.Path, "/exclusive/login/tokens") || seen.Add(1) > times {
				return false
			}
			w.Header().Set("Content-Type", kind)
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
			return true
		}
		g.instead.Store(&f)
		return seen
	}
	for name, tc := range map[string]struct {
		status     int
		kind, body string
	}{
		"tokens that have ended":   {400, "application/json", `{"error":"登录信息不完整或已过期，请重新登录"}`},
		"a gateway":                {403, "text/html", "<html>blocked</html>"},
		"a wrong way":              {404, "text/html", "<html>not found</html>"},
		"a refusal without a code": {409, "application/json", `{"error":"状态冲突"}`},
	} {
		t.Run(name, func(t *testing.T) {
			g := newRestingGateway(t)
			seen := refuse(g, 2, tc.status, tc.kind, tc.body)
			answer := g.halfway()
			answer()
			g.slow("the server does not get it", func(agent.LocalSnapshot) bool {
				g.core.TriggerGrantsRefresh()
				if v, _ := g.file(g.id); seen.Load() > 0 && v != 2 {
					t.Fatal("threw the login away", v)
				}
				return g.version2()
			})
			if seen.Load() < 3 || g.issued() != 2 || g.openai.open() != 1 {
				t.Fatal("not one good login", seen.Load(), g.issued(), g.openai.open())
			}
		})
	}
	t.Run("the login is over", func(t *testing.T) {
		g := newRestingGateway(t)
		seen := refuse(g, 1<<30, 503, "text/html", "later")
		answer := g.halfway()
		answer()
		g.slow("not reported", func(agent.LocalSnapshot) bool { g.core.TriggerGrantsRefresh(); return seen.Load() > 0 })
		own, err := g.db.OwnLogins(g.id)
		g.must(err)
		g.must(g.db.EndDeviceLogin(g.id, own[0].ID, "platform"))
		g.slow("keeps a login that is over", func(agent.LocalSnapshot) bool {
			g.core.TriggerGrantsRefresh()
			v, _ := g.file(g.id)
			return v == 0 && g.openai.open() == 0
		})
	})
}

// Every refusal makes the computer read its state, and every state makes it
// report. That must not turn into an endless rush, whatever is refused.
func TestRefusedReportsSlowDown(t *testing.T) {
	for name, tc := range map[string]struct {
		status      int
		body, fetch string
	}{
		"refused":                       {409, `{"error":"状态冲突"}`, ""},
		"server in trouble":             {503, "later", ""},
		"newer version does not arrive": {409, `{"error":"x","code":"login_outdated"}`, `{"error":"x","code":"card_fault"}`},
	} {
		t.Run(name, func(t *testing.T) {
			g := newRestingGateway(t)
			var reports atomic.Int32
			var works atomic.Bool
			f := func(w http.ResponseWriter, r *http.Request) bool {
				body := ""
				switch {
				case works.Load():
				case strings.HasSuffix(r.URL.Path, "/exclusive/login/tokens"):
					reports.Add(1)
					body = tc.body
				case strings.HasSuffix(r.URL.Path, "/exclusive/login/fetch"):
					body = tc.fetch
				}
				if body == "" {
					return false
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(body))
				return true
			}
			g.instead.Store(&f)
			answer := g.halfway()
			answer()
			g.until("not reported", func() bool { return reports.Load() > 0 })
			for range 40 { // each of them would lead to a report
				g.core.TriggerGrantsRefresh()
				time.Sleep(50 * time.Millisecond)
			}
			// At once, then after 1, 2 and 4 seconds.
			if n := reports.Load(); n < 2 || n > 3 {
				t.Fatalf("reported %d times", n)
			}
			if v, _ := g.file(g.id); v != 2 {
				t.Fatal("threw the login away", v)
			}
			works.Store(true)
			g.slow("the server does not get it", func(agent.LocalSnapshot) bool { g.core.TriggerGrantsRefresh(); return g.version2() })
			if g.issued() != 2 || g.openai.open() != 1 {
				t.Fatal("not one good login", g.issued(), g.openai.open())
			}
		})
	}
}

// A card that waits for the administrator is listed without its login, but the
// server still takes a renewal. Without that the login is lost once the card can
// be used again.
func TestRenewalWhileTheCardIsHeldBack(t *testing.T) {
	g := newRestingGateway(t)
	var reports atomic.Int32
	f := func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/exclusive/login/tokens") || reports.Add(1) > 1 {
			return false
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		return true
	}
	g.instead.Store(&f)
	answer := g.halfway()
	own, err := g.db.OwnLogins(g.id)
	g.must(err)
	if stands, err := g.db.ConfirmFault(own[0], "plan"); err != nil || !stands {
		t.Fatal(stands, err)
	}
	g.until("not held back", func() bool {
		s := g.core.Snapshot()
		return s.ExclusiveState != nil && len(s.ExclusiveAccounts) == 1 && s.ExclusiveAccounts[0].Status == "fault" && s.ExclusiveAccounts[0].Login == ""
	})
	answer()
	g.slow("the server does not get it", func(agent.LocalSnapshot) bool {
		g.core.TriggerGrantsRefresh()
		own, err := g.db.OwnLogins(g.id)
		g.must(err)
		return reports.Load() > 1 && len(own) == 1 && own[0].Version == 2
	})
	if g.issued() != 2 || g.openai.open() != 1 {
		t.Fatal("revoked the renewed login", g.issued(), g.openai.open())
	}
}

// A renewed login that the server does not take is kept, but not for longer than
// there is a reason to: whatever ends it takes it away.
func TestKeptRenewalGoesWithItsLogin(t *testing.T) {
	heldBack := func(g *restingGateway) string {
		own, err := g.db.OwnLogins(g.id)
		g.must(err)
		stands, err := g.db.ConfirmFault(own[0], "plan")
		g.must(err)
		if !stands {
			g.t.Fatal("not held back")
		}
		return own[0].ID
	}
	refusal := func(code string) func(*restingGateway) string {
		return func(*restingGateway) string { return `{"error":"x","code":"` + code + `"}` }
	}
	ends := func(do func(*restingGateway)) func(*restingGateway) string {
		return func(g *restingGateway) string { do(g); return "" }
	}
	for name, end := range map[string]func(*restingGateway) string{
		"the service ends": ends(func(g *restingGateway) { g.later(29 * 24 * time.Hour) }),
		"another user has the card": ends(func(g *restingGateway) {
			path := filepath.Join(g.data, "gateway.db")
			other := addUser(g.t, path, "other", "password-managed-2", store.UserKindExclusive)
			db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
			g.must(err)
			defer db.Close()
			_, err = db.Exec(`UPDATE exclusive_accounts SET tenant_id=? WHERE id=?`, other, g.id)
			g.must(err)
		}),
		"the account is deleted": ends(func(g *restingGateway) {
			p, err := g.db.PreviewAccountDeletion(g.id)
			g.must(err)
			_, err = g.db.ConfirmAccountDeletion(g.id, "platform", store.DeletionInput{ImpactVersion: p.ImpactVersion, Reason: "gone", RevokeUpstream: new(bool), OrderAction: "none"})
			g.must(err)
		}),
		"the computer is revoked": ends(func(g *restingGateway) { g.revokeDevice(true) }),
		"the user is suspended": ends(func(g *restingGateway) {
			_, err := g.db.UpdateTenantWithSync(g.tenant, store.TenantInput{UserKind: store.UserKindExclusive, Name: "demo", Status: "suspended", MaxDevices: 5}, "platform")
			g.must(err)
		}),
		"held back, and the service ends": ends(func(g *restingGateway) { heldBack(g); g.later(29 * 24 * time.Hour) }),
		"held back, and revoked":          ends(func(g *restingGateway) { g.must(g.db.EndDeviceLogin(g.id, heldBack(g), "platform")) }),
		"ended":                           refusal("login_ended"),
		"used elsewhere":                  refusal("login_reused"),
		"not this account":                refusal("wrong_account"),
	} {
		t.Run(name, func(t *testing.T) {
			g := newRestingGateway(t)
			says := new(atomic.Pointer[string])
			vague := `{"error":"x"}`
			says.Store(&vague)
			f := func(w http.ResponseWriter, r *http.Request) bool {
				body := *says.Load()
				if body == "" || !strings.HasSuffix(r.URL.Path, "/exclusive/login/tokens") {
					return false
				}
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(body))
				return true
			}
			g.instead.Store(&f)
			answer := g.halfway()
			answer()
			g.until("not kept", func() bool { v, _ := g.file(g.id); return v == 2 })
			body := end(g)
			_, err := g.db.EndDeviceLogins()
			g.must(err)
			says.Store(&body)
			g.slow("keeps a login that is over", func(agent.LocalSnapshot) bool {
				g.core.TriggerGrantsRefresh()
				v, _ := g.file(g.id)
				// Where only the answer says so, the server still has its copy, and
				// the computer fetches that right away.
				return v == 0 || body != "" && v == 1
			})
		})
	}
}

// The server revokes the logins that it knows of when their user signs out, or
// the computer is revoked. It has never heard of this one.
func TestUnreportedLoginIsRevoked(t *testing.T) {
	for name, leave := range map[string]func(*restingGateway){
		"signs out":              func(g *restingGateway) { g.call(g.t, "logout", "") },
		"signs out, no contact":  func(g *restingGateway) { g.unplug(); g.call(g.t, "logout", "") },
		"revoked by the console": func(g *restingGateway) { g.revokeDevice(true) },
		"revoked, finds out":     func(g *restingGateway) { g.revokeDevice(false) },
	} {
		t.Run(name, func(t *testing.T) {
			g := newRestingGateway(t)
			f := func(w http.ResponseWriter, r *http.Request) bool {
				if !strings.HasSuffix(r.URL.Path, "/exclusive/login/tokens") {
					return false
				}
				w.WriteHeader(http.StatusServiceUnavailable)
				return true
			}
			g.instead.Store(&f)
			answer := g.halfway()
			answer()
			g.until("not kept", func() bool { v, _ := g.file(g.id); return v == 2 })
			if n := g.openai.open(); n != 1 {
				t.Fatal("open", n)
			}
			leave(g)
			g.slow("still open", func(agent.LocalSnapshot) bool {
				g.core.TriggerGrantsRefresh()
				v, _ := g.file(g.id)
				return v == 0 && g.openai.open() == 0
			})
			g.until("the own login is not back", func() bool { return g.disk() == g.personal })
		})
	}
}

// One card that has to wait holds up neither the others nor, after a restart,
// itself for good. A restart is no way around the wait either.
func TestRefusedReportHoldsUpNoOtherCard(t *testing.T) {
	g := newRestingGateway(t)
	second := g.sell("two", 28)
	g.core.TriggerGrantsRefresh()
	g.until("no second card", func() bool { return len(g.core.Snapshot().ExclusiveAccounts) == 2 })
	g.signIn(second, "two")
	var refused atomic.Int32
	var works atomic.Bool
	f := func(w http.ResponseWriter, r *http.Request) bool {
		if works.Load() || !strings.HasSuffix(r.URL.Path, "/exclusive/login/tokens") {
			return false
		}
		raw, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		if !strings.Contains(string(raw), g.id) {
			return false
		}
		refused.Add(1)
		w.WriteHeader(http.StatusConflict)
		return true
	}
	g.instead.Store(&f)
	answer := g.halfway()
	answer()
	g.until("the other card waits as well", func() bool {
		own, err := g.db.OwnLogins(second)
		return refused.Load() > 0 && err == nil && len(own) == 1 && own[0].Version == 2
	})
	g.must(g.core.ShutdownLocal(context.Background()))
	before := refused.Load()
	g.restart()
	for range 40 {
		g.core.TriggerGrantsRefresh()
		time.Sleep(50 * time.Millisecond)
	}
	// At the start, and then after 1 and 2 seconds.
	if n := refused.Load() - before; n < 1 || n > 3 {
		t.Fatalf("reported %d times after a restart", n)
	}
	works.Store(true)
	g.slow("the server does not get it", func(agent.LocalSnapshot) bool { g.core.TriggerGrantsRefresh(); return g.version2() })
}

// The login changes on the server while the computer rests.
func TestLoginChangesWhilePaused(t *testing.T) {
	if testing.Short() {
		t.Skip("takes about half a minute")
	}
	g := newRestingGateway(t)
	g.pause()
	g.rests()
	// The access token ends, and nobody renews it from here.
	g.unplug()
	away := 11 * 24 * time.Hour
	g.skew.Store(int64(away))
	g.slow("still connected", func(agent.LocalSnapshot) bool { g.unplug(); return g.busy.Load() == 0 && !g.hub.IsOnline(g.device()) })
	g.offset.Store(int64(away))
	own, err := g.db.OwnLogins(g.id)
	g.must(err)
	g.must(g.sched.RenewOwnLogin(t.Context(), g.id, own[0].ID, "platform"))
	g.cut.Store(false)
	g.slow("does not take over the newer version", func(agent.LocalSnapshot) bool { g.core.TriggerGrantsRefresh(); return g.version2() })
	g.stays(g.personal, 2*time.Second)
	if g.issued() != 2 {
		t.Fatal("renewed from here", g.issued())
	}
	g.over()
	g.slow("does not come back", func(agent.LocalSnapshot) bool { g.core.TriggerGrantsRefresh(); return g.installed("one") })
	if !g.version2() || g.issued() != 2 || g.openai.open() != 1 {
		t.Fatal("not the version of the server", g.issued(), g.openai.open())
	}
	_, file := g.file(g.id)
	var kept, installed struct{ Tokens agent.CodexAuthTokens }
	g.must(json.Unmarshal([]byte(file), &kept))
	g.must(json.Unmarshal([]byte(g.disk()), &installed))
	if kept.Tokens.AccessToken == "" || installed.Tokens.AccessToken != kept.Tokens.AccessToken {
		t.Fatal("installed an older version")
	}
	if a := g.card(g.id); a.Login != store.LoginDevice {
		t.Fatalf("%+v", a)
	}
}

// A pause outlives the access token. The login is renewed once it is over.
func TestPauseOutlivesTheAccessToken(t *testing.T) {
	if testing.Short() {
		t.Skip("takes about half a minute")
	}
	g := newRestingGateway(t)
	g.pause()
	g.rests()
	g.later(12 * 24 * time.Hour)
	g.stays(g.personal, 3*time.Second)
	if v, _ := g.file(g.id); v != 1 || g.issued() != 1 {
		t.Fatal("used while paused", v, g.issued())
	}
	g.over()
	g.slow("does not come back", func(agent.LocalSnapshot) bool {
		g.core.TriggerGrantsRefresh()
		return g.installed("one") && g.version2()
	})
	if g.issued() != 2 || g.openai.open() != 1 {
		t.Fatal("issued", g.issued(), "open", g.openai.open())
	}
}
