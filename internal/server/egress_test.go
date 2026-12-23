package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/egress"
	"github.com/ninjaz0/oliver-helper-accts/internal/egressstore"
	"github.com/ninjaz0/oliver-helper-accts/internal/geoip"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// Public resolver addresses stand in for exits, documentation ranges would be
// refused.
const (
	exitA4, exitB4 = "8.8.8.8", "1.1.1.1"
	exitA6, exitB6 = "2001:4860:4860::8888", "2606:4700:4700::1111"
	exitHeader     = "X-Exit-Source"
)

type egressEnv struct {
	*gatewayFixture
	t      *testing.T
	es     *egressstore.Store
	path   string
	clock  atomic.Int64
	start  time.Time
	tenant string // of the devices that sign in with a password
	locate func(netip.Addr)
}

func newEgressEnv(t *testing.T) *egressEnv {
	t.Helper()
	f := newGatewayFixture(t, nil)
	e := &egressEnv{gatewayFixture: f, t: t, path: filepath.Join(t.TempDir(), "egress.db"), start: time.Now().Truncate(time.Second)}
	e.at(0)
	var err error
	if e.tenant, err = f.store.CreateTenant(store.TenantInput{Username: "exit-user", Password: "password-123456", Name: "Exit", MaxDevices: 5}, "platform"); err != nil {
		t.Fatal(err)
	}
	e.reopen(nil)
	t.Cleanup(func() { e.es.Close() })
	return e
}

// reopen restarts observation: tickets are lost, the database is kept.
func (e *egressEnv) reopen(change func(*EgressConfig)) {
	e.t.Helper()
	if e.es != nil {
		e.es.Close()
	}
	var err error
	e.es, err = egressstore.Open(e.path, egressstore.Config{
		Now: e.now, Active: e.store.ActiveDevices, MissingTenants: e.store.MissingTenants,
		Locate: func(addr netip.Addr) geoip.Place {
			if e.locate != nil {
				e.locate(addr)
			}
			return geoip.Place{Country: "测试国", City: "测试市", Version: "test 1"}
		},
	})
	if err != nil {
		e.t.Fatal(err)
	}
	source, err := ParseEgressSource(exitHeader, "127.0.0.1")
	if err != nil {
		e.t.Fatal(err)
	}
	cfg := EgressConfig{Store: e.es, Source: source,
		Entries: map[egress.Family]string{egress.V4: "https://v4.accts.test", egress.V6: "https://v6.accts.test"}}
	if change != nil {
		change(&cfg)
	}
	e.Server.egress = newEgressServer(&cfg)
	e.Server.egress.tickets.now, e.Server.egress.health.now = e.now, e.now
}

func (e *egressEnv) now() time.Time { return time.UnixMilli(e.clock.Load()) }
func (e *egressEnv) at(sec float64) { e.clock.Store(e.start.UnixMilli() + int64(sec*1000)) }

type exitDevice struct {
	e  *egressEnv
	id string
	do func(req *http.Request) (*http.Response, error)
	egress.SessionResponse
}

// primary is the device of the fixture.
func (e *egressEnv) primary() *exitDevice {
	return &exitDevice{e: e, id: e.device.ID, do: e.client.Do}
}

// login adds a device that uses a bearer token on the main site.
func (e *egressEnv) login(name string) *exitDevice {
	e.t.Helper()
	dev, _, token, err := e.store.LoginDevice("exit-user", "password-123456", name, "darwin", "arm64", name, store.AppInfo{})
	if err != nil {
		e.t.Fatal(err)
	}
	return &exitDevice{e: e, id: dev.ID, do: func(req *http.Request) (*http.Response, error) {
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		e.Handler().ServeHTTP(w, req)
		return w.Result(), nil
	}}
}

func (d *exitDevice) post(path string, in any, status int) []byte {
	d.e.t.Helper()
	raw, _ := json.Marshal(in)
	req, err := http.NewRequestWithContext(d.e.t.Context(), http.MethodPost, d.e.agent.URL+path, bytes.NewReader(raw))
	if err != nil {
		d.e.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(buildHeader, "700")
	resp, err := d.do(req)
	if err != nil {
		d.e.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != status {
		d.e.t.Fatalf("%s: want %d, got %d: %s", path, status, resp.StatusCode, body)
	}
	return body
}

// begin negotiates tickets, continuing the session it already has.
func (d *exitDevice) begin(resume bool) *exitDevice {
	d.e.t.Helper()
	in := egress.SessionRequest{}
	if resume {
		in.Session = d.Session
	}
	d.SessionResponse = egress.SessionResponse{}
	if err := json.Unmarshal(d.post(egress.SessionPath, in, 200), &d.SessionResponse); err != nil {
		d.e.t.Fatal(err)
	}
	return d
}

func (d *exitDevice) ticket(fam egress.Family) string {
	for _, entry := range d.Entries {
		if entry.Family == fam {
			return entry.Ticket
		}
	}
	d.e.t.Fatalf("no %s ticket", fam)
	return ""
}

type exitReport struct {
	host, peer, source, ticket, body string
	headers                          http.Header
}

func (e *egressEnv) report(in exitReport) (int, egress.Refusal, http.Header) {
	e.t.Helper()
	req := httptest.NewRequestWithContext(e.t.Context(), http.MethodPost, egress.ObservePath, strings.NewReader(in.body))
	req.Host, req.RemoteAddr = in.host, in.peer
	req.Header.Set("Authorization", "Bearer "+in.ticket)
	if in.source != "" {
		req.Header.Set(exitHeader, in.source)
	}
	for k, vs := range in.headers {
		req.Header[http.CanonicalHeaderKey(k)] = vs
	}
	w := httptest.NewRecorder()
	e.Handler().ServeHTTP(w, req)
	var refusal egress.Refusal
	if w.Code == http.StatusNoContent {
		if w.Body.Len() != 0 {
			e.t.Fatalf("204 with a body: %s", w.Body)
		}
	} else if err := json.Unmarshal(w.Body.Bytes(), &refusal); err != nil || refusal.Error == "" {
		e.t.Fatalf("refusal %d: %s", w.Code, w.Body)
	}
	return w.Code, refusal, w.Header()
}

func (d *exitDevice) valid(fam egress.Family, round int64, source string) exitReport {
	d.e.t.Helper()
	return exitReport{host: fam.Network("v") + ".accts.test", peer: "127.0.0.1:41000", source: source, ticket: d.ticket(fam), body: fmt.Sprintf(`{"round_seq":%d}`, round)}
}

// send reports source for one round and checks the outcome, "204" or
// "409 late".
func (d *exitDevice) send(round int64, source, want string) {
	d.e.t.Helper()
	fam := egress.V4
	if netip.MustParseAddr(source).Is6() {
		fam = egress.V6
	}
	d.e.refused(d.valid(fam, round, source), want)
}

func (e *egressEnv) refused(in exitReport, want string) {
	e.t.Helper()
	code, refusal, _ := e.report(in)
	if got := strings.TrimSpace(fmt.Sprintf("%d %s", code, refusal.Code)); got != want {
		e.t.Fatalf("report %s from %q: got %s (%s), want %s", in.body, in.source, got, refusal.Error, want)
	}
}

func (e *egressEnv) admin(path string, status int) (map[string]any, http.Header) {
	e.t.Helper()
	return e.web("admin-session", path, status)
}

func (e *egressEnv) web(session, path string, status int) (map[string]any, http.Header) {
	e.t.Helper()
	raw, h := e.get(session, path, status)
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		e.t.Fatalf("GET %s: %s", path, raw)
	}
	return out, h
}

func (e *egressEnv) get(session, path string, status int) (string, http.Header) {
	e.t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if session != "" {
		req.Header.Set("X-User-Active", "1")
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session})
	}
	w := httptest.NewRecorder()
	e.Handler().ServeHTTP(w, req)
	if w.Code != status {
		e.t.Fatalf("GET %s: want %d, got %d: %s", path, status, w.Code, w.Body)
	}
	return w.Body.String(), w.Header()
}

