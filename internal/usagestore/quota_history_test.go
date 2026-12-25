package usagestore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"
)

const fiveHours, week = int64(18000), int64(604800)

// quotaClock moves the clock of a store and reads at that moment.
type quotaClock struct {
	t   *testing.T
	s   *Store
	now int64
}

func (c *quotaClock) at(minutes int64) *quotaClock {
	c.now = baseNow.Unix() + minutes*60
	c.s.SetNow(fixedClock(time.Unix(c.now, 0)))
	return c
}

func (c *quotaClock) read(account, tenant string, left float64, reset int64) {
	c.t.Helper()
	if err := c.s.RecordQuotaReading(QuotaReading{AccountID: account, TenantID: tenant, At: c.now, Windows: []QuotaWindow{{fiveHours, left, reset}}}); err != nil {
		c.t.Fatal(err)
	}
}

// rows are minutes from baseNow and what was left.
func (c *quotaClock) rows(account string) (out [][3]int64) {
	c.t.Helper()
	list, err := c.s.QuotaHistory(account, 0, 1<<40)
	if err != nil {
		c.t.Fatal(err)
	}
	for _, w := range list {
		for _, r := range w.Rows {
			out = append(out, [3]int64{(int64(r[0]) - baseNow.Unix()) / 60, (int64(r[1]) - baseNow.Unix()) / 60, int64(r[2])})
		}
	}
	return out
}

func (c *quotaClock) want(account string, want ...[3]int64) {
	c.t.Helper()
	if got := c.rows(account); !slices.Equal(got, want) {
		c.t.Fatalf("%s: got %v, want %v", account, got, want)
	}
}

func TestQuotaHistoryKeepsOnlyChanges(t *testing.T) {
	c := &quotaClock{t: t, s: newStore(t)}
	reset := baseNow.Unix() + 5*3600
	c.at(0).read("a", "t1", 80, reset)
	c.at(10).read("a", "t1", 80, reset+3) // the time differs a little
	c.at(20).read("a", "t1", 80, reset)
	c.want("a", [3]int64{0, 20, 80})
	c.read("a", "t1", 70, reset) // the same moment, from the server and from a computer
	c.want("a", [3]int64{0, 20, 80})
	c.at(30).read("a", "t1", 70, reset)
	if err := c.s.RecordQuotaReading(QuotaReading{AccountID: "a", TenantID: "t1", At: c.now - 300, Windows: []QuotaWindow{{fiveHours, 75, reset}}}); err != nil {
		t.Fatal(err)
	}
	c.want("a", [3]int64{0, 20, 80}, [3]int64{30, 30, 70})
	c.at(75).read("a", "t1", 70, reset)
	c.at(121).read("a", "t1", 70, reset) // too long without a reading
	c.at(130).read("a", "t2", 70, reset) // somebody else has it now
	c.at(140).read("a", "t2", 70, reset+5*3600)
	c.want("a", [3]int64{0, 20, 80}, [3]int64{30, 75, 70}, [3]int64{121, 121, 70}, [3]int64{130, 130, 70}, [3]int64{140, 140, 70})

	// Nobody uses it: the reset moves on with every reading.
	for m := int64(0); m <= 600; m += 10 {
		c.at(m).read("idle", "", 100, c.now+fiveHours)
	}
	c.want("idle", [3]int64{0, 600, 100})
	// The reset jumps, although what is left looks the same.
	c.at(610).read("idle", "", 100, c.now+2*fiveHours)
	c.want("idle", [3]int64{0, 600, 100}, [3]int64{610, 610, 100})

	for _, bad := range []QuotaReading{{At: 1}, {AccountID: "a"}, {AccountID: "a", At: 1, Windows: []QuotaWindow{{0, 1, 0}}}, {AccountID: "a", At: 1, Windows: []QuotaWindow{{week, 101, 0}}}} {
		if c.s.RecordQuotaReading(bad) == nil {
			t.Fatal("accepted", bad)
		}
	}
	list, err := c.s.QuotaHistory("a", baseNow.Unix()+60*60, baseNow.Unix()+125*60)
	if err != nil || len(list) != 1 || len(list[0].Rows) != 2 {
		t.Fatal("what overlaps the range", list, err)
	}
	raw, _ := json.Marshal(list[0].Rows[1])
	if want := fmt.Sprintf("[%d,%d,70,%d]", baseNow.Unix()+121*60, baseNow.Unix()+121*60, reset); string(raw) != want {
		t.Fatalf("%s, want %s", raw, want)
	}
	if _, err := c.s.QuotaHistory(" ", 0, 1); !errors.Is(err, ErrInvalidFilter) {
		t.Fatal(err)
	}
}

