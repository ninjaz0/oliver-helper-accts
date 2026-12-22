package agent_test

import (
	"context"
	"encoding/json"
	"log"
	"net"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/egress"
	"github.com/ninjaz0/oliver-helper-accts/internal/egressstore"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/scheduler"
	"github.com/ninjaz0/oliver-helper-accts/internal/server"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// egressEntry is the reverse proxy in front of one entry. It is what knows the
// source address, which a test can choose here.
type egressEntry struct {
	*httptest.Server
	source   atomic.Value
	requests atomic.Int64
}

func newEgressEntry(t *testing.T, addr, source string, upstream *atomic.Pointer[url.URL]) *egressEntry {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Skip("this computer has no loopback address of both families: ", err)
	}
	e := &egressEntry{}
	e.source.Store(source)
	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		e.requests.Add(1)
		r.SetURL(upstream.Load())
		r.Out.Host = r.In.Host
		r.Out.Header.Set("X-Exit-Source", e.source.Load().(string))
	}}
	e.Server = httptest.NewUnstartedServer(proxy)
	e.Listener.Close()
	e.Listener = ln
	e.Config.ErrorLog = log.New(t.Output(), "entry: ", 0)
	e.StartTLS()
	t.Cleanup(e.Close)
	return e
}

// The whole way over real sockets: from a computer that never hosted anything,
// through both entries, into the history that administrators see.
func TestEgressReachesTheHistory(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var upstream atomic.Pointer[url.URL]
	v4 := newEgressEntry(t, "127.0.0.1:0", "8.8.8.8", &upstream)
	v6 := newEgressEntry(t, "[::1]:0", "2001:4860:4860::8888", &upstream)

	v, err := vault.New(make([]byte, 32))
	check(err)
	db, err := store.Open(filepath.Join(t.TempDir(), "gateway.db"), v)
	check(err)
	defer db.Close()
	history, err := egressstore.Open(filepath.Join(t.TempDir(), "egress.db"), egressstore.Config{Active: db.ActiveDevices, MissingTenants: db.MissingTenants})
	check(err)
	defer history.Close()
	source, err := server.ParseEgressSource("X-Exit-Source", "127.0.0.1")
	check(err)
	oa := oauth.NewClient()
	defer oa.CloseIdleConnections()
	h := hub.New()
	srv := server.New(db, oa, scheduler.New(db, oa, h, scheduler.DefaultConfig()), h, server.Config{
		AdminKey: "admin-fixture-12345678901234567",
		Egress: &server.EgressConfig{Store: history, Enabled: true, Source: source,
			Entries: map[egress.Family]string{egress.V4: v4.URL, egress.V6: v6.URL}},
	})
	defer srv.Shutdown()
	ts := httptest.NewTLSServer(srv.Handler())
	defer ts.Close()
	main, err := url.Parse(ts.URL)
	check(err)
	upstream.Store(main)
	for _, e := range []*egressEntry{v4, v6} {
		e.Config.Handler.(*httputil.ReverseProxy).Transport = ts.Client().Transport
	}
	tenant, err := db.CreateTenant(store.TenantInput{Name: "demo", Username: "demo", Password: "password-managed-1", MaxDevices: 2}, "platform")
	check(err)

	t.Setenv("OLIVER_ACCTS_SERVER_URL", ts.URL)
	t.Setenv("OLIVER_ACCTS_CA", writeCertPEM(t, ts))
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	start := func() *agent.Core {
		core, err := agent.NewCore(dir, "", []string{t.TempDir()})
		check(err)
		core.DesktopRunning = func() bool { return false }
		go func() { _ = core.Run(t.Context()) }()
		check(core.WaitReady(ctx))
		return core
	}
	core := start()
	defer func() { core.ShutdownLocal(context.Background()) }()

	records := func() []egressstore.Record {
		t.Helper()
		page, err := history.History(ctx, egressstore.Query{TenantID: tenant, Days: 1, Limit: 50})
		check(err)
		return page.Records
	}
	var device string
	states := func() map[egress.Family]egressstore.State {
		t.Helper()
		now, err := history.Current(ctx, []string{device})
		check(err)
		out := map[egress.Family]egressstore.State{}
		for fam, f := range now[device].Family {
			out[fam] = f.State
		}
		return out
	}
	wait := func(what string, ok func() bool) {
		t.Helper()
		for until := time.Now().Add(4 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(until) {
				t.Fatalf("%s: %+v %v", what, records(), states())
			}
		}
	}
	both := func(want egressstore.State) func() bool {
		return func() bool { s := states(); return s[egress.V4] == want && s[egress.V6] == want }
	}

	time.Sleep(200 * time.Millisecond)
	if n := v4.requests.Load() + v6.requests.Load(); n != 0 {
		t.Fatal(n, "observations before the login")
	}
	if _, err := os.Stat(filepath.Join(dir, "egress.lock")); !os.IsNotExist(err) {
		t.Fatal("active before the login", err)
	}

	login := json.RawMessage(`{"username":"demo","password":"password-managed-1"}`)
	_, err = core.Call(ctx, "login", login)
	check(err)
	device = core.Snapshot().Config.DeviceID
	wait("first round", both(egressstore.StateSeen))
	if s := core.Snapshot(); s.ConnectionState != "disconnected" {
		t.Fatal("observation started hosting", s.ConnectionState)
	}
	got := records()
	if len(got) != 2 {
		t.Fatalf("%+v", got)
	}
	for _, r := range got {
		if want := map[egress.Family]string{4: "8.8.8.8", 6: "2001:4860:4860::8888"}[r.Family]; r.Addr.String() != want || r.Event != egressstore.EventFirst || !r.Open {
			t.Fatalf("%+v", r)
		}
	}

	// The shell of a Mac without a Core takes over and keeps the records open.
	observer, stop := context.WithCancel(ctx)
	defer stop()
	ended := make(chan struct{})
	go func() { defer close(ended); agent.ObserveEgress(observer, dir, "") }()
	time.Sleep(100 * time.Millisecond)
	before := v4.requests.Load()
	check(core.ShutdownLocal(ctx))
	wait("handover", func() bool { return v4.requests.Load() > before && both(egressstore.StateSeen)() })
	// Its login is the one on disk, so the address of the next round counts.
	v4.source.Store("1.1.1.1")
	stop()
	<-ended
	wait("full exit", both(egressstore.StateStopped))
	core = start()
	wait("next start", func() bool { return len(records()) == 3 })
	got = records()
	slices.SortFunc(got, func(a, b egressstore.Record) int { return int(a.ID - b.ID) })
	if got[2].Event != egressstore.EventChange || got[2].Addr.String() != "1.1.1.1" || got[2].Before == nil || got[2].Before.Addr.String() != "8.8.8.8" {
		t.Fatalf("%+v", got)
	}

	_, err = core.Call(ctx, "logout", nil)
	check(err)
	wait("sign-out", both(egressstore.StateStopped))
	n4, n6 := v4.requests.Load(), v6.requests.Load()
	time.Sleep(egress.Interval + 200*time.Millisecond)
	if v4.requests.Load() != n4 || v6.requests.Load() != n6 {
		t.Fatal("observed after the sign-out")
	}
	for _, r := range records() {
		if r.Open || r.Gap {
			t.Fatalf("not closed by the sign-out: %+v", r)
		}
	}
}