// shown prints both families of a device as an administrator sees them.
func (d *exitDevice) shown(want string) {
	d.e.t.Helper()
	out, _ := d.e.admin("/api/admin/egress/current?deviceIds="+d.id, 200)
	var got []string
	for _, dev := range out["devices"].([]any) {
		for _, f := range dev.(map[string]any)["families"].([]any) {
			f := f.(map[string]any)
			got = append(got, strings.TrimSpace(fmt.Sprint(f["state"], " ", or(f["ip"], ""))))
		}
	}
	if s := strings.Join(got, ", "); s != want {
		d.e.t.Fatalf("current addresses: %s, want %s", s, want)
	}
}

func or(v, fallback any) any {
	if v == nil {
		return fallback
	}
	return v
}

// segments prints the history of one family, oldest first.
func (d *exitDevice) segments(fam egress.Family) string {
	d.e.t.Helper()
	dev, err := d.e.store.EgressDevices(d.e.t.Context(), []string{d.id})
	if err != nil || len(dev) != 1 {
		d.e.t.Fatal(dev, err)
	}
	page, err := d.e.es.History(d.e.t.Context(), egressstore.Query{TenantID: dev[0].TenantID, DeviceID: d.id, Family: fam, Days: 180, Limit: 100})
	if err != nil {
		d.e.t.Fatal(err)
	}
	var out []string
	for _, r := range page.Records {
		sec := func(t time.Time) float64 { return t.Sub(d.e.start).Seconds() }
		line := fmt.Sprintf("%s %v-%v", r.Event, sec(r.Start), sec(r.End))
		if r.End.IsZero() {
			line = fmt.Sprintf("%s %v-", r.Event, sec(r.Start))
		}
		if !r.Gap {
			line += " " + r.Addr.String()
		}
		out = append([]string{line}, out...)
	}
	return strings.Join(out, ", ")
}

func (d *exitDevice) history(fam egress.Family, want string) {
	d.e.t.Helper()
	if got := d.segments(fam); got != want {
		d.e.t.Fatalf("%s history:\n got %s\nwant %s", fam, got, want)
	}
}

func TestReportsRecordTheSourceOfTheConnection(t *testing.T) {
	for name, device := range map[string]func(*egressEnv) *exitDevice{
		"certificate": (*egressEnv).primary,
		"password":    func(e *egressEnv) *exitDevice { return e.login("laptop") },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEgressEnv(t)
			d := device(e).begin(false)
			if !d.Enabled || d.Session == "" || len(d.Entries) != 2 || d.Entries[0].Origin != "https://v4.accts.test" || d.Entries[1].Origin != "https://v6.accts.test" {
				t.Fatalf("session: %+v", d.SessionResponse)
			}
			if lead := egress.TicketTTL - time.Duration(d.RenewAfterMs)*time.Millisecond; lead < egress.RenewLead || lead > egress.RenewLead+time.Minute {
				t.Fatalf("tickets are renewed %v before they expire", lead)
			}
			d.shown("waiting, waiting")
			d.send(1, exitA6, "204")
			d.shown("waiting, seen " + exitA6)
			d.send(1, exitA4, "204")
			d.send(1, exitA4, "204") // repeated
			d.shown("seen " + exitA4 + ", seen " + exitA6)
			e.at(5)
			d.send(2, exitB4, "204")
			d.shown("seen " + exitB4 + ", waiting")
			d.send(1, exitA4, "409 late")
			d.history(egress.V4, "first 0-0 "+exitA4+", change 5-5 "+exitB4)
			e.at(60)
			d.send(3, exitB4, "409 resync")
			d.shown("unknown, unknown")
		})
	}
}