func TestQuotaHistoryAfterTheClockWasWrong(t *testing.T) {
	c := &quotaClock{t: t, s: newStore(t)}
	reset := baseNow.Unix() + 5*3600
	c.at(0).read("a", "", 80, reset)
	c.at(10).read("a", "", 80, reset)
	c.at(40).read("a", "", 80, reset)   // half an hour ahead
	c.at(3000).read("a", "", 60, reset) // two days ahead
	c.at(20).read("a", "", 78, reset)   // set right
	c.want("a", [3]int64{0, 19, 80}, [3]int64{20, 20, 78})
	c.at(30).read("a", "", 77, reset)
	c.want("a", [3]int64{0, 19, 80}, [3]int64{20, 20, 78}, [3]int64{30, 30, 77})
	// A clock that goes back a second is not worth a row.
	c.now--
	c.s.SetNow(fixedClock(time.Unix(c.now, 0)))
	c.read("a", "", 76, reset)
	if n := len(c.rows("a")); n != 3 {
		t.Fatal(n)
	}
}

func probe(account string, at int64, used float64, reset int64) QuotaSample {
	five := fiveHours
	return QuotaSample{AccountID: account, SampledAt: at, PrimaryPercent: &used, PrimaryWindowSeconds: &five, PrimaryResetAt: &reset}
}

// A server without the history leaves checks behind that it does not have.
func TestQuotaHistoryTakesOverOldChecks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	var gone []string
	var broken error
	open := func(minutes int64) *quotaClock {
		t.Helper()
		now := baseNow.Add(time.Duration(minutes) * time.Minute)
		s, err := Open(path, "inst-1", keyCheckWith("secret-1"), Config{Now: fixedClock(now), MissingAccounts: func(_ context.Context, ids []string) ([]string, error) {
			return slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return !slices.Contains(gone, id) }), broken
		}})
		if err != nil {
			t.Fatal(err)
		}
		s.RunMaintenance() // right after the start, in the background
		return &quotaClock{t: t, s: s, now: now.Unix()}
	}
	reset := baseNow.Unix() + 5*3600
	check := func(c *quotaClock, account string, minutes int64, used float64) {
		t.Helper()
		if err := c.s.RecordQuotaSample(probe(account, baseNow.Unix()+minutes*60, used, reset)); err != nil {
			t.Fatal(err)
		}
	}
	c := open(0)
	check(c, "p", -36*24*60, 1) // too old
	check(c, "p", -30, 10)
	check(c, "p", -20, 10)
	check(c, "p", -10, 25)
	check(c, "q", -10, 5)
	check(c, "deleted", -10, 5)
	if _, err := c.s.db.Exec("DROP TABLE quota_history"); err != nil { // as 0.7.2 leaves it
		t.Fatal(err)
	}
	c.s.Close()

	// The first start breaks off. The next one begins anew.
	broken = errors.New("stopped")
	c = open(1)
	if n := count(t, c.s, "SELECT count(*) FROM quota_history"); n != 0 {
		t.Fatal("half of it", n)
	}
	c.s.Close()
	broken, gone = nil, []string{"deleted"}
	c = open(1)
	c.want("p", [3]int64{-30, -20, 90}, [3]int64{-10, -10, 75})
	c.want("q", [3]int64{-10, -10, 95})
	c.want("deleted")
	// From now on a check goes into both.
	c.at(5)
	check(c, "p", 5, 30)
	if err := c.s.RecordQuotaReading(probe("p", c.now, 30, reset).Reading()); err != nil {
		t.Fatal(err)
	}
	c.s.Close()

	// Back to the earlier server for a while, which only knows the checks.
	c = open(20)
	check(c, "p", 15, 31)
	c.s.Close()
	for range 2 {
		c = open(30)
		c.want("p", [3]int64{-30, -20, 90}, [3]int64{-10, -10, 75}, [3]int64{5, 5, 70}, [3]int64{15, 15, 69})
		if n := count(t, c.s, "PRAGMA user_version"); n != 1 {
			t.Fatal("an earlier server would refuse this database", n)
		}
		c.s.Close()
	}
}

