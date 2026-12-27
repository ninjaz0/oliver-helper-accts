package server

import (
	"bytes"
	"context"
	"crypto/pbkdf2"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/cleanip"
	"github.com/ninjaz0/oliver-helper-accts/internal/egress"
	"github.com/ninjaz0/oliver-helper-accts/internal/egressstore"
	"github.com/ninjaz0/oliver-helper-accts/internal/geoip"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/scheduler"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/testutil"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

const (
	ipCN, ipCN2, ipHK = "223.5.5.5", "223.5.5.6", "103.6.84.1"
	ipUS, ipUS2, ipTW = "8.8.8.8", "8.8.8.9", "168.95.1.1"
	ipNowhere         = "9.9.9.9"
)

// ipEnv drives the watch round by round, on a clock of its own. Every test has
// one to itself, so they run side by side.
type ipEnv struct {
	*testing.T
	s     *Server
	st    *store.Store
	es    *egressstore.Store
	hub   *hub.Hub
	src   *fakeIPSource
	clock atomic.Int64
	devs  map[string]*ipDev
	users int
	geo   string
	path  string // of the address database
	main  string // of the other one
}

type ipDev struct {
	id, tenant, card string
	token            string
	conn             uint64
	send             chan hub.ServerMessage
	session          string
	round            int64
	ip               string // "" = it does not report
}

// fakeIPSource can be asked in the background, and may not even have answered
// when a test looks at its calls. The other fields only change while nobody asks.
type fakeIPSource struct {
	score  map[string]int
	iso    map[string]string
	age    time.Duration
	err    error
	during func() // may block, so it runs without the lock
	now    func() time.Time
	off    bool

	mu    sync.Mutex
	calls []string
}

// asked lists the addresses it was asked for so far.
func (f *fakeIPSource) asked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeIPSource) Ready() bool { return !f.off }
func (f *fakeIPSource) Check(_ context.Context, a netip.Addr) (egressstore.Lookup, error) {
	f.mu.Lock()
	f.calls = append(f.calls, a.String())
	n := len(f.calls)
	f.mu.Unlock()
	if f.during != nil {
		f.during()
	}
	if f.err != nil {
		return egressstore.Lookup{}, f.err
	}
	l := egressstore.Lookup{Addr: a, Source: "test", Type: "IDC", ISO: f.iso[a.String()], DataAt: f.now().Add(-f.age), Raw: []byte(fmt.Sprintf(`{"ip":%q,"n":%d}`, a, n))}
	if n, ok := f.score[a.String()]; ok {
		l.Score, l.Grade = &n, "X"
	}
	return l, nil
}

func newIPEnv(t *testing.T) *ipEnv {
	t.Helper()
	e := &ipEnv{T: t, devs: map[string]*ipDev{}, hub: hub.New(), path: filepath.Join(t.TempDir(), "egress.db"), geo: filepath.Join(t.TempDir(), "geo.mmdb")}
	e.clock.Store(time.Now().Truncate(time.Second).UnixMilli())
	e.src = &fakeIPSource{score: map[string]int{}, iso: map[string]string{}, now: e.now}
	v, err := vault.New(make([]byte, 32))
	e.must(err)
	e.main = filepath.Join(t.TempDir(), "accts.db")
	e.st, err = store.Open(e.main, v)
	e.must(err)
	t.Cleanup(func() { e.st.Close() })
	e.st.SetClock(e.now)
	e.region("2026-12-01", nil)
	db := geoip.Open(e.geo, e.now)
	t.Cleanup(db.Close)
	e.es, err = egressstore.Open(e.path, egressstore.Config{Now: e.now, Active: e.st.ActiveDevices, Locate: db.Lookup})
	e.must(err)
	t.Cleanup(func() { e.es.Close() })
	oa := oauth.NewClient()
	t.Cleanup(oa.CloseIdleConnections)
	e.s = New(e.st, oa, scheduler.New(e.st, oa, e.hub, scheduler.DefaultConfig()), e.hub, Config{AdminKey: "admin-fixture-12345678901234567",
		Egress: &EgressConfig{Store: e.es, Geo: db, Entries: map[egress.Family]string{egress.V4: "https://v4.accts.test"}}, IP: &IPConfig{Source: e.src, Quota: 500}})
	t.Cleanup(func() { e.s.Shutdown(); e.s.Wait() }) // before the stores close
	e.s.egress.health.now = e.now
	e.checked("")
	return e
}

// ipPassword is hashed once and with few rounds. What the tests here do would
// otherwise mostly be hashing.
const ipPassword = "password-123456"

var ipPasswordHash = sync.OnceValue(func() string {
	const rounds = 10000 // the least that is accepted
	salt := []byte("salt-of-the-tests")
	key, err := pbkdf2.Key(sha256.New, ipPassword, salt, rounds, 32)
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("pbkdf2_sha256$%d$%x$%x", rounds, salt, key)
})

// customer adds a user without the cost of a real password.
func (e *ipEnv) customer(name string) string {
	e.Helper()
	db, err := sql.Open("sqlite", e.main)
	e.must(err)
	defer db.Close()
	id := store.NewID("ten")
	_, err = db.Exec(`INSERT INTO tenants(id,name,username,password_hash,user_kind,max_devices,created_at) VALUES(?,?,?,?,'exclusive',5,?)`, id, name, name, ipPasswordHash(), e.now().Unix())
	e.must(err)
	return id
}

func (e *ipEnv) now() time.Time { return time.UnixMilli(e.clock.Load()) }

func (e *ipEnv) must(err error) {
	e.Helper()
	if err != nil {
		e.Fatal(err)
	}
}

// region writes a region file. extra replaces or adds networks.
func (e *ipEnv) region(built string, extra map[string]testutil.MMDBPlace) {
	e.Helper()
	at, err := time.Parse("2006-01-02", built)
	e.must(err)
	nets := map[string]testutil.MMDBPlace{
		"223.5.5.0/24":        {ISO: "CN", Country: testutil.NamesZH("中国", "China"), City: testutil.NamesZH("杭州", "Hangzhou")},
		"103.6.84.0/22":       {ISO: "HK", Country: testutil.NamesZH("香港", "Hong Kong"), City: map[string]string{"en": "Kowloon"}},
		"8.8.8.0/24":          {ISO: "US", Country: testutil.NamesZH("美国", "United States"), City: map[string]string{"en": "Mountain View"}},
		"2001:4860:4860::/48": {ISO: "US", Country: testutil.NamesZH("美国", "United States")},
		"168.95.0.0/16":       {ISO: "TW", Country: testutil.NamesZH("台湾", "Taiwan"), City: map[string]string{"en": "Taipei"}},
	}
	for k, v := range extra {
		nets[k] = v
	}
	e.must(os.WriteFile(e.geo, testutil.BuildMMDB(testutil.MMDBFile{Type: "DBIP-City-Lite", Built: at, Records: nets}), 0o600))
}

// checked sets what the self-check of the entry found just now.
func (e *ipEnv) checked(problem string) {
	h := &e.s.egress.health
	h.mu.Lock()
	defer h.mu.Unlock()
	f := h.of(egress.V4)
	f.checked, f.problem = e.now(), problem
}

// computer adds one that uses a card of its own user.
func (e *ipEnv) computer(name string) *ipDev {
	e.Helper()
	e.users++
	user := e.customer(name)
	card := e.newCard(user, name)
	return e.join(name, user, card)
}

func (e *ipEnv) newCard(user, name string) string {
	e.Helper()
	email := name + "@example.test"
	id, err := e.st.CreateExclusive(store.ExclusiveInput{Email: email, Password: "fake-password", TOTPSecret: "JBSWY3DPEHPK3PXP", ValidDays: 28}, "platform")
	e.must(err)
	e.must(e.st.SaveExclusiveLogin(id, 0, store.AccountUpsertInput{Email: email, PlanType: "pro", ChatGPTAccountID: id, ChatGPTUserID: id, ATExpiresAt: e.now().Add(240 * time.Hour).Unix(),
		Bundle: vault.TokenBundle{AccessToken: "at-" + name, RefreshToken: "rt-" + name, ChatGPTAccountID: id}, SourceKind: "login", Actor: "platform"}))
	e.must(e.st.AssignExclusive(id, user, "platform"))
	return id
}

func (e *ipEnv) join(name, user, card string) *ipDev {
	e.Helper()
	dev, _, token, err := e.st.LoginDevice(e.username(user), ipPassword, name, "windows", "amd64", name, store.AppInfo{})
	e.must(err)
	e.must(e.st.EnsureExclusiveDeviceGrant(user, dev.ID))
	d := &ipDev{id: dev.ID, tenant: user, card: card, ip: ipUS, token: token}
	e.devs[name] = d
	e.connect(d)
	e.must(e.st.RecordClientPresence(d.id, "installed"))
	return d
}

func (e *ipEnv) username(id string) string {
	t, err := e.st.GetTenantAccess(id)
	e.must(err)
	return t.Username
}

func (e *ipEnv) connect(d *ipDev) {
	e.Helper()
	d.send = make(chan hub.ServerMessage, 64)
	d.conn = e.hub.Register(d.id, d.send, make(chan hub.CloseDirective, 1), func() {})
	g, err := e.st.GetActiveGrantForDevice(d.id)
	e.must(err)
	st, err := e.st.DispatchState(d.id)
	e.must(err)
	if !e.hub.Activate(d.id, d.conn, hub.ServerMessage{Type: "activated", GrantID: g.ID, DeviceSeq: st.Seq}) {
		e.Fatal("not activated")
	}
	<-d.send
}