// Acceptance 13 and 14.
func TestSourceOfAReport(t *testing.T) {
	e := newEgressEnv(t)
	d := e.primary().begin(false)
	base := func() exitReport { return d.valid(egress.V4, 1, exitA4) }

	forged := http.Header{"X-Forwarded-For": {exitB4}, "X-Real-Ip": {exitB4}, "Forwarded": {"for=" + exitB4}}
	untrusted := base()
	untrusted.peer, untrusted.headers = "203.0.113.7:9", forged
	e.refused(untrusted, "503 unavailable")
	for _, values := range [][]string{nil, {""}, {exitA4, exitA4}, {exitA4 + ", " + exitB4}, {exitA4 + ":443"}, {"[" + exitA6 + "]"}, {"8.8.8"}, {"08.8.8.8"}, {"localhost"}} {
		in := base()
		in.source, in.headers = "", http.Header{exitHeader: values}
		if values == nil {
			in.headers = forged
		}
		e.refused(in, "503 unavailable")
	}
	if state, reason, _ := e.Server.egress.health.state(egress.V4); state != "problem" || !strings.Contains(reason, "反向代理") {
		t.Fatalf("a broken entry is reported as %q %q", state, reason)
	}
	for _, private := range []string{"127.0.0.1", "10.1.2.3", "192.168.1.9", "172.20.0.1", "169.254.1.1", "100.64.3.4", "192.0.2.4", "198.51.100.4", "203.0.113.4", "198.18.0.1",
		"0.0.0.0", "224.0.0.1", "255.255.255.255", "::1", "fe80::1", "fd00::1", "2001:db8::1", "::ffff:10.0.0.1", exitA6} {
		in := base()
		in.source = private
		e.refused(in, "422 source")
	}
	d.shown("waiting, waiting")
	d.history(egress.V4, "")
	in := base()
	in.headers = forged
	in.source = "::ffff:" + exitA4 // the same address in another notation
	e.refused(in, "204")
	d.history(egress.V4, "first 0-0 "+exitA4)
	if state, _, _ := e.Server.egress.health.state(egress.V4); state != "ok" {
		t.Fatalf("a working entry is reported as %q", state)
	}

	// Without a proxy only the peer counts.
	e.reopen(func(c *EgressConfig) { c.Source = EgressSource{} })
	d.begin(true)
	direct := base()
	direct.peer, direct.headers = exitB4+":4000", forged
	direct.headers.Set(exitHeader, exitA4)
	e.at(5)
	direct.body = `{"round_seq":2}`
	e.refused(direct, "204")
	d.history(egress.V4, "first 0-0 "+exitA4+", change 5-5 "+exitB4)
	direct = d.valid(egress.V6, 2, "")
	direct.peer = "[" + exitA6 + "]:4000"
	e.refused(direct, "204")
	direct.peer = "[fe80::1%en0]:4000"
	e.refused(direct, "422 source")
}

func TestEgressSettings(t *testing.T) {
	for _, bad := range [][2]string{{"X-Exit", ""}, {"", "127.0.0.1"}, {"X-Forwarded-For", "127.0.0.1"}, {"forwarded", "127.0.0.1"}, {"X Exit", "127.0.0.1"},
		{"X-Exit", "0.0.0.0/0"}, {"X-Exit", "::/0"}, {"X-Exit", "127.0.0.1/33"}, {"X-Exit", "proxy.internal"}, {"X-Exit", "::ffff:127.0.0.1"}} {
		if got, err := ParseEgressSource(bad[0], bad[1]); err == nil {
			t.Errorf("accepted %q %q: %+v", bad[0], bad[1], got)
		}
	}
	src, err := ParseEgressSource(" X-Exit ", "127.0.0.1, ::1,10.0.3.7/24")
	if err != nil || src.Header != "X-Exit" || fmt.Sprint(src.Proxies) != "[127.0.0.1/32 ::1/128 10.0.3.0/24]" {
		t.Fatalf("%+v, %v", src, err)
	}
	for _, bad := range []string{"", "v4.accts.test", "http://v4.accts.test", "https://v4.accts.test/path", "https://user@v4.accts.test", "https://v4.accts.test?x=1", "https://"} {
		if got, err := ParseEgressEntry(bad); err == nil {
			t.Errorf("accepted entry %q as %q", bad, got)
		}
	}
	if got, err := ParseEgressEntry(" https://V4.accts.test:8443/ "); err != nil || got != "https://v4.accts.test:8443" {
		t.Fatalf("%q, %v", got, err)
	}
}

// Acceptance 15.
func TestTicketsOpenNothingElse(t *testing.T) {
	e := newEgressEnv(t)
	a, b := e.primary().begin(false), e.login("other").begin(false)

	// The ticket is refused at the other entry, on the main site and for the
	// other family.
	for _, host := range []string{"v6.accts.test", "accts.test", "v4.accts.test.evil.test", "v4.accts.test:8443", ""} {
		in := a.valid(egress.V4, 1, exitA4)
		in.host = host
		e.refused(in, "401 ticket")
	}
	for _, host := range []string{"V4.accts.test:443", "v4.accts.test."} {
		in := a.valid(egress.V4, 1, exitA4)
		in.host = host
		e.refused(in, "204")
	}
	wrong := a.valid(egress.V4, 1, exitA6)
	e.refused(wrong, "422 source")
	for _, ticket := range []string{"", "x", a.ticket(egress.V4) + "x", a.Session} {
		in := a.valid(egress.V4, 1, exitA4)
		in.ticket = ticket
		e.refused(in, "401 ticket")
	}
	// It is no device credential and no web session.
	for _, path := range []string{egress.SessionPath, "/agent/v1/logout"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+a.ticket(egress.V4))
		req.Header.Set(buildHeader, "700")
		w := httptest.NewRecorder()
		e.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s accepted a ticket: %d", path, w.Code)
		}
	}
	e.web(a.ticket(egress.V4), "/api/admin/egress/current?deviceIds="+a.id, 401)

	for _, body := range []string{"", "{}", `{"round_seq":0}`, `{"round_seq":-1}`, `{"round_seq":1.5}`, `{"round_seq":"1"}`, `{"round_seq":1}{}`,
		`{"round_seq":1,"ip":"1.1.1.1"}`, `{"round_seq":1,"device":"` + a.id + `"}`, `{"round_seq":99999999999999}`, `{"round_seq":1,"pad":"` + strings.Repeat("x", 600) + `"}`} {
		in := b.valid(egress.V4, 1, exitA4)
		in.body = body
		e.refused(in, "400")
	}
	browser := b.valid(egress.V4, 1, exitA4)
	browser.headers = http.Header{"Origin": {"https://v4.accts.test"}}
	e.refused(browser, "403")
	b.history(egress.V4, "")
	a.history(egress.V4, "first 0-0 "+exitA4)
}

