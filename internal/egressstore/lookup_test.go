package egressstore

import (
	"context"
	"fmt"
	"net/netip"
	"path/filepath"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/egress"
)

// ipFixture reports for devices on a clock of its own.
type ipFixture struct {
	t      *testing.T
	s      *Store
	now    time.Time
	path   string
	round  map[string]int64
	sessID map[string]string
}

func newIPFixture(t *testing.T) *ipFixture {
	t.Helper()
	f := &ipFixture{t: t, now: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), path: filepath.Join(t.TempDir(), "egress.db"), round: map[string]int64{}, sessID: map[string]string{}}
	f.open()
	t.Cleanup(func() { f.s.Close() })
	return f
}

func (f *ipFixture) open() {
	f.t.Helper()
	s, err := Open(f.path, Config{Now: func() time.Time { return f.now }})
	if err != nil {
		f.t.Fatal(err)
	}
	f.s = s
}

func (f *ipFixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

// report has a device send n rounds from an address.
func (f *ipFixture) report(device, tenant, ip string, n int) {
	f.t.Helper()
	if f.sessID[device] == "" {
		id, err := f.s.Begin(context.Background(), Device{ID: device, TenantID: tenant, Name: device}, "", []egress.Family{egress.V4})
		f.must(err)
		f.sessID[device], f.round[device] = id, 0
	}
	for range n {
		f.round[device]++
		v, err := f.s.Observe(context.Background(), Sample{DeviceID: device, SessionID: f.sessID[device], Round: f.round[device], Family: egress.V4, Addr: netip.MustParseAddr(ip), At: f.now})
		if err != nil || v != Recorded {
			f.t.Fatal(device, v, err)
		}
		f.now = f.now.Add(egress.Interval)
	}
}

func (f *ipFixture) stop(device string) {
	f.t.Helper()
	f.must(f.s.End(context.Background(), device, ""))
	f.sessID[device] = ""
}

func (f *ipFixture) lookup(ip, raw string, score int) {
	f.t.Helper()
	f.must(f.s.SaveLookup(context.Background(), Lookup{Addr: netip.MustParseAddr(ip), At: f.now, Source: "test", Score: &score, DataAt: f.now, Raw: []byte(raw)}))
}

func (f *ipFixture) count(query string, want int) {
	f.t.Helper()
	var n int
	f.must(f.s.db.QueryRow(query).Scan(&n))
	if n != want {
		f.t.Fatalf("%s: %d, want %d", query, n, want)
	}
}

func TestWatch(t *testing.T) {
	f := newIPFixture(t)
	start := f.now
	f.report("d1", "t1", "8.8.8.8", 3)
	f.report("d1", "t1", "8.8.4.4", 2)
	f.stop("d1")
	f.now = f.now.Add(time.Minute)
	f.report("d1", "t1", "8.8.4.4", 1)
	got, err := f.s.Watch(t.Context(), start, "")
	f.must(err)
	if len(got) != 1 || got[0].DeviceID != "d1" || got[0].TenantID != "t1" || len(got[0].Stretches) != 3 {
		t.Fatalf("%+v", got)
	}
	st := got[0].Stretches
	if st[2].Addr.String() != "8.8.8.8" || !st[2].Start.Equal(start) || st[2].End.Sub(st[2].Start) != 10*time.Second || st[2].Changed || !st[1].Changed || st[0].Changed {
		t.Fatalf("%+v", st)
	}
	if got, err := f.s.Watch(t.Context(), start.Add(time.Minute), "d1"); err != nil || len(got[0].Stretches) != 1 {
		t.Fatal(got, err)
	}
	if got, err := f.s.Watch(t.Context(), start, "other"); err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
	if n, err := f.s.Switches(t.Context(), start); err != nil || n["d1"] != 1 {
		t.Fatal(n, err)
	}
	if u, err := f.s.UsersOf(t.Context(), netip.MustParseAddr("8.8.4.4"), 10); err != nil || len(u) != 2 || !u[0].Open || u[1].Open {
		t.Fatal(u, err)
	}
}

func TestLookupsKeepEveryAnswer(t *testing.T) {
	f := newIPFixture(t)
	addr := netip.MustParseAddr("8.8.8.8")
	f.report("d1", "t1", "8.8.8.8", 1)
	f.lookup("8.8.8.8", `{"a":1}`, 70)
	f.now = f.now.Add(24 * time.Hour)
	f.lookup("8.8.8.8", `{"a":1}`, 70)
	f.now = f.now.Add(24 * time.Hour)
	f.lookup("8.8.8.8", `{"a":2}`, 50)
	all, err := f.s.Lookups(t.Context(), addr, 10)
	f.must(err)
	if len(all) != 3 || *all[0].Score != 50 || *all[2].Score != 70 {
		t.Fatalf("%+v", all)
	}
	f.count("SELECT count(*) FROM ip_raw", 2)
	for i, want := range []string{`{"a":2}`, `{"a":1}`, `{"a":1}`} {
		if raw, err := f.s.LookupRaw(t.Context(), all[i].ID); err != nil || string(raw) != want {
			t.Fatal(i, string(raw), err)
		}
	}
	latest, err := f.s.LatestLookups(t.Context(), []netip.Addr{addr, addr, netip.MustParseAddr("8.8.4.4")})
	if err != nil || len(latest) != 1 || latest[addr].ID != all[0].ID {
		t.Fatal(latest, err)
	}
	if all[0].Flags.VPN != nil || all[0].Reports != nil {
		t.Fatal("what an answer did not say must not look like an answer")
	}
}

// An answer stays while a record of the address is left. The whole text of it
// stays while any answer still refers to it, also one that is much younger.
func TestLookupsAgeOut(t *testing.T) {
	f := newIPFixture(t)
	addr := netip.MustParseAddr("8.8.8.8")
	f.report("d1", "t1", "8.8.8.8", 1)
	f.lookup("8.8.8.8", `{"a":1}`, 70)
	f.now = f.now.Add(100 * 24 * time.Hour)
	f.stop("d1")
	f.report("d1", "t1", "8.8.8.8", 1)
	f.lookup("8.8.8.8", `{"a":1}`, 70)
	f.now = f.now.Add(100 * 24 * time.Hour)
	all, err := f.s.Lookups(t.Context(), addr, 10)
	if err != nil || len(all) != 1 {
		t.Fatal("an expired answer is still shown", all, err)
	}
	f.must(f.s.Maintain(t.Context()))
	f.count("SELECT count(*) FROM ip_lookup", 1)
	if raw, err := f.s.LookupRaw(t.Context(), all[0].ID); err != nil || string(raw) != `{"a":1}` {
		t.Fatal(string(raw), err)
	}
	f.stop("d1")
	f.now = f.now.Add(181 * 24 * time.Hour)
	f.must(f.s.Maintain(t.Context()))
	f.count("SELECT (SELECT count(*) FROM ip_lookup)+(SELECT count(*) FROM ip_raw)", 0)
}

func TestLookupsGoWithTheirUser(t *testing.T) {
	f := newIPFixture(t)
	f.report("d1", "t1", "8.8.8.8", 1)
	f.report("d1", "t1", "8.8.4.4", 1)
	f.stop("d1")
	f.report("d2", "t2", "8.8.4.4", 1)
	f.lookup("8.8.8.8", `{"a":1}`, 70)
	f.lookup("8.8.4.4", `{"a":2}`, 70)
	f.must(f.s.EraseTenant(t.Context(), "t1"))
	if u, err := f.s.UsersOf(t.Context(), netip.MustParseAddr("8.8.4.4"), 10); err != nil || len(u) != 1 || u[0].TenantID != "t2" {
		t.Fatal("a removed user is still shown", u, err)
	}
	f.must(f.s.Maintain(t.Context()))
	f.count("SELECT count(*) FROM ip_lookup", 1)
	f.count("SELECT count(*) FROM ip_raw", 1)
}

func TestCharge(t *testing.T) {
	f := newIPFixture(t)
	charge := func(n int, want bool) {
		t.Helper()
		ok, err := f.s.Charge(t.Context(), netip.MustParseAddr(fmt.Sprintf("8.8.8.%d", n)), 3)
		if err != nil || ok != want {
			t.Fatal(n, ok, err)
		}
	}
	for n := range 3 {
		charge(n, true)
		f.now = f.now.Add(24 * time.Hour)
	}
	charge(3, false)
	charge(1, true) // it counts already
	f.count("SELECT count(*) FROM ip_quota", 3)
	f.now = f.now.Add(27 * 24 * time.Hour) // the first one is 30 days old
	charge(3, true)
	charge(0, false)
	if used, err := f.s.Charged(t.Context()); err != nil || len(used) != 3 {
		t.Fatal(used, err)
	}
	f.must(f.s.Maintain(t.Context()))
	f.count("SELECT count(*) FROM ip_quota", 3)
}

// A database that 0.7.1 made gets the new tables. The version stays, or that
// server would refuse to record anything after a rollback.
func TestExistingDatabaseGetsTheTables(t *testing.T) {
	f := newIPFixture(t)
	f.report("d1", "t1", "8.8.8.8", 1)
	for _, q := range []string{"DROP TABLE ip_lookup", "DROP TABLE ip_raw", "DROP TABLE ip_quota", "DROP INDEX idx_span_ip"} {
		_, err := f.s.db.Exec(q)
		f.must(err)
	}
	f.must(f.s.Close())
	f.open()
	f.lookup("8.8.8.8", `{"a":1}`, 70)
	f.count("PRAGMA user_version", 1)
	f.count("SELECT count(*) FROM span", 1)
}

func TestIPQuotaConcurrentCharges(t *testing.T) {
	f := newIPFixture(t)
	const limit = 5
	for _, unique := range []int{1, 20} {
		done := make(chan error, 40)
		for i := range 40 {
			go func() {
				addr := netip.MustParseAddr(fmt.Sprintf("8.8.8.%d", i%unique))
				ok, err := f.s.Charge(t.Context(), addr, limit)
				if err == nil && !ok && unique == 1 {
					err = fmt.Errorf("repeated address refused")
				}
				done <- err
			}()
		}
		for range 40 {
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
		f.count("SELECT count(*) FROM ip_quota", min(limit, unique))
	}
}