func (e *ipEnv) report(d *ipDev) {
	e.Helper()
	if d.ip == "" {
		return
	}
	if d.session == "" {
		id, err := e.es.Begin(e.Context(), egressstore.Device{ID: d.id, TenantID: d.tenant, Name: "pc"}, "", []egress.Family{egress.V4})
		e.must(err)
		d.session, d.round = id, 0
	}
	d.round++
	v, err := e.es.Observe(e.Context(), egressstore.Sample{DeviceID: d.id, SessionID: d.session, Round: d.round, Family: egress.V4, Addr: netip.MustParseAddr(d.ip), At: e.now()})
	e.must(err)
	if v != egressstore.Recorded {
		e.Fatal("sample not recorded", v)
	}
}

func (e *ipEnv) look() {
	e.Helper()
	e.must(e.s.watchIP(e.Context()))
	e.s.nextIPLookup(e.Context())
}

// run lets time pass, with a sample of every computer in each round.
func (e *ipEnv) run(d time.Duration) {
	e.Helper()
	for end := e.now().Add(d); e.now().Before(end); {
		e.clock.Add(5000)
		// Connections are timed with the real clock.
		e.s.ip.mu.Lock()
		for id, b := range e.s.ip.back {
			b.since = b.since.Add(-5 * time.Second)
			e.s.ip.back[id] = b
		}
		e.s.ip.mu.Unlock()
		if e.now().Unix()%300 < 5 {
			e.checked("")
		}
		for _, d := range e.devs {
			e.report(d)
		}
		e.must(e.es.Sweep(e.Context()))
		e.look()
	}
}

// later lets time pass without any sample, as if every computer had been off.
func (e *ipEnv) later(d time.Duration) {
	e.clock.Add(d.Milliseconds())
	e.checked("")
	for _, d := range e.devs {
		d.session = ""
	}
}

func (e *ipEnv) held(d *ipDev) string {
	e.Helper()
	list, err := e.st.IPHoldsOf(d.id)
	e.must(err)
	var out []string
	for _, h := range list {
		out = append(out, h.Rule)
	}
	slices.Sort(out)
	return strings.Join(out, "+")
}

func (e *ipEnv) want(d *ipDev, held string) {
	e.Helper()
	if got := e.held(d); got != held {
		e.Fatalf("held by %q, want %q", got, held)
	}
}

func (e *ipEnv) rules(region, score string) {
	e.Helper()
	r, err := e.st.IPRules()
	e.must(err)
	r.Region, r.Score = region, score
	_, free, err := e.st.SetIPRules(r, nil, "platform")
	e.must(err)
	e.s.freeIP(free, nil)
}

func (e *ipEnv) seen(d *ipDev) *ipComputer {
	e.s.ip.mu.Lock()
	defer e.s.ip.mu.Unlock()
	return e.s.ip.now[d.id]
}

func TestRegionRule(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.computer("one")
	e.run(time.Minute)
	d.ip = ipCN
	e.run(5 * time.Minute)
	e.want(d, "") // only observed
	if c := e.seen(d); fmt.Sprint(c.Would) != "[region]" {
		t.Fatal(c.Would)
	}
	list, err := e.st.IPChanges(t.Context(), d.tenant, e.now().Add(-time.Hour), 10)
	e.must(err)
	if len(list) != 1 || list[0].Kind != "hit" || list[0].Country != "CN" {
		t.Fatalf("%+v", list)
	}
	d.ip = ipUS
	e.run(time.Minute)

	e.rules(store.IPPause, store.IPObserve)
	d.ip = ipCN
	e.run(2 * time.Minute) // the first sample is where the time begins
	e.want(d, "")
	e.run(5 * time.Second)
	e.want(d, "region")
	// Another address in a listed country does not help, and neither do a few
	// good samples.
	d.ip = ipHK
	e.run(5 * time.Minute)
	e.want(d, "region")
	d.ip = ipUS
	e.run(time.Minute)
	e.want(d, "region")
	e.run(5 * time.Second)
	e.want(d, "")
	if len(d.send) == 0 {
		t.Fatal("the login was not offered again")
	}
}

func TestShortVisitsDoNotCount(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.computer("one")
	e.rules(store.IPPause, store.IPPause)
	for range 10 {
		d.ip = ipCN
		e.run(2 * time.Minute)
		d.ip = ipUS
		e.run(5 * time.Second)
	}
	e.want(d, "")
	// The network may be gone for a moment. Longer, and it starts over.
	d.ip = ipCN
	e.run(90 * time.Second)
	d.ip = ""
	e.run(30 * time.Second)
	d.ip, d.session = ipCN, ""
	e.run(90 * time.Second)
	e.want(d, "")
	e.run(40 * time.Second)
	e.want(d, "region")
}

// lossy is how samples of a real computer arrived behind a proxy that loses
// packets, one every five seconds: gaps of up to half a minute, and never a
// minute in one piece.
const lossy = "xxxx...xx.....x.x.x.x...x.xx.xx...x.xxx..."

// loses lets time pass while only some of the samples of a computer arrive. It
// returns after how long the computer was not paused any more.
func (e *ipEnv) loses(d *ipDev, total time.Duration) (free time.Duration) {
	e.Helper()
	for n := 0; time.Duration(n)*5*time.Second < total; n++ {
		e.clock.Add(5000)
		if e.now().Unix()%300 < 5 {
			e.checked("")
		}
		if lossy[n%len(lossy)] == 'x' {
			e.report(d)
		} else {
			d.round++ // sent, and never seen
		}
		e.must(e.es.Sweep(e.Context()))
		e.look()
		if free == 0 && e.held(d) == "" {
			free = time.Duration(n+1) * 5 * time.Second
		}
	}
	return free
}

// Leaving a listed country ends the pause also behind such a proxy, in about the
// time that it takes with a good one.
func TestPauseEndsBehindALossyProxy(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.computer("one")
	e.rules(store.IPPause, store.IPPause)
	for n, most := range []time.Duration{2 * time.Minute, 2 * time.Minute, 15 * time.Minute} {
		d.ip = ipCN
		e.run(130 * time.Second)
		e.want(d, "region")
		d.ip = ipUS
		least := map[bool]time.Duration{true: 10 * time.Minute, false: time.Minute}[n == 2]
		if free := e.loses(d, most); free < least {
			t.Fatal("pause", n+1, "ended after", free)
		} else {
			t.Log("pause", n+1, "ended after", free)
		}
		e.run(time.Minute)
	}
	// It takes no less evidence than before to pause one.
	d.ip = ipCN
	e.loses(d, time.Hour)
	e.want(d, "")
}

// One sample from a listed country starts it over, and a computer that was gone
// for minutes may be anywhere.
func TestPauseGoesOnAfterAnotherBadSample(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.computer("one")
	e.rules(store.IPPause, store.IPObserve)
	d.ip = ipCN
	e.run(130 * time.Second)
	for range 5 {
		d.ip = ipUS
		e.run(50 * time.Second)
		d.ip = ipCN
		e.run(5 * time.Second)
	}
	for range 5 {
		d.ip = ipUS
		e.run(50 * time.Second)
		e.later(3 * time.Minute)
	}
	e.want(d, "region")
	e.run(70 * time.Second)
	e.want(d, "")
}

// The same for a low score: another address counts, although some samples are lost.
func TestScorePauseEndsBehindALossyProxy(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.computer("one")
	e.src.score = map[string]int{ipUS: 41, ipUS2: 90}
	e.rules(store.IPObserve, store.IPPause)
	e.run(3 * time.Minute)
	e.want(d, "score")
	d.ip = ipUS2
	if free := e.loses(d, 3*time.Minute); free < time.Minute {
		t.Fatal("ended after", free)
	}
}

func TestTaiwanAndUnknownPlacesAreFine(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	e.rules(store.IPPause, store.IPPause)
	for name, ip := range map[string]string{"taiwan": ipTW, "nowhere": ipNowhere} {
		e.computer(name).ip = ip
	}
	e.run(10 * time.Minute)
	for name, d := range e.devs {
		if e.held(d) != "" {
			t.Error(name)
		}
	}
}

func TestSourcesThatDisagree(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	e.rules(store.IPPause, store.IPPause)
	a, b, c := e.computer("file-says-cn"), e.computer("service-says-cn"), e.computer("both")
	a.ip, b.ip, c.ip = ipCN, ipUS, ipHK
	e.src.iso = map[string]string{ipCN: "JP", ipUS: "CN", ipHK: "CN"}
	// The answers arrive after the two minutes of the region rule, so they
	// are asked for before.
	for _, d := range e.devs {
		_, err := e.s.lookUpIP(t.Context(), netip.MustParseAddr(d.ip))
		_ = err // nobody has used it yet, the answer is kept all the same
	}
	e.run(10 * time.Minute)
	e.want(a, "")
	e.want(b, "")
	e.want(c, "")
	if e.seen(a).Unsure != "sources" || e.seen(b).Unsure != "sources" || e.seen(c).Unsure != "sources" {
		t.Fatal(e.seen(a).Unsure, e.seen(b).Unsure)
	}
}

