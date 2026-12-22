package egressstore

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/egress"
	"github.com/ninjaz0/oliver-helper-accts/internal/geoip"
)

const day = 86400.0

// insert writes a finished history directly: "kind start end [ip]" in seconds.
func (r *rig) insert(dev string, fam egress.Family, kind string, start, end float64, ip string) {
	r.Helper()
	ms := func(sec float64) int64 { return t0.UnixMilli() + int64(sec*1000) }
	var raw []byte
	if ip != "" {
		raw = netip.MustParseAddr(ip).AsSlice()
	}
	event := EventChange
	if kind == "gap" {
		event = EventGap
	}
	if _, err := r.s.db.Exec(`INSERT INTO span(tenant, device, family, kind, event, open, start_at, end_at, ip, country)
		SELECT tenant, id, ?, ?, ?, 0, ?, ?, ?, 'X' FROM device WHERE device_id = ?`, fam, kind, event, ms(start), ms(end), raw, dev); err != nil {
		r.Fatal(err)
	}
}

func (r *rig) history(q Query) Page {
	r.Helper()
	if q.Limit == 0 {
		q.Limit = MaxPage
	}
	p, err := r.s.History(r.Context(), q)
	if err != nil {
		r.Fatal(err)
	}
	return p
}

func (r *rig) line(rec Record) string {
	sec := func(t time.Time) string {
		if t.IsZero() {
			return ""
		}
		return strings.TrimSuffix(fmt.Sprintf("%.1f", t.Sub(t0).Seconds()), ".0")
	}
	out := fmt.Sprintf("%s/%d", rec.DeviceID, rec.Family)
	if rec.Gap {
		out += " gap"
	} else {
		out += " " + short.Replace(rec.Addr.String())
	}
	out += " " + sec(rec.Start) + "-" + sec(rec.End)
	if rec.StartedBefore {
		out += " started before"
	}
	if rec.Before != nil {
		out += " after " + short.Replace(rec.Before.Addr.String()) + "@" + sec(rec.Before.Last)
	}
	return out
}

func (r *rig) lines(p Page) string {
	var out []string
	for _, rec := range p.Records {
		out = append(out, r.line(rec))
	}
	return strings.Join(out, "\n")
}

func TestHistoryPagesAreStableAndComplete(t *testing.T) {
	r := newRig(t, Config{Locate: func(ip netip.Addr) geoip.Place { return geoip.Place{Country: "中国"} }})
	r.begin("a1")
	r.at(1).begin("a2")
	r.at(1).begin("b1")
	round := map[string]int64{}
	for i := range 40 {
		r.at(1 + float64(5*i))
		for _, dev := range []string{"a1", "a2", "b1"} {
			round[dev]++
			ip := []string{a4, b4}[i%2]
			if dev == "a2" {
				ip = []string{a6, b6}[i/8%2]
			}
			if i%10 != 9 {
				r.want(r.send(dev, round[dev], ip), Recorded)
			}
		}
		r.sweep()
	}
	all := r.history(Query{TenantID: "t_a", Days: 1})
	if all.Next != "" || all.Total != len(all.Records) || all.TotalMore || len(all.Records) < 40 {
		t.Fatalf("%d of %d records, next %q", len(all.Records), all.Total, all.Next)
	}
	for i, rec := range all.Records {
		if rec.DeviceID == "b1" || rec.DeviceName != "Mac "+rec.DeviceID {
			t.Fatalf("foreign or unnamed record %+v", rec)
		}
		if i > 0 {
			prev := all.Records[i-1]
			if rec.Start.After(prev.Start) || rec.Start.Equal(prev.Start) && rec.ID >= prev.ID {
				t.Fatalf("records out of order at %d", i)
			}
		}
	}
	// Walk the pages while new records keep arriving. Nothing repeats, nothing
	// of the first view is lost, and nothing newer slips in.
	for _, size := range []int{1, 7, 30} {
		var got []int64
		q := Query{TenantID: "t_a", Days: 1, Limit: size}
		for {
			p := r.history(q)
			for _, rec := range p.Records {
				got = append(got, rec.ID)
			}
			if q.Cursor == "" {
			}
			if p.Next == "" {
				break
			}
			q.Cursor = p.Next
			r.now = r.now.Add(time.Second)
		}
		var want []int64
		for _, rec := range all.Records {
			want = append(want, rec.ID)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("page size %d: %d records, want %d", size, len(got), len(want))
		}
	}
	for q, want := range map[Query]string{
		{TenantID: "t_a", DeviceID: "a2", Family: 6, Days: 1, Limit: 1}: "a2/6 A 161-191 after B@156",
		{TenantID: "t_a", DeviceID: "a2", Family: 4, Days: 1, Limit: 1}: "a2/4 gap 1-",
		{TenantID: "t_a", DeviceID: "a1", Family: 4, Days: 1, Limit: 2}: "a1/4 A 191-191 after B@186\na1/4 B 186-186 after A@181",
	} {
		if got := r.lines(r.history(q)); got != want {
			t.Errorf("%+v\n got  %s\n want %s", q, got, want)
		}
	}
}