func TestTicketLifetime(t *testing.T) {
	e := newEgressEnv(t)
	d := e.primary().begin(false)
	first := *d
	d.send(1, exitA4, "204")

	// Renewal keeps the session and its rounds. The previous tickets still
	// serve requests under way, older ones do not.
	e.at(5)
	d.begin(true)
	second := *d
	if d.Session != first.Session || d.ticket(egress.V4) == first.ticket(egress.V4) {
		t.Fatal("renewal must keep the session and replace the tickets")
	}
	first.send(2, exitA4, "204")
	e.at(10)
	d.begin(true)
	first.send(3, exitA4, "401 ticket")
	second.send(3, exitA4, "204")
	e.at(15)
	d.send(4, exitA4, "204")
	d.history(egress.V4, "first 0-15 "+exitA4)

	// A restart of the server loses the tickets, not the session.
	e.reopen(nil)
	d.send(5, exitA4, "401 ticket")
	e.at(20)
	old := *d
	d.begin(true)
	if d.Session != old.Session {
		t.Fatal("the session did not survive the restart")
	}
	d.send(5, exitA4, "204")
	d.history(egress.V4, "first 0-20 "+exitA4)

	// A new session voids everything before it, also for its own device.
	old = *d
	d.begin(false)
	if d.Session == old.Session {
		t.Fatal("expected a new session")
	}
	old.send(6, exitB4, "401 ticket")
	d.send(1, exitA4, "204")
	d.history(egress.V4, "first 0-20 "+exitA4)

	// Tickets expire on their own.
	e.at(20 + egress.TicketTTL.Seconds())
	d.send(2, exitA4, "401 ticket")
	other := e.login("tidy").begin(false)
	if n := len(e.Server.egress.tickets.all); n != 2 {
		t.Fatalf("%d tickets kept, want the 2 of the other device", n)
	}

	// A leaked ticket cannot flood the database.
	for i := range egressReportsPerMinute {
		code, _, _ := e.report(other.valid(egress.V4, 1, exitA4))
		if code != 204 {
			t.Fatalf("report %d: %d", i, code)
		}
	}
	code, _, h := e.report(other.valid(egress.V4, 1, exitA4))
	if code != 429 || h.Get("Retry-After") != "60" {
		t.Fatalf("flood: %d, Retry-After %q", code, h.Get("Retry-After"))
	}
	other.send(1, exitA6, "204") // the other family has its own allowance
}

// Acceptance 05 and 06.
func TestSignedOutDevicesStopAtOnce(t *testing.T) {
	stop := map[string]func(e *egressEnv, d *exitDevice){
		"logout": func(e *egressEnv, d *exitDevice) { d.post("/agent/v1/logout", map[string]any{}, 200) },
		"revoke": func(e *egressEnv, d *exitDevice) {
			e.call(e.t, "/api/devices/"+d.id+"/revoke", map[string]any{"reason": "test"}, 200)
		},
		"suspend": func(e *egressEnv, d *exitDevice) { e.setStatus("suspended") },
	}
	for name, stop := range stop {
		t.Run(name, func(t *testing.T) {
			e := newEgressEnv(t)
			d := e.login("same name").begin(false)
			d.send(1, exitA4, "204")
			d.send(1, exitA6, "204")
			e.at(5)
			stop(e, d)
			d.send(2, exitB4, "401 ticket")
			d.shown("stopped, stopped")
			if name == "suspend" {
				d.post(egress.SessionPath, egress.SessionRequest{}, 403)
			} else {
				d.post(egress.SessionPath, egress.SessionRequest{}, 401)
			}
			// Nothing is missing while nobody is expected to report.
			e.at(600)
			if err := e.es.Sweep(t.Context()); err != nil {
				t.Fatal(err)
			}
			d.history(egress.V4, "first 0-0 "+exitA4)

			if name == "suspend" {
				e.setStatus("active")
				d.begin(false).send(1, exitA4, "204")
				d.history(egress.V4, "first 0-0 "+exitA4+", restart 600-600 "+exitA4)
				return
			}
			// Signing in again is another device, even with the same name.
			again := e.login("same name").begin(false)
			again.send(1, exitB4, "204")
			again.history(egress.V4, "first 600-600 "+exitB4)
			d.history(egress.V4, "first 0-0 "+exitA4)
			d.shown("stopped, stopped")
		})
	}
}

func (e *egressEnv) setStatus(status string) {
	e.t.Helper()
	req := httptest.NewRequest(http.MethodPatch, "/api/tenants/"+e.tenant, strings.NewReader(fmt.Sprintf(`{"name":"Exit","status":%q,"maxDevices":5}`, status)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "admin-session"})
	w := httptest.NewRecorder()
	e.Handler().ServeHTTP(w, req)
	if w.Code != 200 {
		e.t.Fatalf("set %s: %d %s", status, w.Code, w.Body)
	}
}

// A change that bypasses the handlers is still seen by every report and read.
func TestEligibilityIsCheckedEveryTime(t *testing.T) {
	e := newEgressEnv(t)
	d := e.login("laptop").begin(false)
	d.send(1, exitA4, "204")
	db := rawDB(t, e.dbPath)
	if _, err := db.Exec(`UPDATE tenants SET status='suspended' WHERE id=?`, e.tenant); err != nil {
		t.Fatal(err)
	}
	d.shown("stopped, stopped")
	e.at(5)
	d.send(2, exitB4, "401 ticket")
	d.history(egress.V4, "first 0-0 "+exitA4)
}

// A revocation waits for a report that is being committed, and everything that
// arrives after it began is refused.
func TestRevocationWinsOverReportsUnderWay(t *testing.T) {
	e := newEgressEnv(t)
	d := e.login("racer").begin(false)
	inside, proceed := make(chan struct{}), make(chan struct{})
	e.locate = func(addr netip.Addr) {
		if addr.String() == exitA4 {
			close(inside)
			<-proceed
		}
	}
	codes := make(chan int, 2)
	first := d.valid(egress.V4, 1, exitA4)
	go func() { code, _, _ := e.report(first); codes <- code }()
	<-inside

	revoked := make(chan struct{})
	go func() {
		defer close(revoked)
		e.endEgressDevice(d.id)
	}()
	select {
	case <-revoked:
		t.Fatal("the revocation did not wait for the report under way")
	case <-time.After(50 * time.Millisecond):
	}
	second := d.valid(egress.V6, 1, exitA6)
	go func() { code, _, _ := e.report(second); codes <- code }()
	close(proceed)
	<-revoked
	if a, b := <-codes, <-codes; a+b != 204+401 {
		t.Fatalf("reports ended with %d and %d", a, b)
	}
	d.history(egress.V4, "first 0-0 "+exitA4)
	d.history(egress.V6, "")
}