func TestScoreRule(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.computer("one")
	e.src.score = map[string]int{ipUS: 41, ipUS2: 60}
	e.rules(store.IPPause, store.IPPause)
	e.run(time.Minute)
	e.want(d, "")
	e.run(5 * time.Second)
	e.want(d, "score")
	if n := len(e.src.asked()); n != 2 && n != 1 {
		t.Fatal("asked", n)
	}
	e.run(7 * time.Minute)
	e.want(d, "score")
	d.ip = ipUS2
	e.run(time.Minute)
	e.want(d, "score")
	e.run(5 * time.Second)
	e.want(d, "")
	// An address with a score that is just enough stays.
	e.run(7 * time.Minute)
	e.want(d, "")
}

// The same address goes on once its score is better.
func TestScoreImproves(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.computer("one")
	e.src.score = map[string]int{ipUS: 41}
	e.rules(store.IPPause, store.IPPause)
	e.run(6 * time.Minute)
	e.want(d, "score")
	e.src.score = map[string]int{ipUS: 80}
	e.later(6 * time.Hour)
	e.run(3 * time.Minute)
	e.want(d, "")
}

func TestNoAnswerNeverPauses(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(e *ipEnv){
		"no score in the answer": func(e *ipEnv) { delete(e.src.score, ipUS) },
		"old data":               func(e *ipEnv) { e.src.age = 31 * 24 * time.Hour },
		"service down":           func(e *ipEnv) { e.src.err = errors.New("down") },
		"quota used up":          func(e *ipEnv) { e.src.err = cleanip.ErrQuota },
		"key refused":            func(e *ipEnv) { e.src.err = cleanip.ErrKey },
		"no key":                 func(e *ipEnv) { e.src.off = true },
		"no source":              func(e *ipEnv) { e.s.ip.cfg.Source = nil },
		"no room in the quota": func(e *ipEnv) {
			e.s.ip.cfg.Quota = 1
			_, _ = e.es.Charge(context.Background(), netip.MustParseAddr("1.1.1.1"), 1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newIPEnv(t)
			low, cn := e.computer("low"), e.computer("cn")
			e.src.score = map[string]int{ipUS: 1}
			e.rules(store.IPPause, store.IPPause)
			change(e)
			cn.ip = ipCN
			e.run(7 * time.Minute)
			e.want(low, "")
			e.want(cn, "region") // this rule needs no answer
		})
	}
}

// The second answer is the one that counts. Without it nothing happens.
func TestSecondAnswerFails(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.computer("one")
	e.src.score = map[string]int{ipUS: 41}
	e.rules(store.IPPause, store.IPObserve)
	e.run(20 * time.Minute) // looked up once, too long ago to act on
	e.src.err = errors.New("down")
	e.rules(store.IPPause, store.IPPause)
	e.run(7 * time.Minute)
	e.want(d, "")
	e.src.err, e.src.score = nil, map[string]int{ipUS: 75}
	e.run(7 * time.Minute)
	e.want(d, "")
}

// An answer about an address arrives when the computer has another one.
func TestAnswerArrivesTooLate(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.computer("one")
	e.src.score = map[string]int{ipUS: 41}
	e.rules(store.IPPause, store.IPPause)
	e.run(time.Minute)
	e.want(d, "")
	// Between the look and the pause the computer moves on.
	e.clock.Add(5000)
	e.report(d)
	now := e.now()
	rules, err := e.st.IPRules()
	e.must(err)
	seen, err := e.s.gatherIP(t.Context(), now)
	e.must(err)
	j, computers := e.s.judgeIP(seen, now, rules)
	c := computers[d.id]
	if !c.ready(store.IPScore, e.s.ip.cfg.Timing) {
		t.Fatal("nothing to act on")
	}
	e.clock.Add(5000)
	d.ip = ipUS2
	e.report(d)
	e.must(e.s.pauseIP(j, c, store.IPScore, -1))
	e.want(d, "")
}

func TestNothingIsJudgedWhileTheEntryIsInDoubt(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.computer("one")
	d.ip = ipCN
	e.rules(store.IPPause, store.IPPause)
	h := &e.s.egress.health
	doubt := func(change func(f *egressEntryHealth)) {
		t.Helper()
		for range 80 {
			e.clock.Add(5000)
			h.mu.Lock()
			f := h.of(egress.V4)
			f.arrived = e.now() // samples do arrive
			change(f)
			h.mu.Unlock()
			e.report(d)
			e.look()
		}
	}
	doubt(func(f *egressEntryHealth) {
		f.checked, f.problem, f.unreachable = e.now(), "服务器无法连接此入口", true
	})
	e.want(d, "")
	doubt(func(f *egressEntryHealth) { f.checked, f.problem = time.Time{}, "" })
	e.want(d, "")
	doubt(func(f *egressEntryHealth) { f.checked, f.problem, f.faulty = e.now(), "", e.now() })
	e.want(d, "")
	h.mu.Lock()
	h.of(egress.V4).faulty = time.Time{}
	h.mu.Unlock()
	e.checked("")
	e.look()
	e.want(d, "region")
	// Whoever is paused goes on if this lasts.
	for range 12 * 59 {
		e.clock.Add(5000)
		e.checked("broken")
		e.report(d)
		e.look()
	}
	e.want(d, "region")
	for range 20 {
		e.clock.Add(5000)
		e.report(d)
		e.look()
	}
	e.want(d, "")
}

// The first self-check comes some seconds after a start. The page does not warn
// about that, but it does if the check is still missing after a minute.
func TestStartIsNoWarning(t *testing.T) {
	t.Parallel()
	const why = "观测入口还没有通过自检"
	e := newIPEnv(t)
	d := e.computer("one")
	d.ip = ipCN
	h := &e.s.egress.health
	h.mu.Lock()
	h.of(egress.V4).checked = time.Time{}
	h.mu.Unlock()
	resting := func() map[string]any {
		t.Helper()
		e.clock.Add(5000)
		e.report(d)
		e.look()
		got, _ := e.admin("GET", "/api/admin/ip/overview", "", 200)["resting"].(map[string]any)
		return got
	}
	for range 12 {
		if got := resting(); got != nil || e.s.ipBlocked(e.now())[store.IPRegion] != why {
			t.Fatal("warns right after the start, or judges without a check", got)
		}
	}
	if got := resting(); got[store.IPRegion] != why || got[store.IPScore] != why {
		t.Fatal("does not say that the check is missing", got)
	}
	e.checked("")
	if got := resting(); got != nil {
		t.Fatal("still warns after the check", got)
	}
}

func TestRegionFileIsMissingOrOld(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d, low := e.computer("cn"), e.computer("low")
	d.ip = ipCN
	e.src.score = map[string]int{ipUS: 41}
	e.s.egress.cfg.Geo.Close() // or Windows would not let go of the file
	e.must(os.Remove(e.geo))
	e.clock.Add(61_000)
	e.rules(store.IPPause, store.IPPause)
	e.run(10 * time.Minute)
	e.want(d, "")
	e.want(low, "score") // the other rule needs no file
	e.region("2026-09-01", nil)
	e.run(10 * time.Minute)
	e.want(d, "")
}

// A new region file says something else about an address in use.
func TestNewRegionFileWaitsForADay(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.computer("one")
	e.rules(store.IPPause, store.IPPause)
	e.run(5 * time.Minute)
	e.region("2026-12-02", map[string]testutil.MMDBPlace{"8.8.8.0/24": {ISO: "CN", Country: testutil.NamesZH("中国", "China")}})
	e.run(10 * time.Minute)
	e.want(d, "")
	if e.seen(d).Unsure != "file" {
		t.Fatal(e.seen(d).Unsure)
	}
	// And the other way: a mistake is corrected, and the computer goes on.
	d.ip = ipCN
	e.run(3 * time.Minute)
	e.want(d, "region")
	e.region("2026-12-03", map[string]testutil.MMDBPlace{"223.5.5.0/24": {ISO: "JP", Country: testutil.NamesZH("日本", "Japan")}})
	e.run(3 * time.Minute)
	e.want(d, "")
}

func TestManyUsersWithTheSameNewAddress(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	a, b, c := e.computer("a1"), e.computer("b1"), e.computer("c1")
	e.rules(store.IPPause, store.IPPause)
	e.run(time.Minute)
	a.ip, b.ip = ipCN, ipCN
	e.run(3 * time.Minute)
	e.want(a, "region") // two may well share a node
	a.ip, b.ip, c.ip = ipUS, ipUS, ipUS2
	e.run(3 * time.Minute)
	e.want(a, "")
	a.ip, b.ip, c.ip = ipCN2, ipCN2, ipCN2
	e.run(9 * time.Minute)
	for _, d := range e.devs {
		e.want(d, "")
	}
	e.run(3 * time.Minute) // it really is theirs
	e.want(a, "region")
}

