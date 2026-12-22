package egressstore

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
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
		"unknown device":         {TenantID: "t_a", DeviceID: "zz", Days: 7},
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