// The same without a fixed order, for the race detector.
func TestRevocationRacesReports(t *testing.T) {
	e := newEgressEnv(t)
	for i := range 20 {
		d := e.login(fmt.Sprint("racer ", i)).begin(false)
		var wg sync.WaitGroup
		for _, ip := range []string{exitA4, exitA6, exitB4, exitB6} {
			fam := egress.V4
			if strings.Contains(ip, ":") {
				fam = egress.V6
			}
			in := d.valid(fam, 1, ip)
			wg.Go(func() {
				if code, _, _ := e.report(in); code != 204 && code != 401 {
					t.Errorf("report: %d", code)
				}
			})
		}
		e.call(t, "/api/devices/"+d.id+"/revoke", map[string]any{"reason": "test"}, 200)
		before := d.segments(egress.V4) + d.segments(egress.V6)
		wg.Wait()
		if after := d.segments(egress.V4) + d.segments(egress.V6); after != before {
			t.Fatalf("history changed after the revocation:\n%s\n%s", before, after)
		}
	}
}

// Acceptance 23: no success without a commit, no wait without an end.
func TestBusyDatabasesRefuseReports(t *testing.T) {
	for _, busy := range []string{"accts.db", "egress.db"} {
		t.Run(busy, func(t *testing.T) {
			e := newEgressEnv(t)
			d := e.login("laptop").begin(false)
			d.send(1, exitA4, "204")
			path := e.path
			if busy == "accts.db" {
				path = e.dbPath
			}
			lock, err := rawDB(t, path).Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			if busy == "accts.db" {
				// Readers do not wait for another process, only for the shared
				// connection of this one.
				release := holdStoreConnection(t, e.store)
				defer release()
			} else if _, err := lock.ExecContext(t.Context(), "BEGIN IMMEDIATE"); err != nil {
				t.Fatal(err)
			}
			e.at(5)
			started := time.Now()
			d.send(2, exitB4, "503 unavailable")
			if took := time.Since(started); took > 3*time.Second {
				t.Fatalf("the refusal took %v", took)
			}
			if busy == "egress.db" {
				if _, err := lock.ExecContext(t.Context(), "ROLLBACK"); err != nil {
					t.Fatal(err)
				}
				d.history(egress.V4, "first 0-0 "+exitA4)
				d.send(2, exitB4, "204")
			}
		})
	}
}

// holdStoreConnection occupies the only connection to accts.db.
func holdStoreConnection(t *testing.T, st *store.Store) func() {
	t.Helper()
	held, release := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	st.SetClock(func() time.Time {
		// RecordAudit reads the clock inside its transaction.
		if first.CompareAndSwap(false, true) {
			close(held)
			<-release
		}
		return time.Now()
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = st.RecordAudit("", "test", "test", "", "", "")
	}()
	<-held
	return func() { close(release); <-done }
}

func TestAgentLeavesWithoutAGap(t *testing.T) {
	e := newEgressEnv(t)
	d := e.primary().begin(false)
	d.send(1, exitA4, "204")
	old := *d
	d.begin(false)
	// The process that was replaced cannot end the session of its successor.
	old.post(egress.EndPath, egress.EndRequest{Session: old.Session}, 200)
	d.send(1, exitA4, "204")
	d.post(egress.EndPath, egress.EndRequest{}, 400)
	d.post(egress.EndPath, egress.EndRequest{Session: d.Session}, 200)
	d.send(2, exitA4, "401 ticket")
	d.shown("stopped, stopped")
	e.at(100)
	if err := e.es.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	d.history(egress.V4, "first 0-0 "+exitA4)
	d.begin(true).send(1, exitA4, "204")
	d.history(egress.V4, "first 0-0 "+exitA4+", restart 100-100 "+exitA4)
}

// A new server has no devices yet. The console still learns whether the entry
// works. No address is involved, so nobody is written down for it.
func TestObservationWithoutDevices(t *testing.T) {
	e := newEgressEnv(t)
	const path = "/api/admin/egress/current"
	out, _ := e.admin(path, 200)
	if out["problem"] != nil || out["devices"] != nil || out["past"] != nil || len(out["entries"].([]any)) != 2 || out["geo"] == nil || out["serverTime"] == "" {
		t.Fatal(out)
	}
	e.reopen(func(c *EgressConfig) { c.Entries = nil })
	if out, _ := e.admin(path, 200); !strings.Contains(fmt.Sprint(out["problem"]), "没有配置观测入口") {
		t.Fatal(out)
	}
	if out, _ := e.admin("/api/admin/egress/views", 200); len(out["views"].([]any)) != 0 {
		t.Fatal("counted as a look at addresses", out)
	}
	e.web("nobody", path, 401)
}

// Without an entry the server runs, but never looks as if it recorded.
func TestObservationWithoutEntry(t *testing.T) {
	e := newEgressEnv(t)
	d := e.primary().begin(false)
	d.send(1, exitA4, "204")
	pages := []string{"/api/admin/egress/current?deviceIds=" + d.id, "/api/admin/egress/history?tenantId=" + e.device.TenantID}
	broken := func(name, problem string) {
		t.Helper()
		for _, path := range pages {
			if out, _ := e.admin(path, 200); !strings.Contains(fmt.Sprint(out["problem"]), problem) || out["serverTime"] == "" || out["devices"] != nil || out["records"] != nil {
				t.Fatalf("%s: %s: %v", name, path, out)
			}
		}
		var off egress.SessionResponse
		if err := json.Unmarshal(d.post(egress.SessionPath, egress.SessionRequest{Session: d.Session}, 200), &off); err != nil || off.Enabled || off.RetryAfterMs != 600000 || off.Entries != nil {
			t.Fatalf("%s: %+v, %v", name, off, err)
		}
		// Who has looked at addresses stays on record.
		if out, header := e.admin("/api/admin/egress/views", 200); len(out["views"].([]any)) != 1 || !strings.Contains(header.Get("Cache-Control"), "no-store") {
			t.Fatalf("%s: %v", name, out)
		}
	}
	e.admin(pages[0], 200)

	e.reopen(func(c *EgressConfig) { c.Entries = nil })
	in := d.valid(egress.V4, 2, exitB4)
	broken("no entry", "没有配置观测入口，出口 IP 没有在记录")
	e.refused(in, "401 ticket")

	e.Server.egress = newEgressServer(&EgressConfig{Entries: map[egress.Family]string{egress.V4: "https://v4.accts.test"}})
	broken("no database", "观测库无法打开，出口 IP 没有在记录")

	// Not configured at all, as in tests of other parts.
	e.Server.egress = nil
	broken("no configuration", "没有配置观测入口")
	d.post(egress.EndPath, egress.EndRequest{Session: "es_1"}, 200)
	d.post("/agent/v1/logout", map[string]any{}, 200)
	e.RunEgress(t.Context())
}

// Clients up to 0.6.0 name no build. They get no tickets, so nothing of them is
// recorded, but may still end what they began. The others leave their build.
func TestOldClientsDoNotReport(t *testing.T) {
	e := newEgressEnv(t)
	d := e.login("mac")
	ask := func(path, body, build string) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if build != "" {
			req.Header.Set(buildHeader, build)
		}
		resp, err := d.do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		text, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(text)
	}
	for _, build := range []string{"", "0", "unknown"} {
		if code, text := ask(egress.SessionPath, "{}", build); code != http.StatusUpgradeRequired || strings.Contains(text, "ticket") {
			t.Fatalf("build %q: %d %s", build, code, text)
		}
	}
	d.shown("never, never")
	if seen, err := e.store.ClientDevice(d.id); err != nil || seen.Build != 0 {
		t.Fatal(seen, err)
	}
	d.begin(false).send(1, exitA4, "204")
	d.shown("seen " + exitA4 + ", waiting")
	if seen, err := e.store.ClientDevice(d.id); err != nil || seen.Build != 700 {
		t.Fatal(seen, err)
	}
	if code, text := ask(egress.EndPath, `{"session":"`+d.Session+`"}`, ""); code != http.StatusOK {
		t.Fatal(code, text)
	}
	d.shown("stopped, stopped")
}