func TestPassesAndSwitchingOffFreeAtOnce(t *testing.T) {
	t.Parallel()
	for name, act := range map[string]func(e *ipEnv, d *ipDev){
		"pass": func(e *ipEnv, d *ipDev) { e.admin("PUT", "/api/admin/ip/passes/"+d.tenant, `{"days":1}`, 200) },
		"off": func(e *ipEnv, d *ipDev) {
			r := e.currentRules()
			r["region"], r["score"] = "observe", "off"
			raw, _ := json.Marshal(r)
			e.admin("PUT", "/api/admin/ip/rules", string(raw), 200)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newIPEnv(t)
			a, b := e.computer("a1"), e.computer("b1")
			a.ip, b.ip = ipCN, ipUS
			e.src.score = map[string]int{ipUS: 41}
			e.rules(store.IPPause, store.IPPause)
			e.run(6 * time.Minute)
			e.want(a, "region")
			e.want(b, "score")
			for len(a.send) > 0 {
				<-a.send
			}
			act(e, a)
			e.want(a, "")
			if len(a.send) == 0 {
				t.Fatal("the login was not offered at once")
			}
			e.run(10 * time.Minute)
			e.want(a, "")
		})
	}
}

func TestThirdPauseOfTheDayLastsLonger(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.computer("one")
	e.rules(store.IPPause, store.IPPause)
	for n := range 3 {
		d.ip = ipCN
		e.run(130 * time.Second)
		e.want(d, "region")
		d.ip = ipUS
		e.run(65 * time.Second)
		if want := map[bool]string{true: "region", false: ""}[n == 2]; e.held(d) != want {
			t.Fatal(n, e.held(d))
		}
	}
	e.run(9 * time.Minute)
	e.want(d, "")
}

// With a few computers there is no limit. With more, the rest waits.
func TestLimitForManyComputers(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	for n := range 12 {
		e.computer(fmt.Sprint("pc", n))
	}
	e.rules(store.IPPause, store.IPPause)
	e.run(time.Minute)
	n := 0
	for _, d := range e.devs {
		// Different addresses, or it would look like a broken entry.
		d.ip = fmt.Sprintf("223.5.5.%d", 10+n)
		n++
	}
	e.run(5 * time.Minute)
	held, limited := 0, []string{}
	for _, d := range e.devs {
		if e.held(d) != "" {
			held++
		} else if e.seen(d).Limited {
			limited = append(limited, d.id)
		}
	}
	if held != 5 || len(limited) != 7 {
		t.Fatal(held, len(limited))
	}
	raw, _ := json.Marshal(map[string]any{"deviceIds": limited})
	e.admin("POST", "/api/admin/ip/confirm", string(raw), 200)
	e.run(5 * time.Second)
	for _, d := range e.devs {
		e.want(d, "region")
	}
}

// ---------- going on in spite of a low score ----------

func (e *ipEnv) goOn(d *ipDev) {
	e.Helper()
	list, err := e.st.IPHoldsOf(d.id)
	e.must(err)
	e.must(e.st.ContinueIP(store.IPContinue{DeviceID: d.id, TenantID: d.tenant, CardID: d.card, HeldAt: list[0].HeldAt, Addr: netip.MustParseAddr(d.ip), Actor: "tenant"}))
}

func (e *ipEnv) uses() (n int) {
	e.Helper()
	list, err := e.st.IPUses("", 100)
	e.must(err)
	return len(list)
}

func TestOnlyWhatWouldPauseCountsAsUse(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T) (*ipEnv, *ipDev) {
		e := newIPEnv(t)
		d := e.computer("one")
		e.src.score = map[string]int{ipUS: 41, ipUS2: 80}
		e.rules(store.IPPause, store.IPPause)
		e.run(6 * time.Minute)
		e.want(d, "score")
		e.goOn(d)
		return e, d
	}
	t.Run("timing without a warranty duration", func(t *testing.T) {
		t.Parallel()
		e, _ := setup(t)
		cfg := e.s.ip.cfg
		cfg.Timing.Use = 0 // configurations written before Use was added
		e.s.ip = newIPServer(&cfg)
		e.run(5 * time.Minute)
		if e.uses() != 0 {
			t.Fatal("recorded before five minutes from the first sample")
		}
		e.run(5 * time.Second)
		if e.uses() != 1 {
			t.Fatal("missing record after five minutes from the first sample")
		}
	})
	t.Run("goes on with the same address", func(t *testing.T) {
		t.Parallel()
		e, d := setup(t)
		e.run(295 * time.Second)
		if e.uses() != 0 {
			t.Fatal("the time before the choice counted")
		}
		e.run(time.Minute)
		if e.uses() != 1 {
			t.Fatal("not recorded")
		}
		e.run(7 * time.Minute)
		if e.uses() != 1 {
			t.Fatal("one use, many records")
		}
		e.want(d, "")
	})
	t.Run("changes to a good one at once", func(t *testing.T) {
		t.Parallel()
		e, d := setup(t)
		d.ip = ipUS2
		e.run(7 * time.Minute)
		if e.uses() != 0 {
			t.Fatal("recorded without a use")
		}
	})
	t.Run("touches it for a moment", func(t *testing.T) {
		t.Parallel()
		e, d := setup(t)
		for range 3 {
			d.ip = ipUS2
			e.run(time.Minute)
			d.ip = ipUS
			e.run(4 * time.Minute)
		}
		if e.uses() != 0 {
			t.Fatal("short visits counted")
		}
	})
	t.Run("the login is not on the computer", func(t *testing.T) {
		t.Parallel()
		e, d := setup(t)
		e.must(e.st.RecordClientPresence(d.id, "clean"))
		e.run(7 * time.Minute)
		if e.uses() != 0 {
			t.Fatal("recorded without the account in use")
		}
	})
	t.Run("the score is better by now", func(t *testing.T) {
		t.Parallel()
		e, _ := setup(t)
		e.src.score[ipUS] = 75
		// The answer from before the choice does not prove anything.
		e.run(7 * time.Minute)
		if e.uses() != 0 {
			t.Fatal("recorded on an old answer")
		}
	})
	t.Run("no answer any more", func(t *testing.T) {
		t.Parallel()
		e, _ := setup(t)
		e.clock.Add(int64(11 * time.Minute / time.Millisecond))
		e.src.err = cleanip.ErrQuota
		for _, d := range e.devs {
			d.session = ""
		}
		e.run(7 * time.Minute)
		if e.uses() != 0 {
			t.Fatal("recorded without an answer")
		}
	})
	t.Run("the user is let through", func(t *testing.T) {
		t.Parallel()
		e, d := setup(t)
		_, err := e.st.SetIPPass(d.tenant, 0, "platform")
		e.must(err)
		e.run(7 * time.Minute)
		if e.uses() != 0 {
			t.Fatal("recorded in spite of a pass")
		}
	})
	t.Run("the rule only observes", func(t *testing.T) {
		t.Parallel()
		e, _ := setup(t)
		e.rules(store.IPPause, store.IPObserve)
		e.run(7 * time.Minute)
		if e.uses() != 0 {
			t.Fatal("recorded while only observing")
		}
	})
}

// ---------- the quota ----------

func TestLookupsKeepWithinTheQuota(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	e.s.ip.cfg.Quota = 10
	on, off := e.computer("on"), e.computer("off")
	e.hub.Unregister(off.id, off.conn)
	n := 0
	next := func(d *ipDev) { n++; d.ip = fmt.Sprintf("8.8.8.%d", 20+n) }
	for range 8 {
		next(on)
		off.ip = on.ip
		e.run(3 * time.Minute)
	}
	if len(e.src.asked()) != 8 {
		t.Fatal(e.src.asked())
	}
	// From 80 percent on only computers that use an account.
	next(off)
	e.run(5 * time.Minute)
	if len(e.src.asked()) != 8 {
		t.Fatal("spent on a computer that uses nothing")
	}
	next(on)
	e.run(3 * time.Minute)
	next(on)
	e.run(3 * time.Minute)
	if len(e.src.asked()) != 10 {
		t.Fatal(e.src.asked())
	}
	next(on)
	e.run(7 * time.Minute)
	if len(e.src.asked()) != 10 || e.s.ip.lookupState(e.now()) == "" {
		t.Fatal("beyond the quota", e.src.asked(), e.s.ip.lookupState(e.now()))
	}
	// One that was looked up before costs nothing.
	on.ip = "8.8.8.21"
	e.later(24 * time.Hour)
	e.run(5 * time.Minute)
	if got := e.src.asked()[len(e.src.asked())-1]; len(e.src.asked()) != 12 && len(e.src.asked()) != 11 || got != "8.8.8.21" {
		t.Fatal(e.src.asked())
	}
}

// The service says that the quota is used up, also for an address that has been
// paid for. That is asked again after one, five and thirty minutes.
func TestUsedUpQuotaIsNotAskedAllTheTime(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	e.computer("one")
	e.src.err = cleanip.ErrQuota
	e.rules(store.IPObserve, store.IPPause)
	var asked []time.Time
	for len(asked) < 5 {
		e.run(5 * time.Second)
		if len(e.src.asked()) > len(asked) {
			asked = append(asked, e.now())
		}
		if e.now().Sub(append(asked, e.now())[0]) > 2*time.Hour {
			t.Fatal("does not ask again", asked)
		}
	}
	for n, want := range []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, 30 * time.Minute} {
		if got := asked[n+1].Sub(asked[n]); got < want || got > want+10*time.Second {
			t.Fatal("asked again after", got, "instead of", want)
		}
	}
	if got := e.s.ip.lookupState(e.now()); got != "CleanIP 额度已用完" {
		t.Fatal(got)
	}
	e.src.err, e.src.score = nil, map[string]int{ipUS: 80}
	e.run(61 * time.Minute)
	if c := e.seen(e.devs["one"]); e.s.ip.lookupState(e.now()) != "" || c.Lookup == nil || c.Asking {
		t.Fatal("does not recover", e.s.ip.lookupState(e.now()))
	}
}