func TestQuotaHistoryForgets(t *testing.T) {
	asked := errors.New("busy")
	s, err := Open(filepath.Join(t.TempDir(), "usage.db"), "inst-1", keyCheckWith("secret-1"), Config{Now: fixedClock(baseNow), MissingAccounts: func(_ context.Context, ids []string) ([]string, error) {
		if asked != nil {
			return ids, asked
		}
		return []string{"deleted"}, nil
	}, MissingTenants: func(_ context.Context, ids []string) ([]string, error) {
		if slices.Contains(ids, "") {
			t.Error("asked about nobody")
		}
		return []string{"left"}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c := &quotaClock{t: t, s: s}
	reset := baseNow.Unix() + 100*86400
	const day = 24 * 60
	c.at(-36*day).read("a", "t1", 90, reset)
	c.at(-34*day).read("a", "t1", 80, reset)
	c.at(-10).read("a", "t2", 70, reset)
	c.at(-10).read("deleted", "t1", 70, reset)
	c.at(0)
	s.RunMaintenance()
	c.want("a", [3]int64{-34 * day, -34 * day, 80}, [3]int64{-10, -10, 70})
	if len(c.rows("deleted")) != 1 {
		t.Fatal("deleted although nobody could tell")
	}
	asked = nil
	s.RunMaintenance()
	c.want("deleted")
	if len(c.rows("a")) != 2 {
		t.Fatal(c.rows("a"))
	}

	// So does the time of a user who has been deleted, while the account stays.
	c.read("c", "left", 70, reset)
	c.at(1).read("c", "t2", 70, reset)
	c.at(0)
	s.RunMaintenance()
	c.want("c", [3]int64{1, 1, 70})

	// The use of one customer is erased, not that of the next one.
	if found, err := s.HasTenantData("t1"); err != nil || !found {
		t.Fatal(found, err)
	}
	if _, err := s.RequestTenantErasure("t1"); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ProcessTenantErasures(1); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	c.want("a", [3]int64{-10, -10, 70})
	c.read("b", "t1", 50, reset) // was on its way
	c.want("b")
	c.at(1).read("b", "t1", 50, reset)
	c.want("b", [3]int64{1, 1, 50})

	// What an earlier server erased in between goes, too.
	if _, err := s.db.Exec(`INSERT INTO tenant_erasure_tombstones(tenant_id,erased_before_ms,status,updated_at) VALUES('t2',?,'done',0)`, baseNow.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	c.at(2).read("a", "t2", 60, reset)
	s.RunMaintenance()
	c.want("a", [3]int64{2, 2, 60})
}

func TestQuotaHistoryNeverHoldsUpAnythingElse(t *testing.T) {
	s := newStore(t)
	r := QuotaReading{AccountID: "a", At: baseNow.Unix(), Windows: []QuotaWindow{{week, 40, 0}}}
	for range quotaQueueCap {
		if !s.EnqueueQuotaReading(r) {
			t.Fatal("full too early")
		}
	}
	if s.EnqueueQuotaReading(r) {
		t.Fatal("waits for room")
	}
	if _, err := s.db.Exec("DROP TABLE quota_history"); err != nil {
		t.Fatal(err)
	}
	if s.RecordQuotaReading(r) == nil {
		t.Fatal("no error")
	}
	s.StartBackground(context.Background())
	if !s.EnqueueQuotaSample(probe("a", baseNow.Unix(), 10, 0)) {
		t.Fatal("sample refused")
	}
	for end := time.Now().Add(10 * time.Second); count(t, s, "SELECT count(*) FROM budget_probe") != 1; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the writer stopped")
		}
	}
	s.RunMaintenance()
	var none *Store
	if none.EnqueueQuotaReading(r) {
		t.Fatal("no store")
	}
}

func TestQuotaHistoryBackground(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	s := openAt(t, path, "inst-1", "secret-1", baseNow)
	s.EnqueueQuotaReading(QuotaReading{AccountID: "a", At: baseNow.Unix(), Windows: []QuotaWindow{{week, 40, 0}, {fiveHours, 12.5, 0}}})
	s.Close() // writes what is waiting
	if s.EnqueueQuotaReading(QuotaReading{AccountID: "a", At: 1}) {
		t.Fatal("closed")
	}
	s = openAt(t, path, "inst-1", "secret-1", baseNow)
	defer s.Close()
	list, err := s.QuotaHistory("a", 0, 1<<40)
	if err != nil || len(list) != 2 || list[0].Seconds != fiveHours || list[0].Rows[0][2] != 12.5 || list[1].Seconds != week {
		t.Fatal(list, err)
	}
}

func TestQuotaHistorySeparatesReadingsAcrossErasure(t *testing.T) {
	for _, status := range []string{"pending", "done"} {
		t.Run(status, func(t *testing.T) {
			c := &quotaClock{t: t, s: newStore(t)}
			c.at(-1).read("a", "tenant", 50, 0)
			c.at(0)
			if _, err := c.s.RequestTenantErasure("tenant"); err != nil {
				t.Fatal(err)
			}
			if status == "done" { // an older server finished without knowing quota_history
				if _, err := c.s.db.Exec("UPDATE tenant_erasure_tombstones SET status='done'"); err != nil {
					t.Fatal(err)
				}
			}
			c.at(1).read("a", "tenant", 50, 0)
			c.at(2).read("a", "tenant", 50, 0)
			c.s.RunMaintenance()
			c.want("a", [3]int64{1, 2, 50})
		})
	}
}

func TestQuotaHistoryTrimsContinuousInterval(t *testing.T) {
	c := &quotaClock{t: t, s: newStore(t)}
	const cutoff = -35 * 24 * 60
	c.at(cutoff-20).read("idle", "", 100, 0)
	c.at(cutoff+10).read("idle", "", 100, 0)
	c.at(0)
	c.s.RunMaintenance()
	c.want("idle", [3]int64{cutoff, cutoff + 10, 100})
	c.at(11)
	c.s.RunMaintenance()
	c.want("idle")
}

func TestQuotaHistoryDoesNotWaitForAnotherWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	s := openAt(t, path, "inst-1", "secret-1", baseNow)
	defer s.Close()
	other := openAt(t, path, "inst-1", "secret-1", baseNow)
	defer other.Close()
	tx, err := other.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	s.EnqueueQuotaReading(probe("pool", baseNow.Unix(), 40, 0).Reading())
	start := time.Now()
	s.drainAux(start.Add(closeDrainTimeout))
	if waited := time.Since(start); waited > closeDrainTimeout {
		t.Errorf("chart writer held the usage connection for %s", waited)
	}
	if got := count(t, s, "PRAGMA busy_timeout"); got != 5000 {
		t.Fatalf("changed ledger timeout to %d", got)
	}
}

func TestQuotaHistoryDrainsAfterExistingQueues(t *testing.T) {
	s := newStore(t)
	q := probe("pool", baseNow.Unix(), 40, 0)
	s.EnqueueQuotaReading(q.Reading())
	s.EnqueueQuotaSample(q)
	// The first clock read inside the chart transaction observes queue order.
	s.SetNow(func() time.Time {
		if len(s.quotaCh) != 0 {
			t.Error("existing probe left behind the chart on shutdown")
		}
		return baseNow
	})
	s.drainAux(time.Now().Add(closeDrainTimeout))
	if count(t, s, "SELECT count(*) FROM budget_probe") != 1 || count(t, s, "SELECT count(*) FROM quota_history") != 1 {
		t.Error("did not drain both queues")
	}
}

func TestQuotaHistoryDenseChartBounds(t *testing.T) {
	s := newStore(t)
	const n = 24 * 3600
	start := baseNow.Unix() - n
	if _, err := s.db.Exec(`WITH RECURSIVE samples(i) AS (VALUES(0) UNION ALL SELECT i+1 FROM samples WHERE i+1<?1)
		INSERT INTO quota_history(account_id,window_seconds,from_at,to_at,remaining,reset_at,tenant_id)
		SELECT 'dense',18000,?2+i,?2+i,CASE i WHEN 29 THEN 0 WHEN 30 THEN 100 ELSE 50+i%2 END,0,'t' FROM samples`, n, start); err != nil {
		t.Fatal(err)
	}
	got, err := s.QuotaHistory("dense", start, start+n)
	if err != nil || len(got) != 1 {
		t.Fatal(len(got), err)
	}
	rows := got[0].Rows
	if len(rows) > 4*1441 {
		data, _ := json.Marshal(got)
		t.Fatalf("%d rows in one day, %d JSON bytes", len(rows), len(data))
	}
	if rows[0][0] != float64(start) || rows[len(rows)-1][1] != float64(start+n-1) {
		t.Fatal("missing endpoint")
	}
	lo, hi := 100., 0.
	for i, r := range rows {
		if i > 0 && r[0] <= rows[i-1][1] {
			t.Fatal("out of order", r)
		}
		lo, hi = min(lo, r[2]), max(hi, r[2])
	}
	if lo != 0 || hi != 100 || count(t, s, "SELECT count(*) FROM quota_history") != n {
		t.Fatal("lost extrema or original data")
	}
}

// The first attempt fails while the service goes on recording. The next one
// must not take the newest reading for the end of what is known.
func TestQuotaHistoryRecoversChecksBehindLiveReadings(t *testing.T) {
	c := &quotaClock{t: t, s: newStore(t)}
	c.at(0)
	for _, m := range []int64{-30, -20, -10} {
		if err := c.s.RecordQuotaSample(probe("pool", baseNow.Unix()+m*60, 30, 0)); err != nil {
			t.Fatal(err)
		}
	}
	broken := errors.New("temporarily busy")
	c.s.missing["account_id"] = func(context.Context, []string) ([]string, error) { return nil, broken }
	if err := c.s.importProbes(t.Context()); !errors.Is(err, broken) {
		t.Fatal(err)
	}
	c.read("pool", "", 50, 0)
	broken = nil
	for range 2 {
		if err := c.s.importProbes(t.Context()); err != nil {
			t.Fatal(err)
		}
		c.want("pool", [3]int64{-30, -10, 70}, [3]int64{0, 0, 50})
	}
}

// Many checks are copied in steps, after the start. A step that fails is made
// again, the ones before it are not.
func TestQuotaHistoryCopiesInSteps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	s := openAt(t, path, "inst-1", "secret-1", baseNow)
	const n = 2*maintenanceBatch + 7 // all in the same second
	if _, err := s.db.Exec(`WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<?)
		INSERT INTO budget_probe(account_id,sampled_at,plan,extra,primary_percent,primary_window_seconds)
		SELECT 'pool-'||x,?,'plus',0,50,18000 FROM n`, n, baseNow.Unix()); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = openAt(t, path, "inst-1", "secret-1", baseNow)
	defer s.Close()
	copied := func() int64 { return count(t, s, "SELECT count(*) FROM quota_history") }
	if copied() != 0 {
		t.Fatal("copied before the server answers")
	}
	var mu sync.Mutex
	var asked []int
	s.missing["account_id"] = func(_ context.Context, ids []string) ([]string, error) {
		copied() // would wait forever if the database were held meanwhile
		mu.Lock()
		defer mu.Unlock()
		if asked = append(asked, len(ids)); len(asked) == 2 {
			return nil, errors.New("stopped")
		}
		return nil, nil
	}
	if err := s.importProbes(t.Context()); err == nil || copied() != maintenanceBatch {
		t.Fatal(err, copied())
	}
	s.StartBackground(t.Context())
	for end := time.Now().Add(10 * time.Second); copied() != n; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("not finished", copied())
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(asked[:4], []int{maintenanceBatch, maintenanceBatch, maintenanceBatch, 7}) {
		t.Fatal(asked)
	}
}