func TestOneFamilyWithoutEntry(t *testing.T) {
	e := newEgressEnv(t)
	e.reopen(func(c *EgressConfig) { delete(c.Entries, egress.V6) })
	d := e.primary().begin(false)
	if len(d.Entries) != 1 || d.Entries[0].Family != egress.V4 {
		t.Fatalf("entries: %+v", d.Entries)
	}
	d.send(1, exitA4, "204")
	d.shown("seen " + exitA4 + ", unconfigured")
	e.login("silent").shown("never, unconfigured")
	e.at(100)
	if err := e.es.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	d.history(egress.V6, "")
}

// Acceptance 02 and 30: reports have no effect on anything else.
func TestReportsHaveNoSideEffects(t *testing.T) {
	e := newEgressEnv(t)
	d := e.primary()
	db := rawDB(t, e.dbPath)
	pinLastSeen(t, db, d.id)
	dump := func() string {
		var out string
		if err := db.QueryRow(`SELECT (SELECT group_concat(quote(id)||quote(last_seen_at)||quote(last_client_seen_at)||quote(grant_seq)||quote(device_seq)||quote(status)||quote(client_local_state)) FROM devices)
			|| (SELECT count(*) FROM grants) || (SELECT count(*) FROM audit_logs)`).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := dump()
	d.begin(false)
	d.send(1, exitA4, "204")
	d.begin(true)
	e.at(5)
	d.send(2, exitB4, "204")
	d.post(egress.EndPath, egress.EndRequest{Session: d.Session}, 200)
	assertLastSeenPinned(t, db, d.id)
	if after := dump(); after != before {
		t.Fatalf("the licensing database changed:\n%s\n%s", before, after)
	}
}

func TestSessionQuota(t *testing.T) {
	e := newEgressEnv(t)
	d := e.primary()
	for range egressSessionQuota {
		d.begin(false)
	}
	d.post(egress.SessionPath, egress.SessionRequest{}, 429)
	e.login("other").begin(false)
}

// Acceptance 27 and 28: addresses and tickets stay where they belong.
func TestAddressesAndTicketsDoNotLeak(t *testing.T) {
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previous)
	e := newEgressEnv(t)
	d := e.login("laptop").begin(false)
	secrets := []string{exitA4, exitB4, exitA6, exitB6, d.ticket(egress.V4), d.ticket(egress.V6)}
	d.send(1, exitA4, "204")
	d.send(1, exitA6, "204")
	e.at(5)
	d.send(2, exitB4, "204")
	d.send(9, exitB6, "409 resync")
	broken := d.valid(egress.V4, 2, exitB4)
	broken.peer = "[" + exitB6 + "]:1"
	e.refused(broken, "503 unavailable")
	broken = d.valid(egress.V4, 2, exitB4+","+exitA4)
	e.refused(broken, "503 unavailable")
	e.es.Close()
	broken = d.valid(egress.V4, 3, exitB4)
	e.refused(broken, "503 unavailable")
	e.admin("/api/admin/egress/current?deviceIds="+d.id, 503)
	e.admin("/api/admin/egress/history?tenantId="+e.tenant, 503)
	e.reopen(nil)
	e.admin("/api/admin/egress/history?tenantId="+e.tenant+"&deviceId="+d.id, 200)

	tenant := "tenant-session"
	if err := e.store.CreateSession(e.sessionHash(tenant), "tenant", e.tenant, time.Hour); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1200 * time.Millisecond) // the error recorder writes once a second
	log.SetOutput(previous)
	seen := map[string]string{"log": logs.String()}
	for name, session := range map[string]string{"platform state": "admin-session", "tenant state": tenant} {
		seen[name], _ = e.get(session, "/api/state", 200)
	}
	req := httptest.NewRequest(http.MethodGet, "/agent/v1/state", nil)
	resp, err := d.do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode, err)
	}
	raw, _ := io.ReadAll(resp.Body)
	seen["device state"] = string(raw)
	seen["server errors"], _ = e.get("admin-session", "/api/server-errors", 200)
	if !strings.Contains(seen["server errors"], "egress") {
		t.Fatalf("the failures were not recorded: %s", seen["server errors"])
	}
	for _, table := range []string{"audit_logs", "server_errors", "client_reports", "devices"} {
		rows, err := rawDB(t, e.dbPath).Query("SELECT * FROM " + table)
		if err != nil {
			t.Fatal(err)
		}
		seen[table] = dumpRows(t, rows)
	}
	for where, text := range seen {
		for _, secret := range secrets {
			if strings.Contains(text, secret) {
				t.Errorf("%s contains %s", where, secret)
			}
		}
	}
	for _, path := range []string{"/api/admin/egress/current?tenantId=" + e.tenant, "/api/admin/egress/history?tenantId=" + e.tenant, "/api/admin/egress/views"} {
		e.web("", path, 401)
		e.web(tenant, path, 403)
		_, h := e.admin(path, 200)
		if h.Get("Cache-Control") != "private, no-store" {
			t.Errorf("%s: Cache-Control %q", path, h.Get("Cache-Control"))
		}
	}
}