func TestPassingAddressesAreNotLookedUp(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.computer("one")
	for n := range 20 {
		d.ip = fmt.Sprintf("8.8.8.%d", 20+n)
		e.run(110 * time.Second)
	}
	if len(e.src.asked()) != 0 {
		t.Fatal(e.src.asked())
	}
}

// What goes wrong with the lookups reaches administrators, on the page and in
// the list of errors, and one failure does not outlast its cause.
func TestFailedLookupsAreReported(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	low, other := e.computer("low"), e.computer("other")
	e.src.score = map[string]int{ipUS: 41, ipUS2: 80}
	other.ip = ipUS2
	e.rules(store.IPObserve, store.IPPause)
	e.run(6 * time.Minute)
	e.want(low, "score")
	// Somebody passes by with a new address just when the service is down.
	e.src.err = errors.New("down")
	other.ip = "8.8.8.77"
	e.run(3 * time.Minute)
	if got := e.admin("GET", "/api/admin/ip/overview", "", 200)["lookups"]; got != "CleanIP 查询失败" {
		t.Fatal(got)
	}
	e.s.errors.Record(t.Context(), "warn", "test", "a level that the list does not have", nil)
	e.s.errors.Close() // written down now
	list, err := e.st.ServerErrors(store.ReportFilter{Limit: 10})
	e.must(err)
	if len(list) != 2 || !slices.ContainsFunc(list, func(x store.ServerError) bool {
		return x.Component == "ip_lookup" && x.Message == "CleanIP 查询失败" && x.Level == "error"
	}) {
		t.Fatalf("%+v", list)
	}
	// Then all addresses are known, and nothing new is asked for.
	e.src.err = nil
	other.ip = ipUS2
	e.run(70 * time.Minute)
	e.want(low, "score")
	if n := len(e.src.asked()); n > 8 {
		t.Fatal("asked", n)
	}
	if got := e.admin("GET", "/api/admin/ip/overview", "", 200)["lookups"]; got != nil {
		t.Fatal(got)
	}
	changes, err := e.st.IPChanges(t.Context(), low.tenant, e.now().Add(-24*time.Hour), 50)
	e.must(err)
	for _, c := range changes {
		if c.Kind == "resume" {
			t.Fatal("let go although the address is as bad as before")
		}
	}
}

// ---------- pages, portal and clients ----------

func (e *ipEnv) call(session, method, path, body string, status int) map[string]any {
	e.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session})
	w := httptest.NewRecorder()
	e.s.Handler().ServeHTTP(w, req)
	if w.Code != status {
		e.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
	}
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return out
}

func (e *ipEnv) admin(method, path, body string, status int) map[string]any {
	e.Helper()
	e.must(e.st.CreateSession(e.s.sessionHash("admin"), "platform", "", time.Hour))
	defer e.st.DeleteSession(e.s.sessionHash("admin"))
	return e.call("admin", method, path, body, status)
}

func (e *ipEnv) user(d *ipDev, method, path, body string, status int) map[string]any {
	e.Helper()
	e.must(e.st.CreateSession(e.s.sessionHash("user"), "tenant", d.tenant, time.Hour))
	defer e.st.DeleteSession(e.s.sessionHash("user"))
	return e.call("user", method, path, body, status)
}

func (e *ipEnv) currentRules() map[string]any {
	e.Helper()
	r := e.admin("GET", "/api/admin/ip/overview", "", 200)["rules"].(map[string]any)
	return r
}

// The list that an administrator confirms is the one that gets paused.
func TestSwitchingOnNeedsThePresentList(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	a, b, c := e.computer("a1"), e.computer("b1"), e.computer("c1")
	a.ip, b.ip = ipCN, ipUS
	e.src.score = map[string]int{ipUS2: 10}
	c.ip = ipUS2
	e.run(6 * time.Minute)
	r := e.currentRules()
	r["region"] = "pause"
	raw, _ := json.Marshal(r)
	got := e.admin("POST", "/api/admin/ip/rules/preview", string(raw), 200)["computers"].([]any)
	if len(got) != 1 || got[0].(map[string]any)["id"] != a.id {
		t.Fatal(got)
	}
	b.ip = ipHK
	e.run(10 * time.Second)
	r["confirm"] = []string{a.id}
	raw, _ = json.Marshal(r)
	changed := e.admin("PUT", "/api/admin/ip/rules", string(raw), 409)
	if changed["code"] != "ip_list_changed" || len(changed["computers"].([]any)) != 2 {
		t.Fatal(changed)
	}
	e.run(time.Minute)
	for _, d := range e.devs {
		e.want(d, "")
	}
	r["confirm"] = []string{a.id, b.id}
	raw, _ = json.Marshal(r)
	e.admin("PUT", "/api/admin/ip/rules", string(raw), 200)
	e.look()
	e.want(a, "region")
	e.want(b, "") // it has not been there for two minutes
	e.run(2 * time.Minute)
	e.want(b, "region")
	e.want(c, "")
}

func TestAddressesStayWithAdministrators(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.computer("one")
	d.ip = ipUS
	e.src.score = map[string]int{ipUS: 41}
	e.rules(store.IPPause, store.IPPause)
	e.run(6 * time.Minute)
	e.want(d, "score")
	for _, path := range []string{"/api/admin/ip/overview", "/api/admin/ip/address?ip=" + ipUS, "/api/admin/ip/raw?id=1", "/api/admin/ip/changes?days=7&tenantId=" + d.tenant} {
		e.user(d, "GET", path, "", 403)
		if out := e.admin("GET", path, "", 200); len(out) == 0 {
			t.Fatal(path)
		}
	}
	state := e.user(d, "GET", "/api/state", "", 200)
	raw, _ := json.Marshal(state)
	if strings.Contains(string(raw), ipUS) {
		t.Fatal("the portal has the address")
	}
	q := state["ipQuality"].(map[string]any)
	if got := q[d.id].(map[string]any); len(q) != 1 || got["score"] != 41.0 || got["low"] != true || got["type"] != "机房" || got["place"] != "美国 Mountain View" {
		t.Fatal(q)
	}
	p := state["ipPaused"].(map[string]any)[d.id].(map[string]any)
	if p["text"] != "停用时 IP 评分 41，低于 60。换个 IP后自动恢复" && p["text"] != "停用时 IP 评分 41，低于 60。换 IP 后自动恢复" || p["restart"] != true || p["canContinue"] != true ||
		p["title"] != "IP 评分 41，低于 60" || p["notice"] != "继续使用后，如果账号被封，不补发、不退款。" {
		t.Fatal(p)
	}
	other := e.computer("other")
	body, _ := json.Marshal(map[string]any{"deviceId": d.id, "cardId": d.card, "heldAt": p["heldAt"]})
	e.user(other, "POST", "/api/ip/continue", string(body), 404)
	e.run(5 * time.Second)
	if q, _ := e.user(other, "GET", "/api/state", "", 200)["ipQuality"].(map[string]any); len(q) != 1 || q[other.id] == nil {
		t.Fatal("the computers of others are shown", q)
	}
	e.want(d, "score")
	e.user(d, "POST", "/api/ip/continue", string(body), 200)
	e.want(d, "")
	if _, ok := e.user(d, "GET", "/api/state", "", 200)["ipPaused"]; ok {
		t.Fatal("still shown as paused")
	}
	if out := e.admin("GET", "/api/admin/ip/overview", "", 200); !strings.Contains(fmt.Sprint(out["computers"]), ipUS) {
		t.Fatal("the console has no address")
	}
}