func TestHistoryRejectsMixedQueries(t *testing.T) {
	r := newRig(t, Config{})
	for _, d := range []string{"a1", "a2", "b1"} {
		r.begin(d)
		r.want(r.send(d, 1, a4), Recorded)
		r.want(r.send(d, 1, a6), Recorded)
	}
	first := r.history(Query{TenantID: "t_a", Days: 7, Limit: 1})
	if first.Next == "" || first.Total != 4 {
		t.Fatalf("%+v", first)
	}
	for name, q := range map[string]Query{
		"other user":   {TenantID: "t_b", Days: 7, Cursor: first.Next},
		"other device": {TenantID: "t_a", DeviceID: "a1", Days: 7, Cursor: first.Next},
		"other family": {TenantID: "t_a", Family: 4, Days: 7, Cursor: first.Next},
		"other range":  {TenantID: "t_a", Days: 180, Cursor: first.Next},
		"garbage":      {TenantID: "t_a", Days: 7, Cursor: "%%%"},
		"not json":     {TenantID: "t_a", Days: 7, Cursor: base64.RawURLEncoding.EncodeToString([]byte("x"))},
		"future":       {TenantID: "t_a", Days: 7, Cursor: cursor{Tenant: "t_a", Days: 7, AsOf: r.now.UnixMilli() + 1, Start: 1, ID: 1}.String()},
	} {
		if _, err := r.s.History(t.Context(), q); !errors.Is(err, ErrCursor) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, q := range map[string]Query{
		"device of another user": {TenantID: "t_a", DeviceID: "b1", Days: 7},
		"no user":                {Days: 7},
		"no range":               {TenantID: "t_a"},
		"range too long":         {TenantID: "t_a", Days: 181},
		"bad family":             {TenantID: "t_a", Days: 7, Family: 5},
		"device of unknown user": {TenantID: "t_z", DeviceID: "a1", Days: 7},
	} {
		if _, err := r.s.History(t.Context(), q); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if p := r.history(Query{TenantID: "t_z", Days: 7}); len(p.Records) != 0 || p.Total != 0 {
		t.Errorf("unknown user has records: %+v", p)
	}
	ids := make([]string, MaxDevices+1)
	if _, err := r.s.Current(t.Context(), ids); !errors.Is(err, ErrInvalid) {
		t.Errorf("unbounded device list: %v", err)
	}
}

// Acceptance 25.
func TestWindowCutsRecordsAndEarlierAddresses(t *testing.T) {
	const c6 = "2400:3200::1"
	r := newRig(t, Config{})
	r.begin("a1")
	if err := r.s.End(t.Context(), "a1", ""); err != nil {
		t.Fatal(err)
	}
	r.s.db.Exec("DELETE FROM span")
	r.at(200 * day)
	edge := 20 * day // exactly 180 days ago
	r.insert("a1", 4, "address", edge-900, edge-800, "9.9.9.9")
	r.insert("a1", 4, "address", edge-700, edge-0.001, "149.112.112.112") // last seen just before
	r.insert("a1", 4, "gap", edge-0.001, edge+100, "")                    // reaches in
	r.insert("a1", 4, "address", edge+100, edge+200, a4)
	r.insert("a1", 6, "address", edge-900, edge, a6) // last seen exactly at the edge
	r.insert("a1", 6, "gap", edge+5, edge+50, "")
	r.insert("a1", 6, "address", edge+50, edge+60, b6)
	r.begin("a2")
	if err := r.s.End(t.Context(), "a2", ""); err != nil {
		t.Fatal(err)
	}
	r.insert("a2", 4, "address", edge-900, edge-500, a4)
	r.insert("a2", 4, "gap", edge-500, edge, "") // ends exactly at the edge
	r.insert("a2", 4, "address", edge, edge+10, b4)
	r.insert("a2", 6, "address", edge-900, edge+10, c6)

	want := strings.Join([]string{
		"a1/4 A 1728100-1728200", // the address before the gap has expired
		"a1/6 B 1728050-1728060 after A@1728000",
		"a1/6 gap 1728005-1728050 after A@1728000",
		"a2/4 B 1728000-1728010",
		// These began before the window, the latest record first.
		"a2/6 " + c6 + " 1728000-1728010 started before",
		"a1/6 A 1728000-1728000 started before",
		"a1/4 gap 1728000-1728100 started before",
	}, "\n")
	check := func(when string) {
		t.Helper()
		p := r.history(Query{TenantID: "t_a", Days: 180})
		if got := r.lines(p); got != want || p.Total != 7 {
			t.Fatalf("%s: %d records\n%s\nwant\n%s", when, p.Total, got, want)
		}
	}
	check("before cleaning")
	rev := r.history(Query{TenantID: "t_a", Days: 180}).Revision
	// Cleaning while someone turns the pages neither repeats nor skips a record.
	var paged []string
	for q := (Query{TenantID: "t_a", Days: 180, Limit: 1}); ; {
		p := r.history(q)
		paged = append(paged, r.lines(p))
		if len(paged) == 5 {
			if err := r.s.Maintain(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		if q.Cursor = p.Next; p.Next == "" {
			break
		}
	}
	if got := strings.Join(paged, "\n"); got != want {
		t.Fatalf("paged across a cleaning:\n%s\nwant\n%s", got, want)
	}
	check("after cleaning")
	if now := r.history(Query{TenantID: "t_a", Days: 180}).Revision; now == rev {
		t.Error("removal did not change the revision")
	}
	// The file holds neither expired addresses nor the original start times.
	var old int
	if err := r.s.db.QueryRow("SELECT count(*) FROM span WHERE start_at < ? OR end_at < ?", r.now.Add(-Retention).UnixMilli(), r.now.Add(-Retention).UnixMilli()).Scan(&old); err != nil || old != 0 {
		t.Fatalf("%d expired values left (%v)", old, err)
	}
	r.reopen()
	check("after a restart")

	// A page that was opened long ago does not reach further back than today's window.
	r.insert("a2", 4, "address", 199*day, 200*day, a4)
	p := r.history(Query{TenantID: "t_a", Days: 180, Limit: 1})
	r.at(379 * day)
	p = r.history(Query{TenantID: "t_a", Days: 180, Limit: 50, Cursor: p.Next})
	if got := r.lines(p); got != "" {
		t.Fatalf("old cursor still returns\n%s", got)
	}
	// Once the last record expires the device and the user disappear as well.
	r.at(381 * day)
	if err := r.s.Maintain(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"span", "head", "device", "tenant"} {
		var n int
		if err := r.s.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil || n != 0 {
			t.Errorf("%d rows left in %s (%v)", n, table, err)
		}
	}
}

func TestShorterRangeShowsWhatReachesIn(t *testing.T) {
	r := newRig(t, Config{})
	r.begin("a1")
	r.want(r.send("a1", 1, a4), Recorded)
	r.want(r.send("a1", 1, a6), Recorded)
	r.sweep()
	r.at(3 * day).sweep()
	r.begin("a1")
	r.want(r.send("a1", 1, b4), Recorded)
	if got := r.lines(r.history(Query{TenantID: "t_a", Days: 1})); got != "a1/4 B 259200-259200\na1/6 gap 172800- started before\na1/4 gap 172800-259200 started before" {
		t.Errorf("one day:\n%s", got)
	}
	if got := r.lines(r.history(Query{TenantID: "t_a", Days: 7, Family: 4})); got != "a1/4 B 259200-259200 after A@0\na1/4 gap 5-259200 after A@0\na1/4 A 0-0" {
		t.Errorf("seven days:\n%s", got)
	}
}

func TestOpenRecordsSurviveTheRetentionLimit(t *testing.T) {
	r := newRig(t, Config{})
	r.begin("a1")
	r.want(r.send("a1", 1, a4), Recorded)
	r.at(9.5).sweep()
	r.at(200 * day)
	if err := r.s.Maintain(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.timeline("a1", 4, "gap 1728000-.. clipped")
	if got := r.lines(r.history(Query{TenantID: "t_a", Days: 180, Family: 4})); got != "a1/4 gap 1728000- started before" {
		t.Errorf("history: %s", got)
	}
	// Still marked as cut when the window has not moved past the stored start.
	r.begin("a1")
	r.want(r.send("a1", 1, b4), Recorded)
	r.timeline("a1", 4, "gap 1728000-17280000 clipped, first B 17280000-17280000..")
	// A server that slept for half a year must be able to clean up.
	r.at(400 * day)
	if err := r.s.Maintain(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.sweep()
	if err := r.s.Maintain(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.timeline("a1", 4, "gap 19008000-.. clipped")
}

// More devices than one batch: the row ids are reused later, so nothing may stay
// behind for them.
func TestDevicesWithoutRecordsAreRemovedCompletely(t *testing.T) {
	r := newRig(t, Config{})
	if err := r.s.write(t.Context(), func(tx *sql.Tx) error {
		tenant, err := ensureTenant(tx, "t_a", 1)
		for i := 0; err == nil && i < 2*maintainBatch+100; i++ {
			var res sql.Result
			if res, err = tx.Exec("INSERT INTO device(tenant, device_id) VALUES(?, ?)", tenant, "a"+strconv.Itoa(i)); err == nil {
				id, _ := res.LastInsertId()
				_, err = tx.Exec("INSERT INTO head(device, family) VALUES(?1, 4), (?1, 6)", id)
			}
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	r.begin("b1")
	if err := r.s.Maintain(t.Context()); err != nil {
		t.Fatal(err)
	}
	for table, want := range map[string]int{"head": 2, "device": 1, "tenant": 1} {
		var n int
		if err := r.s.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil || n != want {
			t.Errorf("%s: %d rows, want %d (%v)", table, n, want, err)
		}
	}
}

// Acceptance 26.
func TestDeletedUserBecomesUnreadableAtOnceAndIsErased(t *testing.T) {
	exists, fail := map[string]bool{"t_a": true, "t_b": true}, error(nil)
	r := newRig(t, Config{MissingTenants: func(_ context.Context, ids []string) (gone []string, _ error) {
		for _, id := range ids {
			if !exists[id] {
				gone = append(gone, id)
			}
		}
		return gone, fail
	}})
	for _, d := range []string{"a1", "a2", "b1"} {
		r.begin(d)
		r.want(r.send(d, 1, a4), Recorded)
	}
	for i := range 1200 {
		r.insert("a1", 4, "address", float64(i)-90000, float64(i)-90000, b4)
	}
	exists["t_a"], fail = false, errors.New("accts.db is busy")
	if err := r.s.Maintain(t.Context()); !errors.Is(err, fail) {
		t.Fatalf("maintenance hid the failure: %v", err)
	}
	if p := r.history(Query{TenantID: "t_a", Days: 30}); p.Total != maxCount || !p.TotalMore {
		t.Fatalf("erased although the check failed: %+v", p.Total)
	}
	fail = nil
	// The marker is set, then the server stops before anything is removed.
	if err := r.s.EraseTenant(t.Context(), "t_a"); err != nil {
		t.Fatal(err)
	}
	refused := func() {
		t.Helper()
		if _, err := r.s.History(t.Context(), Query{TenantID: "t_a", Days: 30}); !errors.Is(err, ErrErasing) {
			t.Fatalf("history of a deleted user: %v", err)
		}
		if m, err := r.s.Current(t.Context(), []string{"a1", "a2"}); err != nil || len(m) != 0 {
			t.Fatalf("current of a deleted user: %v %v", m, err)
		}
		if ds, err := r.s.Devices(t.Context(), "t_a"); err != nil || len(ds) != 0 {
			t.Fatalf("devices of a deleted user: %v %v", ds, err)
		}
		if _, err := r.s.Begin(t.Context(), Device{ID: "a3", TenantID: "t_a"}, "", []egress.Family{4}); !errors.Is(err, ErrErasing) {
			t.Fatalf("deleted user may still start: %v", err)
		}
		r.want(r.send("a1", 2, a4), Gone)
	}
	refused()
	r.reopen()
	refused()
	if err := r.s.Maintain(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"SELECT count(*) FROM tenant WHERE tenant_id = 't_a'", "SELECT count(*) FROM device WHERE device_id LIKE 'a%'",
		"SELECT count(*) FROM span WHERE device NOT IN (SELECT id FROM device)", "SELECT count(*) FROM head WHERE device NOT IN (SELECT id FROM device)",
	} {
		var n int
		if err := r.s.db.QueryRow(q).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s = %d (%v)", q, n, err)
		}
	}
	r.timeline("b1", 4, "first A 0-0..")
}

func TestDevicesListsOldComputersToo(t *testing.T) {
	r := newRig(t, Config{})
	r.begin("a1")
	r.want(r.send("a1", 1, a4), Recorded)
	r.s.End(t.Context(), "a1", "")
	r.begin("a2")
	r.begin("b1")
	ds, err := r.s.Devices(t.Context(), "t_a")
	if err != nil || !slices.Equal(ds, []KnownDevice{{"a2", "Mac a2", "macOS", true}, {"a1", "Mac a1", "macOS", false}}) {
		t.Fatalf("%+v %v", ds, err)
	}
}

func TestBackgroundWorkContainsPanics(t *testing.T) {
	err := contained(func(context.Context) error { panic("broken") })(t.Context())
	if err == nil || !strings.Contains(err.Error(), "broken") || !strings.Contains(err.Error(), "query_test.go") {
		t.Fatal(err)
	}
	if err := contained(func(context.Context) error { return nil })(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestBackgroundLoopsRunAndStop(t *testing.T) {
	s, err := Open(t.TempDir()+"/egress.db", Config{})
	if err != nil {
		t.Fatal(err)
	}
	s.StartBackground(t.Context())
	s.StartBackground(t.Context())
	id, err := s.Begin(t.Context(), Device{ID: "a1", TenantID: "t_a"}, "", []egress.Family{4})
	if err != nil {
		t.Fatal(err)
	}
	if v, err := s.Observe(t.Context(), Sample{DeviceID: "a1", SessionID: id, Round: 1, Family: 4, Addr: netip.MustParseAddr(a4), At: s.Now()}); v != Recorded || err != nil {
		t.Fatal(v, err)
	}
	if err := s.EraseTenant(t.Context(), "t_a"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		var n int
		if err := s.db.QueryRow("SELECT count(*) FROM tenant").Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("erasure did not run in the background")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := errors.Join(s.Close(), s.Close()); err != nil {
		t.Fatal(err)
	}
}

// Run with -bench . to see whether one writer keeps up with the devices.
func BenchmarkObserve(b *testing.B) {
	now := t0
	s, err := Open(b.TempDir()+"/egress.db", Config{Now: func() time.Time { return now }})
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	const devices = 200
	var sess [devices]string
	for i := range sess {
		if sess[i], err = s.Begin(b.Context(), Device{ID: fmt.Sprint("d", i), TenantID: "t_a"}, "", []egress.Family{4, 6}); err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	for i := range b.N {
		dev, round := i/2%devices, i/2/devices+1
		if i%(2*devices) == 0 && i > 0 {
			now = now.Add(egress.Interval)
		}
		fam, ip := egress.V4, a4
		if i%2 == 1 {
			fam, ip = egress.V6, a6
		}
		if v, err := s.Observe(b.Context(), Sample{DeviceID: fmt.Sprint("d", dev), SessionID: sess[dev], Round: int64(round), Family: fam, Addr: netip.MustParseAddr(ip), At: now}); v != Recorded || err != nil {
			b.Fatal(v, err)
		}
	}
}

// The clock of the server ran ahead, was put right, and the server restarted.
func TestClockPutBackBeforeARestart(t *testing.T) {
	r := newRig(t, Config{})
	r.at(100).begin("a1")
	r.want(r.send("a1", 1, a4), Recorded)
	r.want(r.send("a1", 1, a6), Recorded)
	r.at(40).reopen()
	r.timeline("a1", 4, "first A 40-40..") // not in the future any more
	r.begin("a1")
	r.at(41)
	r.want(r.send("a1", 1, b4), Recorded)
	r.at(56).sweep()
	r.timeline("a1", 4, "first A 40-40, change B 41-41, gap 46-..")
	r.begin("a1")
	r.at(57)
	r.want(r.send("a1", 1, b4), Recorded)
	r.timeline("a1", 4, "first A 40-40, change B 41-41, gap 46-57, resume B 57-57..")

	// A record that was cut at the retention limit stays visible.
	r.at(200 * day).sweep()
	if err := r.s.Maintain(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.at(200*day - 1).reopen()
	if got := r.lines(r.history(Query{TenantID: "t_a", Days: 180, Family: 4})); got != "a1/4 gap 1727999- started before" {
		t.Fatalf("after the clock went back a second: %q", got)
	}
}

// Whatever a device is stuck in, the sweep looks at it once and goes on.
func TestSweepAlwaysEnds(t *testing.T) {
	asked := 0
	r := newRig(t, Config{Active: func(_ context.Context, ids []string) (map[string]bool, error) {
		asked++
		out := map[string]bool{}
		for _, id := range ids {
			out[id] = true
		}
		return out, nil
	}})
	for i := range 2*sweepBatch + 1 {
		dev := fmt.Sprintf("a%d", i)
		r.begin(dev)
		r.want(r.send(dev, 1, a4), Recorded)
	}
	if _, err := r.s.db.Exec("UPDATE span SET end_at = end_at + 3600000"); err != nil {
		t.Fatal(err)
	}
	r.at(60)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if err := r.s.Sweep(ctx); err != nil || asked != 3 {
		t.Fatalf("%d batches for %d devices: %v", asked, 2*sweepBatch+1, err)
	}
}

// Turning the page while the window moves on neither repeats nor skips records.
func TestPagesWhileTheWindowMoves(t *testing.T) {
	r := newRig(t, Config{})
	for _, dev := range []string{"a1", "a2"} {
		r.begin(dev)
		if err := r.s.End(t.Context(), dev, ""); err != nil {
			t.Fatal(err)
		}
	}
	r.s.db.Exec("DELETE FROM span")
	r.at(200 * day)
	edge := 20 * day
	r.insert("a2", 4, "address", edge-5, edge+500, a4)
	r.insert("a1", 4, "address", edge, edge+500, a4)
	r.insert("a1", 4, "address", edge+600, edge+700, b4)
	r.insert("a1", 6, "address", edge+0.5, edge+500, a6)
	for _, limit := range []int{1, 2, 3} {
		for _, step := range []float64{0, 1, 550} {
			r.at(200 * day)
			r.reopen()
			var ids []int64
			for q := (Query{TenantID: "t_a", Days: 180, Limit: limit}); ; {
				p := r.history(q)
				for _, rec := range p.Records {
					ids = append(ids, rec.ID)
					if cutoff := r.now.Add(-Retention); rec.Start.Before(cutoff) {
						t.Errorf("limit %d, step %v: starts %v, the window at %v", limit, step, rec.Start, cutoff)
					}
				}
				if q.Cursor = p.Next; p.Next == "" {
					break
				}
				r.at(200*day + step)
			}
			seen := map[int64]bool{}
			for _, id := range ids {
				if seen[id] {
					t.Errorf("limit %d, step %v: record %d twice in %v", limit, step, id, ids)
				}
				seen[id] = true
			}
			if step < 500 && len(seen) != 4 {
				t.Errorf("limit %d, step %v: %d records in %v", limit, step, len(seen), ids)
			}
		}
	}
}

// What is shown as present follows the same limit as the history.
func TestCurrentKeepsWithinTheRetention(t *testing.T) {
	r := newRig(t, Config{})
	r.begin("a1")
	r.want(r.send("a1", 1, a4), Recorded)
	r.at(9.5).sweep()
	now := func() map[egress.Family]FamilyNow {
		t.Helper()
		m, err := r.s.Current(t.Context(), []string{"a1"})
		if err != nil {
			t.Fatal(err)
		}
		return m["a1"].Family
	}
	if f := now()[4]; f.State != StateUnknown || !f.Since.Equal(t0.Add(5*time.Second)) {
		t.Fatalf("%+v", f)
	}
	r.at(180*day + 1800)
	if f := now()[4]; f.State != StateUnknown || !f.Since.IsZero() {
		t.Fatalf("shows when it began although that has expired: %+v", f)
	}
	if err := r.s.Maintain(t.Context()); err != nil {
		t.Fatal(err)
	}
	if f := now()[4]; f.State != StateUnknown || !f.Since.IsZero() {
		t.Fatalf("shows where the record was cut: %+v", f)
	}
	r.begin("a1")
	r.want(r.send("a1", 1, a4), Recorded)
	if f := now()[4]; f.State != StateSeen || f.First.IsZero() {
		t.Fatalf("%+v", f)
	}
	if _, err := r.s.db.Exec("UPDATE span SET start_at = start_at - ? WHERE open = 1", Retention.Milliseconds()+1); err != nil {
		t.Fatal(err)
	}
	if f := now()[4]; f.State != StateSeen || !f.First.IsZero() || f.Last.IsZero() {
		t.Fatalf("shows a first observation that has expired: %+v", f)
	}

	// A computer whose records have all expired is not listed, also before
	// the next cleaning.
	r.begin("a2")
	r.want(r.send("a2", 1, a4), Recorded)
	if err := r.s.End(t.Context(), "a2", ""); err != nil {
		t.Fatal(err)
	}
	listed := func() string {
		t.Helper()
		devices, err := r.s.Devices(t.Context(), "t_a")
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, d := range devices {
			ids = append(ids, d.ID)
		}
		return strings.Join(ids, " ")
	}
	if got := listed(); got != "a2 a1" {
		t.Fatal(got)
	}
	r.at(361*day + 1800)
	if got := listed(); got != "a1" {
		t.Fatalf("%q, a2 has expired", got)
	}
}

// A computer that never reported has an empty history. One of another user
// is refused.
func TestHistoryOfADeviceWithoutRecords(t *testing.T) {
	r := newRig(t, Config{})
	r.begin("b1")
	for _, tenant := range []string{"t_unknown", "t_b"} {
		if p := r.history(Query{TenantID: tenant, DeviceID: "a1", Days: 30}); len(p.Records) != 0 || p.Total != 0 || p.AsOf.IsZero() {
			t.Fatalf("%s: %+v", tenant, p)
		}
	}
	r.begin("a1")
	for _, tenant := range []string{"t_unknown", "t_b"} {
		if _, err := r.s.History(t.Context(), Query{TenantID: tenant, DeviceID: "a1", Days: 30}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%s reads a device of another user: %v", tenant, err)
		}
	}
}

// Random histories, compared with the obvious way to select and sort them.
func TestHistoryMatchesASimpleFilter(t *testing.T) {
	seed := uint64(time.Now().UnixNano())
	rnd := rand.New(rand.NewPCG(seed, 1))
	r := newRig(t, Config{})
	devices := []string{"a1", "a2", "b1"}
	type row struct {
		id         int64
		dev        string
		fam        egress.Family
		gap        bool
		start, end float64
	}
	for range 150 {
		if _, err := r.s.db.Exec("DELETE FROM span"); err != nil {
			t.Fatal(err)
		}
		// Edges matter most, so many records begin or end exactly on one.
		asOf := 400 * day
		q := Query{TenantID: "t_a", Days: []int{1, 7, 180}[rnd.IntN(3)], Limit: 1 + rnd.IntN(5)}
		if rnd.IntN(3) == 0 {
			q.DeviceID = "a1"
		}
		if rnd.IntN(3) == 0 {
			q.Family = 4
		}
		from := asOf - float64(q.Days)*day
		r.at(asOf - 1).reopen()
		var rows []row
		for _, dev := range devices {
			r.begin(dev) // a cleaning may have removed it
			if err := r.s.End(t.Context(), dev, ""); err != nil {
				t.Fatal(err)
			}
			for _, fam := range egress.Families {
				at := from - rnd.Float64()*3*day
				for range rnd.IntN(7) {
					if rnd.IntN(4) == 0 && at < from {
						at = from
					}
					end := at + math.Round(rnd.Float64()*float64(q.Days)*day/4)
					if rnd.IntN(4) == 0 && at < from {
						end = from
					}
					x := row{dev: dev, fam: fam, gap: rnd.IntN(3) == 0, start: at, end: min(end, asOf-1)}
					if x.end <= x.start {
						break
					}
					kind, ip := "address", map[egress.Family]string{4: a4, 6: a6}[fam]
					if x.gap {
						kind, ip = "gap", ""
					}
					r.insert(dev, fam, kind, x.start, x.end, ip)
					if err := r.s.db.QueryRow("SELECT max(id) FROM span").Scan(&x.id); err != nil {
						t.Fatal(err)
					}
					rows = append(rows, x)
					at = x.end + math.Round(rnd.Float64()*2)
				}
			}
		}
		if rnd.IntN(2) == 0 {
			r.at(asOf)
			if err := r.s.Maintain(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		var inside, across []row
		for _, x := range rows {
			switch {
			case x.dev[0] != 'a' || q.DeviceID != "" && x.dev != q.DeviceID || q.Family != 0 && x.fam != q.Family,
				x.end < from || x.gap && x.end == from:
			case x.start >= from:
				inside = append(inside, x)
			default:
				across = append(across, x)
			}
		}
		slices.SortFunc(inside, func(a, b row) int { return cmp.Or(cmp.Compare(b.start, a.start), cmp.Compare(b.id, a.id)) })
		slices.SortFunc(across, func(a, b row) int { return cmp.Compare(b.id, a.id) })
		var want, got []string
		for i, x := range append(inside, across...) {
			want = append(want, fmt.Sprint(x.id, i >= len(inside)))
		}
		r.at(asOf)
		for total := -1; ; {
			p := r.history(q)
			if total >= 0 && p.Total != total || p.Total != len(want) {
				t.Fatalf("seed %d: %d in total, want %d", seed, p.Total, len(want))
			}
			total = p.Total
			for _, rec := range p.Records {
				got = append(got, fmt.Sprint(rec.ID, rec.StartedBefore))
			}
			if q.Cursor = p.Next; p.Next == "" {
				break
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("seed %d, %+v\n got  %v\n want %v", seed, q, got, want)
		}
	}
}

func TestHistoryTotalPinnedToAsOfWhenNewSpansArrive(t *testing.T) {
	r := newRig(t, Config{})
	r.begin("a1")
	r.insert("a1", 4, "address", 10, 20, "198.51.100.1")
	r.insert("a1", 4, "address", 30, 40, "198.51.100.2")
	r.at(50)
	p1 := r.history(Query{TenantID: "t_a", Days: 1, Limit: 1})
	if p1.Total != 2 || len(p1.Records) != 1 || p1.Next == "" {
		t.Fatalf("page 1 = %+v", p1)
	}
	// A third span arrives after page 1's AsOf before the client requests page 2.
	r.at(60)
	r.insert("a1", 4, "address", 55, 60, "198.51.100.3")
	p2 := r.history(Query{TenantID: "t_a", Days: 1, Limit: 1, Cursor: p1.Next})
	if p2.Total != 2 || len(p2.Records) != 1 || p2.Next != "" {
		t.Fatalf("page 2 total drifted or cursor leaked new span: %+v", p2)
	}
}