func dumpRows(t *testing.T, rows interface {
	Columns() ([]string, error)
	Next() bool
	Scan(...any) error
	Close() error
}) string {
	t.Helper()
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for rows.Next() {
		values, dst := make([]any, len(cols)), make([]any, len(cols))
		for i := range values {
			dst[i] = &values[i]
		}
		if err := rows.Scan(dst...); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&out, "%s\n", values)
	}
	return out.String()
}

func TestAdminReads(t *testing.T) {
	e := newEgressEnv(t)
	a, b, other := e.login("old laptop").begin(false), e.login("desktop").begin(false), e.primary().begin(false)
	a.send(1, exitA4, "204")
	b.send(1, exitA6, "204")
	other.send(1, exitB4, "204")
	a.post("/agent/v1/logout", map[string]any{}, 200)

	out, _ := e.admin("/api/admin/egress/current?tenantId="+e.tenant, 200)
	raw, _ := json.Marshal(out)
	var got egressCurrentView
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Devices) != 1 || got.Devices[0].ID != b.id || len(got.Past) != 1 || got.Past[0].ID != a.id || got.Past[0].Name != "old laptop" ||
		got.Revision == 0 || got.ServerTime == "" || len(got.Entries) != 2 || got.Geo == nil || got.Geo.Loaded {
		t.Fatalf("current: %s", raw)
	}
	v6 := got.Devices[0].Families[1]
	if v6.IP != exitA6 || v6.Record == 0 || v6.LastSeen != egressTime(e.start) || v6.Place == nil || v6.Place.City != "测试市" || v6.Place.Version != "test 1" {
		t.Fatalf("family: %+v", v6)
	}
	if strings.Contains(string(raw), exitB4) || strings.Contains(string(raw), exitA4) {
		t.Fatalf("another user's or an old address: %s", raw)
	}

	history := func(params string, status int) egressHistoryView {
		t.Helper()
		out, _ := e.admin("/api/admin/egress/history?"+params, status)
		raw, _ := json.Marshal(out)
		var page egressHistoryView
		if err := json.Unmarshal(raw, &page); err != nil {
			t.Fatal(err)
		}
		return page
	}
	page := history("tenantId="+e.tenant+"&limit=1", 200)
	if page.Total != 2 || len(page.Records) != 1 || page.Next == "" || page.Records[0].DeviceName != "desktop" {
		t.Fatalf("first page: %+v", page)
	}
	next := history("tenantId="+e.tenant+"&limit=1&cursor="+page.Next, 200)
	if len(next.Records) != 1 || next.Records[0].IP != exitA4 || next.Next != "" || next.Records[0].DeviceID != a.id {
		t.Fatalf("second page: %+v", next)
	}
	if one := history("tenantId="+e.tenant+"&deviceId="+a.id+"&family=4&days=1", 200); one.Total != 1 {
		t.Fatalf("filtered: %+v", one)
	}
	gateway := e.device.TenantID
	for _, bad := range []string{"", "tenantId=" + gateway + "&deviceId=" + a.id, "tenantId=" + gateway + "&cursor=" + page.Next, "tenantId=" + e.tenant + "&cursor=x",
		"tenantId=" + e.tenant + "&days=181", "tenantId=" + e.tenant + "&days=0", "tenantId=" + e.tenant + "&family=5", "tenantId=" + e.tenant + "&limit=101", "tenantId=" + e.tenant + "&limit=x"} {
		history(bad, 400)
	}
	history("tenantId=t_missing", 404)
	e.admin("/api/admin/egress/current?tenantId=t_missing", 404)
	for _, bad := range []string{"?tenantId=" + e.tenant + "&deviceIds=" + a.id, "?deviceIds=" + strings.Repeat("d,", 201), "?deviceIds=" + strings.Repeat("d", 65)} {
		e.admin("/api/admin/egress/current"+bad, 400)
	}
	if out, _ := e.admin("/api/admin/egress/current?deviceIds="+b.id+",dev_missing,"+other.id, 200); len(out["devices"].([]any)) != 2 {
		t.Fatalf("list: %v", out)
	}

	// Acceptance 26: a deleted user is unreadable at once.
	if _, err := rawDB(t, e.dbPath).Exec(`DELETE FROM tenants WHERE id=?`, e.tenant); err != nil {
		t.Fatal(err)
	}
	history("tenantId="+e.tenant, 404)
	if out, _ := e.admin("/api/admin/egress/current?deviceIds="+b.id, 200); out["devices"] != nil {
		t.Fatalf("deleted user: %v", out)
	}
	if err := e.es.Maintain(t.Context()); err != nil {
		t.Fatal(err)
	}
	if left, err := e.es.Devices(t.Context(), e.tenant); err != nil || len(left) != 0 {
		t.Fatalf("records left: %v, %v", left, err)
	}
}