// What the portal says about an address is only for now, and never keeps the
// page from being shown.
func TestPortalQualityIsCurrentAndOptional(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.computer("one")
	d.ip = ipUS
	e.src.score = map[string]int{ipUS: 83}
	e.run(3 * time.Minute)
	shown := func() bool {
		t.Helper()
		_, ok := e.user(d, "GET", "/api/state", "", 200)["ipQuality"]
		return ok
	}
	if !shown() {
		t.Fatal("nothing is shown")
	}
	db, err := sql.Open("sqlite", e.main+"?_pragma=busy_timeout(5000)")
	e.must(err)
	defer db.Close()
	var rules sql.NullString
	if err := db.QueryRow(`SELECT value FROM meta WHERE key='ip_rules'`).Scan(&rules); err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO meta(key,value) VALUES('ip_rules','{') ON CONFLICT(key) DO UPDATE SET value=excluded.value`)
	e.must(err)
	if shown() {
		t.Fatal("shown without rules")
	}
	if rules.Valid {
		_, err = db.Exec(`UPDATE meta SET value=? WHERE key='ip_rules'`, rules.String)
	} else {
		_, err = db.Exec(`DELETE FROM meta WHERE key='ip_rules'`)
	}
	e.must(err)
	if !shown() {
		t.Fatal("not shown again")
	}
	// The looks stop, for example because the observations cannot be read.
	e.clock.Add(time.Hour.Milliseconds())
	if shown() {
		t.Fatal("an hour old address is shown as the present one")
	}
}

func TestAskingAgainByHand(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.computer("one")
	e.src.score = map[string]int{ipUS: 41}
	e.run(time.Minute)
	e.admin("POST", "/api/admin/ip/lookup", `{"ip":"`+ipCN+`"}`, 404) // nobody has used it
	out := e.admin("POST", "/api/admin/ip/lookup", `{"ip":"`+ipUS+`"}`, 200)
	if len(out["history"].([]any)) != 1 || len(out["users"].([]any)) != 1 {
		t.Fatal(out)
	}
	e.src.err = cleanip.ErrQuota
	if out := e.admin("POST", "/api/admin/ip/lookup", `{"ip":"`+ipUS+`"}`, 502); out["error"] != "CleanIP 额度已用完" {
		t.Fatal(out)
	}
	_ = d
}

// ---------- a computer without a login ----------

func TestLoginWaitsForAGoodAddress(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.computer("one")
	d.ip = ipCN
	e.run(10 * time.Second)
	e.must(e.st.RecordClientPresence(d.id, "clean"))
	if e.s.holdBackIP(d.id, d.conn) {
		t.Fatal("held back while only observing")
	}
	e.rules(store.IPPause, store.IPPause)
	if !e.s.holdBackIP(d.id, d.conn) {
		t.Fatal("handed out")
	}
	// The computer has it already: the rule decides, not this.
	e.must(e.st.RecordClientPresence(d.id, "installed"))
	if e.s.holdBackIP(d.id, d.conn) {
		t.Fatal("a login in use was held back")
	}
	e.must(e.st.RecordClientPresence(d.id, "clean"))
	if !e.s.holdBackIP(d.id, d.conn) {
		t.Fatal("handed out")
	}
	for len(d.send) > 0 {
		<-d.send
	}
	e.s.releaseIP()
	if len(d.send) != 0 {
		t.Fatal("released too early")
	}
	// It would look like a connection that takes for ever.
	e.run(10 * time.Second)
	if p, _ := e.user(d, "GET", "/api/state", "", 200)["ipPaused"].(map[string]any)[d.id].(map[string]any); p["text"] != "当前 IP 在中国大陆。换到支持的地区后自动恢复" || p["canContinue"] == true {
		t.Fatal(p)
	}
	d.ip = ipUS
	e.run(5 * time.Second)
	if len(d.send) == 0 {
		t.Fatal("not released with a good address")
	}
	if _, ok := e.user(d, "GET", "/api/state", "", 200)["ipPaused"].(map[string]any); ok && !e.s.holdBackIP(d.id, d.conn) {
		t.Fatal("still shown as held back")
	}
	d.ip = ipCN
	e.run(5 * time.Second)
	_, err := e.st.SetIPPass(d.tenant, 1, "platform")
	e.must(err)
	if e.s.holdBackIP(d.id, d.conn) {
		t.Fatal("held back in spite of a pass")
	}
}

// The pages know from the start that a score will come, and when it is due.
func TestScoreIsOnItsWay(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.computer("one")
	e.src.score = map[string]int{ipUS: 71}
	look := func() (row, portal map[string]any) {
		t.Helper()
		row = e.admin("GET", "/api/admin/ip/overview", "", 200)["computers"].([]any)[0].(map[string]any)
		portal, _ = e.user(d, "GET", "/api/state", "", 200)["ipQuality"].(map[string]any)[d.id].(map[string]any)
		return row, portal
	}
	waits := func(what string, asking, soon bool) {
		t.Helper()
		row, portal := look()
		for _, v := range []map[string]any{row, portal} {
			if (v["asking"] == true) != asking || (v["soon"] == true) != soon {
				t.Fatal(what, row, portal)
			}
		}
	}
	e.run(10 * time.Second)
	waits("a new address", true, false)
	e.run(105 * time.Second)
	waits("due", true, true)
	if len(e.src.asked()) != 0 {
		t.Fatal("asked too early", e.src.asked())
	}
	e.run(20 * time.Second)
	waits("answered", false, false)
	if _, portal := look(); portal["score"] != 71.0 || len(e.src.asked()) != 1 {
		t.Fatal(portal, e.src.asked())
	}
	// Known to the service, but without a score: that is an answer as well.
	d.ip = "8.8.4.4"
	e.run(10 * time.Second)
	waits("another address", true, false)
	e.run(2 * time.Minute)
	waits("no score", false, false)
	// Nor does anything come while the service cannot be asked.
	e.src.err = errors.New("down")
	d.ip = "8.8.8.9"
	e.run(10 * time.Second)
	waits("a third address", true, false)
	e.run(2 * time.Minute)
	waits("a service that is down", false, false)
}

// Somebody signs in from an address that nobody has asked about. The login waits
// for the score, and a low one means that it is never handed out.
func TestLoginWaitsForTheScore(t *testing.T) {
	t.Parallel()
	begin := func(t *testing.T, region, score string) (*ipEnv, *ipDev) {
		e := newIPEnv(t)
		d := e.computer("one")
		e.rules(region, score)
		e.clock.Add(5000)
		e.report(d)
		e.must(e.st.RecordClientPresence(d.id, "clean"))
		for len(d.send) > 0 {
			<-d.send
		}
		return e, d
	}
	round := func(e *ipEnv) {
		e.must(e.s.watchIP(e.Context()))
		e.s.nextIPLookup(e.Context())
		e.s.releaseIP()
	}
	delivered := func(d *ipDev) (login, news bool) {
		for len(d.send) > 0 {
			m := <-d.send
			login, news = login || m.Type == "token_push", news || m.Type == "grants_updated"
		}
		return login, news
	}
	late := func(e *ipEnv, d *ipDev) {
		e.s.ip.mu.Lock()
		b := e.s.ip.back[d.id]
		b.since = b.since.Add(-ipHoldBackWait)
		e.s.ip.back[d.id] = b
		e.s.ip.mu.Unlock()
	}
	for name, score := range map[string]int{"low": 41, "good": 71} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, d := begin(t, store.IPOff, store.IPPause)
			e.src.score = map[string]int{ipUS: score}
			if !e.s.holdBackIP(d.id, d.conn) {
				t.Fatal("handed out before the score is known")
			}
			round(e)
			if len(e.src.asked()) != 1 {
				t.Fatal("not asked at once", e.src.asked())
			}
			login, news := delivered(d)
			if score > 60 {
				if e.want(d, ""); !login || e.s.holdBackIP(d.id, d.conn) {
					t.Fatal("a good score is not enough")
				}
				return
			}
			if e.want(d, "score"); !news {
				t.Fatal("the client does not hear of it")
			}
			p := e.user(d, "GET", "/api/state", "", 200)["ipPaused"].(map[string]any)[d.id].(map[string]any)
			if p["canContinue"] != true || p["title"] != "IP 评分 41，低于 60" {
				t.Fatal(p)
			}
			// Going on is a matter of one click, and nobody asks twice.
			body, _ := json.Marshal(map[string]any{"deviceId": d.id, "cardId": d.card, "heldAt": p["heldAt"]})
			e.user(d, "POST", "/api/ip/continue", string(body), 200)
			if e.want(d, ""); e.s.holdBackIP(d.id, d.conn) || len(e.src.asked()) != 1 {
				t.Fatal("asks somebody who goes on", e.src.asked())
			}
		})
	}
	t.Run("known", func(t *testing.T) {
		t.Parallel()
		e, d := begin(t, store.IPOff, store.IPPause)
		e.src.score = map[string]int{ipUS: 41}
		if _, err := e.s.lookUpIP(t.Context(), netip.MustParseAddr(ipUS)); err != nil {
			t.Fatal(err)
		}
		if !e.s.holdBackIP(d.id, d.conn) {
			t.Fatal("handed out")
		}
		e.want(d, "score") // without another round
	})
	t.Run("observing", func(t *testing.T) {
		t.Parallel()
		e, d := begin(t, store.IPObserve, store.IPObserve)
		e.src.score = map[string]int{ipUS: 41}
		if e.s.holdBackIP(d.id, d.conn) {
			t.Fatal("waits while only observing")
		}
		if round(e); len(e.src.asked()) != 0 {
			t.Fatal("asked sooner while only observing", e.src.asked())
		}
	})
	// Nothing about the service keeps the login from somebody who has paid.
	for name, prepare := range map[string]func(*ipEnv){
		"no key":   func(e *ipEnv) { e.src.off = true },
		"no quota": func(e *ipEnv) { e.s.ip.cfg.Quota = 0 },
		"quota running short": func(e *ipEnv) {
			e.s.ip.cfg.Quota = 5
			for n := range 4 {
				if ok, err := e.es.Charge(t.Context(), netip.AddrFrom4([4]byte{8, 8, 4, byte(n)}), 5); err != nil || !ok {
					t.Error(ok, err)
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, d := begin(t, store.IPOff, store.IPPause)
			if prepare(e); e.s.holdBackIP(d.id, d.conn) {
				t.Fatal("waits for nothing")
			}
		})
	}
	t.Run("the service fails", func(t *testing.T) {
		t.Parallel()
		e, d := begin(t, store.IPOff, store.IPPause)
		e.src.err = errors.New("down")
		if !e.s.holdBackIP(d.id, d.conn) {
			t.Fatal("did not wait")
		}
		round(e)
		if login, _ := delivered(d); !login || e.s.holdBackIP(d.id, d.conn) {
			t.Fatal("waits for a service that is down")
		}
		e.want(d, "")
	})
	t.Run("the service never answers", func(t *testing.T) {
		t.Parallel()
		e, d := begin(t, store.IPOff, store.IPPause)
		e.src.score = map[string]int{ipUS: 41}
		asked, answer := make(chan struct{}), make(chan struct{})
		e.src.during = func() { close(asked); <-answer }
		if !e.s.holdBackIP(d.id, d.conn) {
			t.Fatal("did not wait")
		}
		e.must(e.s.watchIP(t.Context()))
		done := make(chan struct{})
		go func() { defer close(done); e.s.nextIPLookup(t.Context()) }()
		<-asked
		e.s.releaseIP()
		if login, _ := delivered(d); login {
			t.Fatal("handed out too early")
		}
		late(e, d)
		e.s.releaseIP()
		if login, _ := delivered(d); !login || e.s.holdBackIP(d.id, d.conn) && time.Since(e.s.ip.back[d.id].since) >= ipHoldBackWait {
			t.Fatal("still waits after five seconds")
		}
		// The answer comes when the login is in use: from then on it is the rule.
		e.must(e.st.RecordClientPresence(d.id, "installed"))
		close(answer)
		<-done
		e.src.during = nil
		e.run(40 * time.Second)
		e.want(d, "")
		e.run(30 * time.Second)
		e.want(d, "score")
	})
}

// A computer in use changes to an address that nobody has asked about. It keeps
// the login until that has been low for a minute.
func TestScoreOfAChangeWhileInUse(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.computer("one")
	e.src.score = map[string]int{ipUS: 90, ipUS2: 41}
	e.rules(store.IPOff, store.IPPause)
	e.run(3 * time.Minute)
	d.ip = ipUS2
	e.run(10 * time.Second)
	if n := len(e.src.asked()); n != 2 {
		t.Fatal("not asked at once", e.src.asked())
	}
	e.run(40 * time.Second)
	e.want(d, "")
	e.run(20 * time.Second)
	e.want(d, "score")
	// Only a jump of the proxy: nothing happens.
	other := e.computer("two")
	other.ip = ipUS
	e.run(3 * time.Minute)
	other.ip = ipUS2
	e.run(40 * time.Second)
	other.ip = ipUS
	e.run(3 * time.Minute)
	e.want(other, "")
}

// Without a sample the login waits for seconds, not for ever.
func TestLoginDoesNotWaitForAMissingSample(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.computer("one")
	e.rules(store.IPPause, store.IPPause)
	d.ip = ""
	if !e.s.holdBackIP(d.id, d.conn) {
		t.Fatal("did not wait for the first sample")
	}
	e.s.ip.mu.Lock()
	b := e.s.ip.back[d.id]
	b.since = b.since.Add(-ipHoldBackWait)
	e.s.ip.back[d.id] = b
	e.s.ip.mu.Unlock()
	if e.s.holdBackIP(d.id, d.conn) {
		t.Fatal("waits although nothing comes")
	}
}

// Unreadable rules pause nobody, but the pauses that there are stay in force.
// Their users must still be able to open the portal and read why.
func TestPausesAreShownWithoutRules(t *testing.T) {
	e := newIPEnv(t)
	d, free := e.computer("one"), e.computer("two")
	d.ip, free.ip = ipUS, "8.8.4.4"
	e.src.score = map[string]int{ipUS: 41, "8.8.4.4": 90}
	e.rules(store.IPPause, store.IPPause)
	e.run(6 * time.Minute)
	e.want(d, "score")
	db, err := sql.Open("sqlite", e.main+"?_pragma=busy_timeout(5000)")
	e.must(err)
	defer db.Close()
	// A readable number in an invalid rule is not a valid threshold.
	for _, raw := range []string{"{", `{"line":99,"region":"invalid","score":"pause"}`} {
		_, err = db.Exec(`UPDATE meta SET value=? WHERE key='ip_rules'`, raw)
		e.must(err)
		if _, err := e.st.IPRules(); err == nil {
			t.Fatal("the rules are readable")
		}
		const text = "停用时 IP 评分 41。换 IP 后自动恢复"
		p := e.user(d, "GET", "/api/state", "", 200)["ipPaused"].(map[string]any)[d.id].(map[string]any)
		if p["text"] != text || p["canContinue"] == true {
			t.Fatal(p)
		}
		if e.user(free, "GET", "/api/state", "", 200)["ipPaused"] != nil {
			t.Fatal("paused without a rule")
		}
		for _, c := range []struct {
			d      *ipDev
			paused bool
		}{{d, true}, {free, false}} {
			dev := store.Device{ID: c.d.id, TenantID: c.d.tenant}
			resp := map[string]any{}
			e.must(e.s.addAgentIP(resp, httptest.NewRequest("GET", "/agent/v1/state", nil), dev))
			if v, paused := resp["ipPause"].(ipPauseView); paused != c.paused || paused && v.Text != text || resp["ip"] != nil {
				t.Fatal(resp)
			}
			w := httptest.NewRecorder()
			if e.s.refuseIP(w, httptest.NewRequest("GET", "/", nil), dev) != c.paused || c.paused && !strings.Contains(w.Body.String(), "当前 IP 评分过低，换 IP 后再试") {
				t.Fatal(w.Code, w.Body)
			}
		}
	}
}

func TestIPRulesRejectExtraConfirmation(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.computer("one")
	e.run(time.Minute)
	r := e.currentRules()
	r["region"], r["confirm"] = "pause", []string{d.id}
	raw, _ := json.Marshal(r)
	if got := e.admin("PUT", "/api/admin/ip/rules", string(raw), 409); got["code"] != "ip_list_changed" {
		t.Fatal(got)
	}
}

func TestIPRulesCanRelaxOneRuleWithoutConfirmingAnother(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	e.rules(store.IPPause, store.IPPause)
	d := e.computer("one")
	d.ip = ipCN
	e.run(time.Minute)
	r := e.currentRules()
	r["score"] = "observe"
	raw, _ := json.Marshal(r)
	e.admin("PUT", "/api/admin/ip/rules", string(raw), 200)
}

func TestIPCachedScoreNeedsAvailableSourceAndQuota(t *testing.T) {
	t.Parallel()
	for name, disable := range map[string]func(*ipEnv){
		"missing key": func(e *ipEnv) { e.src.off = true },
		"local limit": func(e *ipEnv) { e.s.ip.cfg.Quota = 1 },
		"refused key": func(e *ipEnv) {
			e.src.err = cleanip.ErrKey
			_, _ = e.s.lookUpIP(e.Context(), netip.MustParseAddr(ipUS2))
		},
		"provider limit": func(e *ipEnv) {
			e.src.err = cleanip.ErrQuota
			_, _ = e.s.lookUpIP(e.Context(), netip.MustParseAddr(ipUS2))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newIPEnv(t)
			d := e.computer("one")
			e.src.score[ipUS] = 15
			e.rules(store.IPObserve, store.IPPause)
			e.run(40 * time.Second)
			if len(e.src.asked()) != 1 {
				t.Fatal(e.src.asked())
			}
			disable(e)
			e.run(2 * time.Minute)
			e.want(d, "")
		})
	}
}

func TestIPMissingKeyDoesNotSpendQuota(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	e.src.off = true
	_, err := e.s.lookUpIP(t.Context(), netip.MustParseAddr(ipUS))
	used, readErr := e.es.Charged(t.Context())
	e.must(readErr)
	if !errors.Is(err, cleanip.ErrKey) || len(used) != 0 {
		t.Fatalf("err=%v used=%d", err, len(used))
	}
}

func TestIPUnknownScoreExpiresIndependently(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	a, b := e.computer("one"), e.computer("two")
	b.ip = ipUS2
	e.src.score = map[string]int{ipUS: 20, ipUS2: 30}
	e.rules(store.IPObserve, store.IPPause)
	e.run(6 * time.Minute)
	e.want(a, "score")
	e.want(b, "score")
	delete(e.src.score, ipUS)
	_, err := e.s.lookUpIP(t.Context(), netip.MustParseAddr(ipUS))
	e.must(err)
	e.run(time.Minute)
	e.want(a, "score")
	e.run(30 * time.Minute)
	e.s.ip = newIPServer(&e.s.ip.cfg)
	e.run(31 * time.Minute)
	e.want(a, "")
	e.want(b, "score")
}

func TestIPBetterScoreNeedsRecoveryTime(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.computer("one")
	e.src.score[ipUS] = 20
	e.rules(store.IPObserve, store.IPPause)
	e.run(6 * time.Minute)
	e.want(d, "score")
	e.src.score[ipUS] = 90
	_, err := e.s.lookUpIP(t.Context(), netip.MustParseAddr(ipUS))
	e.must(err)
	e.run(55 * time.Second)
	e.want(d, "score")
	e.run(5 * time.Second)
	e.want(d, "")
}

func TestIPCrowdIncludesRecentDepartures(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	a, b, c := e.computer("a1"), e.computer("b1"), e.computer("c1")
	e.rules(store.IPPause, store.IPPause)
	e.run(time.Minute)
	a.ip, b.ip, c.ip = ipCN, ipCN, ipCN
	e.run(time.Minute)
	c.ip = ipUS
	e.run(2 * time.Minute)
	e.want(a, "")
	e.want(b, "")
	e.run(8 * time.Minute)
	e.want(a, "region")
}

// Many users with the same new address put the region in doubt. That keeps the
// rule from pausing more computers, but it is no evidence that the one which is
// paused already has left the country.
func TestIPCrowdDoesNotEndAPause(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	a, b, c := e.computer("a1"), e.computer("b1"), e.computer("c1")
	e.rules(store.IPPause, store.IPObserve)
	e.run(time.Minute)
	a.ip = ipCN
	e.run(130 * time.Second)
	e.want(a, "region")
	b.ip, c.ip = ipCN, ipCN
	doubted := false
	for range 6 * 12 {
		e.run(5 * time.Second)
		e.want(a, "region")
		doubted = doubted || e.seen(a).crowded
	}
	if !doubted {
		t.Fatal("nobody took it for a crowd")
	}
	e.want(b, "")
	e.want(c, "")
	a.ip = ipUS
	e.run(2 * time.Minute)
	e.want(a, "")
}

func TestIPGeoChangeSurvivesRestart(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.computer("one")
	e.rules(store.IPPause, store.IPObserve)
	e.run(3 * time.Minute)
	e.region("2026-12-02", map[string]testutil.MMDBPlace{"8.8.8.0/24": {ISO: "CN", Country: testutil.NamesZH("中国", "China")}})
	e.run(2 * time.Minute)
	e.want(d, "")
	e.s.ip = newIPServer(&e.s.ip.cfg)
	e.run(time.Minute)
	e.want(d, "")
}

func TestIPUseNeedsNewCheckAndContinuousInstallation(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"same second", "already in flight", "not installed", "region hold", "score improved"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newIPEnv(t)
			d := e.computer("one")
			e.src.score[ipUS] = 18
			e.rules(store.IPPause, store.IPPause)
			e.run(6 * time.Minute)
			e.want(d, "score")
			check := func() {
				_, err := e.s.lookUpIP(t.Context(), netip.MustParseAddr(ipUS))
				e.must(err)
			}
			switch name {
			case "same second":
				check()
				e.clock.Add(300)
				e.goOn(d)
				e.src.score[ipUS] = 90
			case "already in flight":
				e.src.during = func() {
					e.clock.Add(1000)
					e.goOn(d)
					e.clock.Add(1000)
				}
				check()
				e.src.during = nil
				e.src.score[ipUS] = 90
			case "not installed":
				e.goOn(d)
				e.must(e.st.RecordClientPresence(d.id, "clean"))
				e.run(4 * time.Minute)
				e.must(e.st.RecordClientPresence(d.id, "installed"))
			case "region hold":
				e.goOn(d)
				d.ip = ipCN
				e.src.score[ipCN] = 18
			case "score improved":
				e.goOn(d)
				e.run(time.Minute)
				e.src.score[ipUS] = 90
				check()
				e.run(3 * time.Minute)
				e.src.score[ipUS] = 18
				check()
			}
			e.run(2 * time.Minute)
			if name != "not installed" && name != "score improved" {
				e.run(4 * time.Minute)
			}
			if e.uses() != 0 {
				t.Fatal("insufficient evidence was recorded against warranty")
			}
		})
	}
}

func TestIPDecisionRechecksEvidence(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"newer score", "quota", "disconnected", "changed region"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newIPEnv(t)
			d := e.computer("one")
			rule := store.IPScore
			if name == "changed region" {
				d.ip, rule = ipCN, store.IPRegion
			}
			e.src.score[ipUS] = 15
			e.run(6 * time.Minute)
			e.rules(store.IPPause, store.IPPause)
			rules, err := e.st.IPRules()
			e.must(err)
			seen, err := e.s.gatherIP(t.Context(), e.now())
			e.must(err)
			j, computers := e.s.judgeIP(seen, e.now(), rules)
			c := computers[d.id]
			if !c.ready(rule, e.s.ip.cfg.Timing) {
				t.Fatal("not ready")
			}
			switch name {
			case "newer score", "changed region":
				e.src.score[ipUS] = 90
				e.src.iso[ipCN] = "JP"
				_, err = e.s.lookUpIP(t.Context(), c.Addr)
				e.must(err)
			case "quota":
				e.s.ip.cfg.Quota = 2
				_, err = e.es.Charge(t.Context(), netip.MustParseAddr(ipUS2), 2)
				e.must(err)
			case "disconnected":
				e.hub.Unregister(d.id, d.conn)
			}
			e.must(e.s.pauseIP(j, c, rule, -1))
			e.want(d, "")
		})
	}
}

func TestIPQueuedLookupsRespectQuotaThresholds(t *testing.T) {
	t.Parallel()
	for _, used := range []int{15, 18} {
		e := newIPEnv(t)
		e.s.ip.cfg.Quota = 20
		for n := 0; n < used; n++ {
			ok, err := e.es.Charge(t.Context(), netip.MustParseAddr(fmt.Sprintf("1.1.1.%d", n)), 20)
			if err != nil || !ok {
				t.Fatal(ok, err)
			}
		}
		a, b := e.computer("one"), e.computer("two")
		b.ip = ipUS2
		if used == 15 {
			e.hub.Unregister(a.id, a.conn)
			e.hub.Unregister(b.id, b.conn)
		}
		e.run(125 * time.Second)
		e.s.nextIPLookup(t.Context()) // the queue is still from before the first charge
		if len(e.src.asked()) != 1 {
			t.Errorf("used=%d: made %d lookups across threshold", used, len(e.src.asked()))
		}
	}
}

func TestIPAgentFieldsDoNotEchoAddress(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.computer("one")
	e.run(time.Minute)
	c := e.seen(d)
	c.Lookup = &egressstore.Lookup{Addr: c.Addr, ISO: c.ISO, Grade: ipUS, Type: "network " + ipUS, City: ipUS}
	resp := map[string]any{}
	req := httptest.NewRequest("GET", "/agent/v1/state", nil)
	e.must(e.s.addAgentIP(resp, req, store.Device{ID: d.id, TenantID: d.tenant}))
	raw, err := json.Marshal(resp)
	e.must(err)
	if bytes.Contains(raw, []byte(ipUS)) {
		t.Fatal("customer response echoed the address")
	}
}

func TestIPUseStartsWithFirstSampleAfterChoice(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.computer("one")
	e.src.score[ipUS] = 18
	e.rules(store.IPObserve, store.IPPause)
	e.run(6 * time.Minute)
	e.clock.Add(2000) // the click falls between two sample rounds
	e.goOn(d)
	e.look() // the click wakes the watcher immediately
	e.run(5 * time.Minute)
	if e.uses() != 0 {
		t.Fatal("the old sample counted")
	}
	e.run(time.Minute)
	if e.uses() != 1 {
		t.Fatal("the old sample prevented all subsequent evidence")
	}
}

func TestIPOverviewKeepsQuotaRestAfterAFreeLookup(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	i := e.s.ip
	i.quotaOut = e.now().Add(time.Hour)
	// A repeat lookup can succeed without making the score rule available.
	if i.canScore(e.now(), 1) {
		t.Fatal("unexpected score decision")
	}
	if got := e.admin("GET", "/api/admin/ip/overview", "", 200)["lookups"]; got != "CleanIP 额度已用完" {
		t.Fatalf("quota rest missing from overview: %v", got)
	}
	e.later(2 * time.Hour)
	if got := e.admin("GET", "/api/admin/ip/overview", "", 200)["lookups"]; got != nil {
		t.Fatalf("stale quota warning: %v", got)
	}
}

func TestIPContinuedScoreRecheckAndHistory(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.computer("one")
	e.src.score[ipUS] = 41
	e.rules(store.IPObserve, store.IPPause)
	e.run(6 * time.Minute)
	e.want(d, "score")
	if got := e.admin("GET", "/api/state", "", 200)["ipAttention"]; got != float64(1) {
		t.Fatal("missing attention count", got)
	}
	e.goOn(d)
	e.run(7 * time.Minute)
	c := e.seen(d)
	if c.useFrom.IsZero() || c.Lookup == nil || c.Lookup.At.Before(c.useFrom) {
		t.Fatal("missing new check after continuation")
	}
	rules, err := e.st.IPRules()
	e.must(err)
	for _, tc := range []struct {
		age  time.Duration
		want int
	}{{11 * time.Minute, 0}, {6 * time.Hour, 0}, {6*time.Hour + time.Second, 1}} {
		got := e.s.ip.wanted(c.Lookup.At.Add(tc.age), rules, map[string]*ipComputer{d.id: c}, nil)
		if len(got) != tc.want {
			t.Fatalf("after %v: %d queries, want %d", tc.age, len(got), tc.want)
		}
	}
	e.admin("PUT", "/api/admin/ip/passes/"+d.tenant, `{"days":1}`, 200)
	out := e.admin("GET", "/api/admin/ip/changes?days=7&tenantId="+d.tenant, "", 200)
	if out["pass"] != true || out["passEnds"] == nil || out["passEnds"] == "" || out["line"] != float64(60) || !slices.Contains(out["countries"].([]any), "CN") {
		t.Fatal("missing pass or rules", out)
	}
	count := 0
	for _, event := range out["changes"].([]any) {
		v := event.(map[string]any)
		if v["kind"] == "continue" && v["deviceId"] == d.id && v["score"] == float64(41) {
			count++
		}
	}
	if count != 1 {
		t.Fatal("continuation events", count)
	}
}