// After three months without a pool all checks are gone, and SQLite numbers the
// next ones from the start.
func TestQuotaHistoryFollowsNewNumbers(t *testing.T) {
	c := &quotaClock{t: t, s: newStore(t)}
	c.at(0)
	add := func(minutes int64, used float64) {
		t.Helper()
		if err := c.s.RecordQuotaSample(probe("p", baseNow.Unix()+minutes*60, used, 0)); err != nil {
			t.Fatal(err)
		}
		if err := c.s.importProbes(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	add(-3, 10)
	add(-2, 20)
	if _, err := c.s.db.Exec("DELETE FROM budget_probe"); err != nil {
		t.Fatal(err)
	}
	add(-1, 30)
	c.want("p", [3]int64{-3, -3, 90}, [3]int64{-2, -2, 80}, [3]int64{-1, -1, 70})
}

// Whatever is missed and copied later, and however often, the history is that
// of a server that has recorded every check at once.
func TestQuotaHistoryIsTheSameWhateverIsMissed(t *testing.T) {
	rows := func(s *Store) (out []quotaRow) {
		list, err := s.db.Query("SELECT from_at,to_at,remaining,reset_at FROM quota_history ORDER BY from_at")
		if err != nil {
			t.Fatal(err)
		}
		defer list.Close()
		for list.Next() {
			var next quotaRow
			if err := list.Scan(&next.from, &next.to, &next.remaining, &next.reset); err != nil {
				t.Fatal(err)
			}
			n := len(out)
			if next.from > next.to || n > 0 && next.from <= out[n-1].to {
				t.Fatal("rows overlap", out, next)
			}
			// A check that was copied later can leave a line in two pieces.
			if n == 0 || !out[n-1].extend(next) {
				out = append(out, next)
			}
		}
		return out
	}
	for seed := range uint64(40) {
		rnd := rand.New(rand.NewPCG(seed, 1))
		all, some := newStore(t), newStore(t)
		now, left, reset := baseNow.Unix(), 100., baseNow.Unix()+fiveHours
		for range 120 {
			now += []int64{60, 600, 600, 600, 1800, 7200}[rnd.IntN(6)]
			if now >= reset {
				left, reset = 100, now+fiveHours
			}
			left = max(0, left-float64(rnd.IntN(3)*rnd.IntN(4)))
			clock := fixedClock(time.Unix(now, 0))
			all.SetNow(clock)
			some.SetNow(clock)
			check := probe("p", now, 100-left, reset)
			if err := errors.Join(all.RecordQuotaReading(check.Reading()), some.RecordQuotaSample(check)); err != nil {
				t.Fatal(err)
			}
			if rnd.IntN(3) > 0 {
				if err := some.RecordQuotaReading(check.Reading()); err != nil {
					t.Fatal(err)
				}
			}
			if rnd.IntN(15) == 0 {
				if err := some.importProbes(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := some.importProbes(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got, want := rows(some), rows(all); !slices.Equal(got, want) {
			t.Fatalf("seed %d:\n got %v\nwant %v", seed, got, want)
		}
	}
}

// A window that begins anew within one step of the chart keeps both sides.
func TestQuotaHistoryDenseChartKeepsResets(t *testing.T) {
	s := newStore(t)
	start := baseNow.Unix() - 20*86400
	start -= start % 900
	reset := start + 450
	for i := range int64(90) {
		left, end := 40-float64(i%3), reset
		if at := start + i*10; at >= reset {
			left, end = 100-float64(i-45), reset+fiveHours
		}
		if err := s.RecordQuotaReading(QuotaReading{AccountID: "a", At: start + i*10, Windows: []QuotaWindow{{fiveHours, left, end}}}); err != nil {
			t.Fatal(err)
		}
	}
	list, err := s.QuotaHistory("a", baseNow.Unix()-30*86400, baseNow.Unix())
	if err != nil || len(list) != 1 || len(list[0].Rows) > 4 {
		t.Fatal(list, err)
	}
	rows := list[0].Rows
	first, last := rows[0], rows[len(rows)-1]
	if int64(first[3]) != reset || int64(last[3]) != reset+fiveHours || last[2] != 56 || int64(last[1]) != start+890 {
		t.Fatal(rows)
	}
}

// While the clock is slow, checks seem to lie ahead. They are not lost for that.
func TestQuotaHistoryWaitsForTheRightTime(t *testing.T) {
	c := &quotaClock{t: t, s: newStore(t)}
	for i := range int64(2*maintenanceBatch + 10) {
		at := baseNow.Unix() + (i-2000)*60
		if i%100 == 7 {
			at = baseNow.Unix() - 3000*60 // stored late, long past in any case
		}
		if err := c.s.RecordQuotaSample(probe("p"+strconv.FormatInt(i%100, 10), at, 10, 0)); err != nil {
			t.Fatal(err)
		}
	}
	checks := func() int64 {
		t.Helper()
		if err := c.s.importProbes(t.Context()); err != nil {
			t.Fatal(err)
		}
		return count(t, c.s, `SELECT count(*) FROM budget_probe p WHERE EXISTS(SELECT 1 FROM quota_history h
			WHERE h.account_id=p.account_id AND h.from_at<=p.sampled_at AND h.to_at>=p.sampled_at)`)
	}
	marked := func() int64 { return count(t, c.s, "SELECT CAST(v AS INTEGER) FROM meta WHERE k='"+probesThrough+"'") }
	const all = 2*maintenanceBatch + 10
	c.at(-1800) // the first two hundred are over
	if got := checks(); got < 200 || got == all || marked() != 201 {
		t.Fatal(got, marked())
	}
	if n := count(t, c.s, "SELECT count(*) FROM quota_history WHERE account_id='p7'"); n != 1 {
		t.Fatal("what comes after them waits, too", n)
	}
	c.at(0)
	for range 2 {
		if got := checks(); got != all || marked() != all {
			t.Fatal(got, marked())
		}
	}
}