func TestEveryAccessLeavesARecord(t *testing.T) {
	e := newEgressEnv(t)
	now := time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC)
	e.store.SetClock(func() time.Time { return now })
	if err := e.store.CreateSession(e.sessionHash("second-session"), "platform", "", 100*time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := e.store.CreateSession(e.sessionHash("first-session"), "platform", "", 100*time.Hour); err != nil {
		t.Fatal(err)
	}
	d := e.login("laptop").begin(false)
	d.send(1, exitA4, "204")
	db := rawDB(t, e.dbPath)
	audits := func(want ...string) {
		t.Helper()
		rows, err := db.Query(`SELECT replace(replace(actor||' '||action||' '||tenant_id||' '||target_type||' '||target_id||' '||detail, ?, 'USER'), ?, 'DEVICE') FROM audit_logs WHERE action LIKE 'egress.%' ORDER BY rowid`, e.tenant, d.id)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			got = append(got, line)
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("audit records:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		if _, err := db.Exec(`DELETE FROM audit_logs WHERE action LIKE 'egress.%'`); err != nil {
			t.Fatal(err)
		}
	}
	get := func(session, path string) {
		t.Helper()
		e.web(session, "/api/admin/egress/"+path, 200)
	}
	current, history, list := "current?tenantId="+e.tenant, "history?tenantId="+e.tenant, "current?deviceIds="+d.id
	get("first-session", current)
	get("first-session", history)
	get("first-session", history+"&deviceId="+d.id)
	get("first-session", list)
	e.web("first-session", "/api/admin/egress/history?tenantId="+e.device.TenantID+"&deviceId="+d.id, 400)
	e.web("", "/api/admin/egress/views", 401)
	views, _ := e.web("first-session", "/api/admin/egress/views", 200)
	latest := views["views"].([]any)[0].(map[string]any)
	if len(views["views"].([]any)) != 5 || latest["action"] != "egress.view_history" || latest["detail"] != "已拒绝" || latest["targetId"] != d.id || latest["at"] == "" {
		t.Fatalf("listed views: %v", views)
	}
	snap, err := e.store.BuildSnapshot("platform", "", func(string) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range snap.AuditLogs {
		if strings.HasPrefix(l.Action, "egress.") {
			t.Fatalf("crowds the general record: %+v", l)
		}
	}
	audits("platform_key egress.view_current USER tenant USER 成功", "platform_key egress.view_history USER tenant USER 成功", "platform_key egress.view_history USER device DEVICE 成功",
		"platform_key egress.view_list    成功", "platform_key egress.view_history "+e.device.TenantID+" device DEVICE 已拒绝")

	// Refreshes of an open page are summed up per session.
	for range 12 {
		now = now.Add(5 * time.Second)
		get("first-session", current+"&poll=1")
	}
	audits()
	get("second-session", current+"&poll=1") // never opened explicitly
	audits("platform_key egress.view_current USER tenant USER 成功")
	e.flushEgressViews(false)
	audits()
	now = now.Add(egressViewIdle)
	e.flushEgressViews(false)
	audits("platform_key egress.view_current USER tenant USER 自动刷新 12 次，历时 1 分 0 秒")
	get("first-session", current+"&poll=1")
	audits("platform_key egress.view_current USER tenant USER 成功")

	// Turning a page, or a list of other computers, is never just a refresh.
	other := e.login("desktop").begin(false)
	get("first-session", list+"&poll=1")
	audits("platform_key egress.view_list    成功")
	get("first-session", list+"&poll=1")
	audits()
	get("first-session", "current?poll=1&deviceIds="+other.id)
	audits("platform_key egress.view_list    成功")
	other.send(1, exitB4, "204")
	page, _ := e.web("first-session", "/api/admin/egress/"+history+"&limit=1", 200)
	audits("platform_key egress.view_history USER tenant USER 成功")
	get("first-session", history+"&limit=1&poll=1")
	audits()
	get("first-session", history+"&limit=1&poll=1&cursor="+page["next"].(string))
	audits("platform_key egress.view_history USER tenant USER 成功")
	now = now.Add(egressViewIdle)
	e.flushEgressViews(false)
	if _, err := db.Exec(`DELETE FROM audit_logs WHERE action LIKE 'egress.%'`); err != nil {
		t.Fatal(err)
	}
	get("first-session", current)
	audits("platform_key egress.view_current USER tenant USER 成功")

	// A page left open is written down every hour and at shutdown.
	for range 61 {
		now = now.Add(time.Minute)
		get("first-session", current+"&poll=1")
		e.flushEgressViews(false)
	}
	audits("platform_key egress.view_current USER tenant USER 自动刷新 60 次，历时 60 分 0 秒")
	e.flushEgressViews(true)
	audits("platform_key egress.view_current USER tenant USER 自动刷新 1 次，历时 1 分 0 秒")

	// No record, no address. That includes a page that is already open: at the
	// latest when its refreshes cannot be written down.
	get("first-session", current)
	get("first-session", current+"&poll=1")
	if _, err := db.Exec(`CREATE TRIGGER no_audit BEFORE INSERT ON audit_logs BEGIN SELECT RAISE(ABORT, 'full'); END`); err != nil {
		t.Fatal(err)
	}
	now = now.Add(egressViewSpan)
	get("first-session", current+"&poll=1")
	e.flushEgressViews(false)
	for _, path := range []string{current, history, list, current + "&poll=1"} {
		out, _ := e.web("first-session", "/api/admin/egress/"+path, 500)
		if raw, _ := json.Marshal(out); strings.Contains(string(raw), exitA4) {
			t.Fatalf("%s answered without a record: %s", path, raw)
		}
	}
}

// When the licensing database cannot tell who may report, nothing current is
// shown.
func TestCurrentIsHiddenWhenEligibilityIsUnknown(t *testing.T) {
	e := newEgressEnv(t)
	d := e.login("laptop").begin(false)
	d.send(1, exitA4, "204")
	if _, err := rawDB(t, e.dbPath).Exec(`ALTER TABLE tenants RENAME COLUMN status TO broken`); err != nil {
		t.Fatal(err)
	}
	out, _ := e.admin("/api/admin/egress/current?deviceIds="+d.id, 503)
	if raw, _ := json.Marshal(out); strings.Contains(string(raw), exitA4) {
		t.Fatalf("%s", raw)
	}
	e.at(5)
	d.send(2, exitB4, "503 unavailable")
	if _, err := e.es.Current(t.Context(), []string{d.id}); err != nil || errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestEgressCurrentSupportsMoreThan200ActiveDevices(t *testing.T) {
	e := newEgressEnv(t)
	if err := e.store.UpdateTenant(e.tenant, store.TenantInput{Name: "Exit", MaxDevices: 210}, "platform"); err != nil {
		t.Fatal(err)
	}
	for i := range 205 {
		d := e.login(fmt.Sprintf("dev-%03d", i))
		if i == 0 {
			d.begin(false).send(1, exitA4, "204")
		}
	}
	out, _ := e.admin("/api/admin/egress/current?tenantId="+e.tenant, 200)
	devs := out["devices"].([]any)
	past, _ := out["past"].([]any)
	if len(devs) != 205 {
		t.Fatalf("expected 205 active devices, got %d", len(devs))
	}
	if len(past) != 0 {
		t.Fatalf("expected no active devices misclassified as past, got %d", len(past))
	}
}
