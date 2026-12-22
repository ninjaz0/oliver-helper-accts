package egressstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/egress"
	"github.com/ninjaz0/oliver-helper-accts/internal/geoip"
)

// Well-known resolver addresses stand in for exits. Documentation ranges
// would be refused as not public.
const (
	a4 = "8.8.8.8"
	b4 = "1.1.1.1"
	a6 = "2001:4860:4860::8888"
	b6 = "2606:4700:4700::1111"
)

var t0 = time.Date(2026, 12, 21, 2, 0, 0, 0, time.UTC)

type rig struct {
	*testing.T
	s    *Store
	path string
	cfg  Config
	now  time.Time
	sess map[string]string
}

func newRig(t *testing.T, cfg Config) *rig {
	r := &rig{T: t, path: filepath.Join(t.TempDir(), "egress.db"), now: t0, sess: map[string]string{}, cfg: cfg}
	r.cfg.Now = func() time.Time { return r.now }
	r.reopen()
	t.Cleanup(func() { r.s.Close() })
	return r
}

// reopen restarts the server: everything held in memory is lost.
func (r *rig) reopen() {
	r.Helper()
	if r.s != nil {
		if err := r.s.Close(); err != nil {
			r.Fatal(err)
		}
	}
	s, err := Open(r.path, r.cfg)
	if err != nil {
		r.Fatal(err)
	}
	r.s = s
}

func (r *rig) at(sec float64) *rig {
	r.now = t0.Add(time.Duration(math.Round(sec*1000)) * time.Millisecond)
	return r
}

func tenantOf(dev string) string { return "t_" + dev[:1] }

func (r *rig) begin(dev string) {
	r.Helper()
	id, err := r.s.Begin(r.Context(), Device{ID: dev, TenantID: tenantOf(dev), Name: "Mac " + dev, OS: "macOS"}, "", []egress.Family{4, 6})
	if err != nil {
		r.Fatal(err)
	}
	r.sess[dev] = id
}

func (r *rig) send(dev string, round int64, ip string) Verdict {
	r.Helper()
	addr := netip.MustParseAddr(ip)
	_, fam, _ := egress.Public(addr)
	v, err := r.s.Observe(r.Context(), Sample{DeviceID: dev, SessionID: r.sess[dev], Round: round, Family: fam, Addr: addr, At: r.now})
	if err != nil {
		r.Fatal(err)
	}
	return v
}

func (r *rig) want(v, want Verdict) {
	r.Helper()
	if v != want {
		r.Fatalf("verdict = %v, want %v", v, want)
	}
}

func (r *rig) sweep() {
	r.Helper()
	if err := r.s.Sweep(r.Context()); err != nil {
		r.Fatal(err)
	}
}

var short = strings.NewReplacer(a4, "A", b4, "B", a6, "A", b6, "B")

// spans prints the stored timeline: "first A 0-5, gap 5-20, resume A 20-..".
func (r *rig) spans(dev string, fam egress.Family) string {
	r.Helper()
	rows, err := r.s.db.Query(`SELECT s.event, s.kind, s.open, s.clipped, s.start_at, s.end_at, s.ip FROM span s JOIN device d ON d.id = s.device
		WHERE d.device_id = ? AND s.family = ? ORDER BY s.start_at, s.id`, dev, fam)
	if err != nil {
		r.Fatal(err)
	}
	defer rows.Close()
	sec := func(ms int64) string { return strconv.FormatFloat(float64(ms-t0.UnixMilli())/1000, 'f', -1, 64) }
	var out []string
	for rows.Next() {
		var event, kind string
		var open, clipped bool
		var start int64
		var end sql.NullInt64
		var ip []byte
		if err := rows.Scan(&event, &kind, &open, &clipped, &start, &end, &ip); err != nil {
			r.Fatal(err)
		}
		line := event
		if addr, ok := netip.AddrFromSlice(ip); ok {
			line += " " + short.Replace(addr.String())
		}
		line += " " + sec(start) + "-"
		if end.Valid {
			line += sec(end.Int64)
		}
		if open {
			line += ".."
		}
		if clipped {
			line += " clipped"
		}
		out = append(out, line)
	}
	return strings.Join(out, ", ")
}

func (r *rig) timeline(dev string, fam egress.Family, want string) {
	r.Helper()
	if got := r.spans(dev, fam); got != want {
		r.Fatalf("%v timeline\n got  %s\n want %s", fam, got, want)
	}
}

// current checks "A", "waiting", "unknown" or "stopped" for IPv4 and IPv6.
func (r *rig) current(dev, want4, want6 string) {
	r.Helper()
	m, err := r.s.Current(r.Context(), []string{dev})
	if err != nil {
		r.Fatal(err)
	}
	for fam, want := range map[egress.Family]string{4: want4, 6: want6} {
		f := m[dev].Family[fam]
		got := string(f.State)
		if f.State == StateSeen {
			got = short.Replace(f.Addr.String())
		} else if f.Addr.IsValid() || f.Place != (geoip.Place{}) || !f.Last.IsZero() {
			r.Errorf("%v state %s still carries an address: %+v", fam, f.State, f)
		}
		if got != want {
			r.Errorf("at %v: current %v = %s, want %s", r.now.Sub(t0), fam, got, want)
		}
	}
}

func TestDatabaseFileIsPrivateAndReclaimsSpace(t *testing.T) {
	r := newRig(t, Config{})
	if runtime.GOOS != "windows" {
		info, err := os.Stat(r.path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("mode %v %v", info.Mode(), err)
		}
	}
	for q, want := range map[string]string{"auto_vacuum": "2", "secure_delete": "1", "temp_store": "2", "journal_mode": "wal", "synchronous": "1", "user_version": "1"} {
		var got string
		if err := r.s.db.QueryRow("PRAGMA " + q).Scan(&got); err != nil || got != want {
			t.Errorf("%s = %s, want %s (%v)", q, got, want, err)
		}
	}
	if _, err := r.s.db.Exec("PRAGMA user_version = 99"); err != nil {
		t.Fatal(err)
	}
	if err := r.s.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err := Open(r.path, Config{}); err == nil {
		s.Close()
		t.Fatal("opened a database of a newer version")
	}
	if _, err := Open("", Config{}); err == nil {
		t.Fatal("empty path accepted")
	}
}

// Acceptance 21 and the example table in docs/egress-ip/README.md.
func TestEveryChangeAndGapIsKept(t *testing.T) {
	r := newRig(t, Config{})
	r.begin("a1")
	for i, ip := range []string{a4, a4, b4, a4, "", "", a4} {
		r.at(float64(5 * i))
		if ip != "" {
			r.want(r.send("a1", int64(i+1), ip), Recorded)
		}
		// IPv6 answers every round and changes inside one /64.
		r.want(r.send("a1", int64(i+1), fmt.Sprintf("2001:4860:4860::%x", 1+i/3)), Recorded)
		r.sweep()
	}
	r.timeline("a1", 4, "first A 0-5, change B 10-10, change A 15-15, gap 20-30, resume A 30-30..")
	r.timeline("a1", 6, "first 2001:4860:4860::1 0-10, change 2001:4860:4860::2 15-25, change 2001:4860:4860::3 30-30..")
}

// Acceptance 20: nothing arrives any more, and the sweep finds out.
func TestSilenceOpensOneGapFromTheFirstMissingRound(t *testing.T) {
	r := newRig(t, Config{})
	r.begin("a1")
	r.want(r.send("a1", 1, a4), Recorded)
	r.want(r.send("a1", 1, a6), Recorded)
	r.at(7.999)
	r.current("a1", "A", "A")
	r.at(8)
	r.current("a1", "unknown", "unknown")
	m, _ := r.s.Current(t.Context(), []string{"a1"})
	if since := m["a1"].Family[4].Since; !since.Equal(t0.Add(5 * time.Second)) {
		t.Errorf("gap since %v", since)
	}
	r.at(9.4).sweep()
	r.timeline("a1", 4, "first A 0-0..")
	for sec := 9.5; sec < 3600; sec += 60 {
		r.at(sec).sweep()
	}
	r.timeline("a1", 4, "first A 0-0, gap 5-..")
	r.timeline("a1", 6, "first A 0-0, gap 5-..")
	// Signing out ends the gap. The time without a login is not a failure.
	r.at(3600)
	if err := r.s.End(t.Context(), "a1", ""); err != nil {
		t.Fatal(err)
	}
	r.at(7200).sweep()
	r.timeline("a1", 4, "first A 0-0, gap 5-3600")
	r.current("a1", "stopped", "stopped")
}

// Acceptance 18 and 19.
func TestFamiliesSettleIndependently(t *testing.T) {
	r := newRig(t, Config{})
	r.begin("a1")
	r.current("a1", "waiting", "waiting")
	r.at(0.2)
	r.want(r.send("a1", 1, a6), Recorded)
	r.current("a1", "waiting", "A")
	r.at(0.9)
	r.want(r.send("a1", 1, a4), Recorded)
	r.current("a1", "A", "A")
	r.want(r.send("a1", 1, b4), Repeated)

	// Round 2 brings only IPv4. The old IPv6 value is hidden at once.
	r.at(5.3)
	r.want(r.send("a1", 2, a4), Recorded)
	r.current("a1", "A", "waiting")
	// Due at 5.2 (first arrival + 5), so the round closes at 8.2.
	r.at(8.199)
	r.current("a1", "A", "waiting")
	r.at(8.2)
	r.current("a1", "A", "unknown")
	r.want(r.send("a1", 2, a6), Late)
	r.want(r.send("a1", 1, a6), Late)
	r.at(9.7).sweep()
	r.timeline("a1", 6, "first A 0.2-0.2, gap 5.2-..")
	r.timeline("a1", 4, "first A 0.9-5.3..")

	r.at(10.3)
	r.want(r.send("a1", 3, a4), Recorded)
	r.current("a1", "A", "unknown")
	r.at(10.8)
	r.want(r.send("a1", 3, a6), Recorded)
	r.current("a1", "A", "A")
	r.timeline("a1", 6, "first A 0.2-0.2, gap 5.2-10.8, resume A 10.8-10.8..")
	r.timeline("a1", 4, "first A 0.9-10.3..")
}

func TestSecondFamilyMayFollowUntilTheEarlierDeadline(t *testing.T) {
	// The round opens early: three seconds after its first arrival count.
	r := newRig(t, Config{})
	r.begin("a1")
	r.at(2.8)
	r.want(r.send("a1", 1, a4), Recorded)
	r.want(r.send("a1", 1, a6), Recorded)
	r.at(5.1) // due at 7.8
	r.want(r.send("a1", 2, a4), Recorded)
	r.at(8.099)
	r.current("a1", "A", "waiting")
	r.want(r.send("a1", 2, a6), Recorded)
	r.timeline("a1", 6, "first A 2.8-8.099..")

	// The round opens late: three seconds after its due time count.
	r = newRig(t, Config{})
	r.begin("a1")
	r.want(r.send("a1", 1, a4), Recorded)
	r.want(r.send("a1", 1, a6), Recorded)
	r.at(7.5) // due at 5
	r.want(r.send("a1", 2, a4), Recorded)
	r.at(8)
	r.current("a1", "A", "unknown")
	r.want(r.send("a1", 2, a6), Late)
}

func TestSkippedRoundsAreSettledByTheNextOne(t *testing.T) {
	r := newRig(t, Config{})
	r.begin("a1")
	r.want(r.send("a1", 1, a4), Recorded)
	r.want(r.send("a1", 1, a6), Recorded)
	// Round 2 never arrives and round 3 is a little early. No sweep ran.
	r.at(7.9)
	r.want(r.send("a1", 3, a4), Recorded)
	r.timeline("a1", 4, "first A 0-0, gap 5-7.9, resume A 7.9-7.9..")
	r.timeline("a1", 6, "first A 0-0, gap 5-..")
	r.current("a1", "A", "unknown")
	r.at(8)
	r.want(r.send("a1", 2, a6), Late)
	r.want(r.send("a1", 3, a6), Recorded)
	r.timeline("a1", 6, "first A 0-0, gap 5-8, resume A 8-8..")
}

// Acceptance 17 and 30: neither a burst after sleep nor a runaway client can
// add more than one sample per slot.
func TestRoundsOutsideTheScheduleAreRefused(t *testing.T) {
	r := newRig(t, Config{})
	r.begin("a1")
	r.want(r.send("a1", 1, a4), Recorded)
	r.at(1)
	r.want(r.send("a1", 2, b4), Resync)  // four seconds early
	r.want(r.send("a1", 90, b4), Resync) // far ahead
	r.at(65)
	r.want(r.send("a1", 2, b4), Resync) // the schedule stood still during sleep
	r.want(r.send("a1", 12, b4), Resync)
	r.sweep()
	r.timeline("a1", 4, "first A 0-0, gap 5-..")
	r.want(r.send("a1", 14, b4), Recorded) // round 14 is due at 65
	r.timeline("a1", 4, "first A 0-0, gap 5-65, resume B 65-65..")

	// Round 1 has until the next slot, the agent first needs the answer.
	r.at(100).begin("a1")
	r.at(104.9)
	r.want(r.send("a1", 1, b4), Recorded)
	r.at(110).begin("a1")
	r.at(115)
	r.want(r.send("a1", 1, b4), Resync)
}

func TestInvalidSamplesNeverReachTheDatabase(t *testing.T) {
	r := newRig(t, Config{})
	r.begin("a1")
	good := Sample{DeviceID: "a1", SessionID: r.sess["a1"], Round: 1, Family: 4, Addr: netip.MustParseAddr(a4), At: r.now}
	for name, change := range map[string]func(*Sample){
		"private":      func(s *Sample) { s.Addr = netip.MustParseAddr("10.0.0.1") },
		"loopback":     func(s *Sample) { s.Addr = netip.MustParseAddr("127.0.0.1") },
		"documentary":  func(s *Sample) { s.Addr = netip.MustParseAddr("203.0.113.9") },
		"wrong family": func(s *Sample) { s.Addr = netip.MustParseAddr(a6) },
		"mapped":       func(s *Sample) { s.Family, s.Addr = 6, netip.MustParseAddr("::ffff:"+a4) },
		"no address":   func(s *Sample) { s.Addr = netip.Addr{} },
		"round zero":   func(s *Sample) { s.Round = 0 },
		"huge round":   func(s *Sample) { s.Round = 1<<62 + 1 },
		"no session":   func(s *Sample) { s.SessionID = "" },
	} {
		in := good
		change(&in)
		if v, err := r.s.Observe(t.Context(), in); !errors.Is(err, ErrInvalid) || v != Gone {
			t.Errorf("%s: %v %v", name, v, err)
		}
	}
	other := good
	other.SessionID = "es_other"
	if v, err := r.s.Observe(t.Context(), other); v != Gone || err != nil {
		t.Errorf("foreign session: %v %v", v, err)
	}
	other = good
	other.DeviceID = "z9"
	if v, err := r.s.Observe(t.Context(), other); v != Gone || err != nil {
		t.Errorf("unknown device: %v %v", v, err)
	}
	// A sample that waited too long is dropped, not stored with an old time.
	r.at(1.001)
	if v, err := r.s.Observe(t.Context(), good); v != Gone || !errors.Is(err, ErrBusy) {
		t.Errorf("queued too long: %v %v", v, err)
	}
	r.timeline("a1", 4, "")
	// Mapped IPv4 is stored as the IPv4 address it carries.
	good.Addr, good.At = netip.MustParseAddr("::ffff:"+a4), r.now
	if v, err := r.s.Observe(t.Context(), good); v != Recorded || err != nil {
		t.Errorf("mapped IPv4: %v %v", v, err)
	}
	r.timeline("a1", 4, "first A 1.001-1.001..")
}

// Acceptance 4: taking over is neither an address change nor a gap.
func TestReplacedSessionContinuesTheTimeline(t *testing.T) {
	r := newRig(t, Config{})
	r.begin("a1")
	r.want(r.send("a1", 1, a4), Recorded)
	r.want(r.send("a1", 1, a6), Recorded)
	old := r.sess["a1"]
	r.at(5.4).begin("a1")
	r.current("a1", "A", "A")
	r.at(6)
	r.want(r.send("a1", 1, a4), Recorded)
	r.want(r.send("a1", 1, a6), Recorded)
	r.timeline("a1", 4, "first A 0-6..")
	r.timeline("a1", 6, "first A 0-6..")
	// The replaced process can neither write nor end the new session.
	if v, err := r.s.Observe(t.Context(), Sample{DeviceID: "a1", SessionID: old, Round: 2, Family: 4, Addr: netip.MustParseAddr(b4), At: r.now}); v != Gone || err != nil {
		t.Fatalf("old session wrote: %v %v", v, err)
	}
	if err := r.s.End(t.Context(), "a1", old); err != nil {
		t.Fatal(err)
	}
	r.current("a1", "A", "A")

	// The next owner needs too long: the round due at 11 is really missing.
	r.at(12).begin("a1")
	r.at(14.5)
	r.want(r.send("a1", 1, a4), Recorded)
	r.timeline("a1", 4, "first A 0-6, gap 11-14.5, resume A 14.5-14.5..")
	r.timeline("a1", 6, "first A 0-6, gap 11-..")

	// The new owner never sends. The gap starts when its first round was due.
	r.at(16).begin("a1")
	r.at(30).sweep()
	r.timeline("a1", 4, "first A 0-6, gap 11-14.5, resume A 14.5-14.5, gap 16-..")
}

func TestResumeKeepsRoundsAndNewFamiliesStartFresh(t *testing.T) {
	r := newRig(t, Config{})
	dev := Device{ID: "a1", TenantID: "t_a", Name: "Mac"}
	begin := func(resume string, fams ...egress.Family) string {
		t.Helper()
		id, err := r.s.Begin(t.Context(), dev, resume, fams)
		if err != nil {
			t.Fatal(err)
		}
		r.sess["a1"] = id
		return id
	}
	first := begin("", 4)
	r.want(r.send("a1", 1, a4), Recorded)
	r.want(r.send("a1", 1, a6), Gone) // IPv6 has no entry yet
	r.at(4)
	if id := begin(first, 4); id != first {
		t.Fatal("renewal started a new session")
	}
	r.at(5)
	r.want(r.send("a1", 2, a4), Recorded)
	r.at(6)
	if id := begin("es_unknown", 4); id == first {
		t.Fatal("an unknown session was resumed")
	}
	// An IPv6 entry was added: same id, but the session cannot continue.
	cur := r.sess["a1"]
	r.at(7)
	if id := begin(cur, 4, 6); id == cur {
		t.Fatal("session continued with another set of families")
	}
	r.current("a1", "A", "waiting")
	r.timeline("a1", 6, "")
	r.at(7.5)
	r.want(r.send("a1", 1, a4), Recorded)
	r.want(r.send("a1", 1, a6), Recorded)
	// And removed again: its record ends, nothing is reported missing.
	r.at(12)
	begin("", 4)
	r.at(60).sweep()
	r.current("a1", "unknown", "stopped")
	r.timeline("a1", 6, "first A 7.5-7.5")
	r.timeline("a1", 4, "first A 0-7.5, gap 12-..")
}

// Acceptance 23: a restart hides expired values and restores the gap that can
// be derived from what was stored.
func TestRestartRestoresTheTimeline(t *testing.T) {
	r := newRig(t, Config{})
	r.begin("a1")
	r.want(r.send("a1", 1, a4), Recorded)
	r.want(r.send("a1", 1, a6), Recorded)
	r.at(3).reopen()
	r.current("a1", "A", "A")
	r.at(5)
	r.want(r.send("a1", 2, a4), Recorded) // the session survived
	r.want(r.send("a1", 2, a6), Recorded)
	r.at(600).reopen()
	r.current("a1", "unknown", "unknown")
	r.sweep()
	r.timeline("a1", 4, "first A 0-5, gap 10-..")
	r.at(605).begin("a1")
	r.at(605.5)
	r.want(r.send("a1", 1, b4), Recorded)
	r.timeline("a1", 4, "first A 0-5, gap 10-605.5, resume B 605.5-605.5..")
}

func TestStoppingOnPurposeLeavesNoGap(t *testing.T) {
	r := newRig(t, Config{})
	r.begin("a1")
	r.want(r.send("a1", 1, a4), Recorded)
	r.at(2)
	if err := r.s.End(t.Context(), "a1", r.sess["a1"]); err != nil {
		t.Fatal(err)
	}
	r.want(r.send("a1", 2, b4), Gone)
	r.at(9000).sweep()
	r.timeline("a1", 4, "first A 0-0")
	// IPv6 never arrived, so its record covers only the running time.
	r.at(9000).begin("a1")
	r.at(9000.1)
	r.want(r.send("a1", 1, a4), Recorded)
	r.timeline("a1", 4, "first A 0-0, restart A 9000.1-9000.1..")
	if err := r.s.EndTenant(t.Context(), "t_a"); err != nil {
		t.Fatal(err)
	}
	r.at(9100).begin("a1")
	r.want(r.send("a1", 1, b4), Recorded)
	r.timeline("a1", 4, "first A 0-0, restart A 9000.1-9000.1, change B 9100-9100..")
	r.at(9101)
	if err := r.s.EndAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.at(9900).sweep()
	r.current("a1", "stopped", "stopped")
}

// Acceptance 4: every process ends its session when it stops. If the next one
// takes over in time, the history shows neither the stop nor the start.
func TestQuickRestartContinuesTheRecords(t *testing.T) {
	r := newRig(t, Config{})
	end := func() {
		t.Helper()
		if err := r.s.End(t.Context(), "a1", ""); err != nil {
			t.Fatal(err)
		}
	}
	r.begin("a1")
	r.want(r.send("a1", 1, a4), Recorded)
	r.at(5)
	r.want(r.send("a1", 2, a4), Recorded)
	r.at(9).sweep()
	end()
	r.current("a1", "stopped", "stopped")
	r.timeline("a1", 4, "first A 0-5")
	r.timeline("a1", 6, "absent 0-9")
	r.at(10.5).begin("a1")
	r.current("a1", "A", "unknown")
	r.at(10.6)
	r.want(r.send("a1", 1, a4), Recorded)
	r.timeline("a1", 4, "first A 0-10.6..")
	r.timeline("a1", 6, "absent 0-..")
	// Another address is still a change.
	r.at(11)
	end()
	r.at(12).begin("a1")
	r.want(r.send("a1", 1, b4), Recorded)
	r.timeline("a1", 4, "first A 0-10.6, change B 12-12..")

	// The new session has the usual time for its first sample, however long
	// the program was away: it stopped on purpose.
	r.at(13)
	end()
	r.at(19.9).begin("a1")
	r.at(21.5).sweep()
	r.at(22)
	r.want(r.send("a1", 1, b4), Recorded)
	r.timeline("a1", 4, "first A 0-10.6, change B 12-22..")

	// Eight seconds after the last sample the record does not go on.
	end()
	r.at(30.1).begin("a1")
	r.current("a1", "waiting", "waiting")
	r.want(r.send("a1", 1, b4), Recorded)
	r.timeline("a1", 4, "first A 0-10.6, change B 12-22, restart B 30.1-30.1..")
	r.at(32)
	end()
	r.at(33).begin("a1")
	r.at(40).sweep() // nothing arrives any more
	r.timeline("a1", 4, "first A 0-10.6, change B 12-22, restart B 30.1-30.1, gap 33-..")
}

func TestFamilyThatNeverArrivedIsMarkedAbsent(t *testing.T) {
	r := newRig(t, Config{})
	r.begin("a1")
	for i := range 4 {
		r.at(0.2 + float64(5*i))
		r.want(r.send("a1", int64(i+1), a4), Recorded)
		r.sweep()
	}
	r.timeline("a1", 6, "absent 0-..")
	r.current("a1", "A", "unknown")
	r.at(20.2)
	r.want(r.send("a1", 5, a6), Recorded)
	r.timeline("a1", 6, "absent 0-20.2, first A 20.2-20.2..")
}

// Acceptance 6: the sweep asks before it blames a device for silence.
func TestSweepEndsDevicesThatMayNotReport(t *testing.T) {
	active, fail := map[string]bool{"a1": true, "a2": true}, error(nil)
	r := newRig(t, Config{Active: func(_ context.Context, ids []string) (map[string]bool, error) { return active, fail }})
	for _, d := range []string{"a1", "a2"} {
		r.begin(d)
		r.want(r.send(d, 1, a4), Recorded)
	}
	fail = errors.New("busy")
	r.at(60)
	if err := r.s.Sweep(t.Context()); !errors.Is(err, fail) {
		t.Fatalf("sweep = %v", err)
	}
	r.current("a1", "unknown", "unknown")
	r.timeline("a1", 4, "first A 0-0..")
	fail, active = nil, map[string]bool{"a1": true}
	r.sweep()
	r.timeline("a1", 4, "first A 0-0, gap 5-..")
	r.timeline("a2", 4, "first A 0-0")
	r.current("a2", "stopped", "stopped")
	// Later a1 is signed out without this store noticing.
	active = nil
	r.at(120)
	if err := r.s.Maintain(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.timeline("a1", 4, "first A 0-0, gap 5-120")
	r.current("a1", "stopped", "stopped")
}

func TestRegionIsKeptPerSegment(t *testing.T) {
	version, calls := "2026-12", 0
	r := newRig(t, Config{Locate: func(ip netip.Addr) geoip.Place {
		calls++
		return geoip.Place{Country: "中国", City: ip.String(), Version: version}
	}})
	r.begin("a1")
	r.want(r.send("a1", 1, a4), Recorded)
	version = "2027-01"
	r.at(5)
	r.want(r.send("a1", 2, a4), Recorded)
	r.at(10)
	r.want(r.send("a1", 3, b4), Recorded)
	if calls != 2 {
		t.Errorf("%d lookups for 2 segments", calls)
	}
	p, err := r.s.History(t.Context(), Query{TenantID: "t_a", Family: 4, Days: 1, Limit: 9})
	if err != nil || len(p.Records) != 2 {
		t.Fatalf("%+v %v", p, err)
	}
	if b := p.Records[0]; b.Place.Version != "2027-01" || b.Before.Place != (geoip.Place{Country: "中国", City: a4, Version: "2026-12"}) {
		t.Errorf("new segment: %+v before %+v", b, b.Before)
	}
}

func TestOneDeviceNeverMovesBetweenUsers(t *testing.T) {
	r := newRig(t, Config{})
	r.begin("a1")
	if _, err := r.s.Begin(t.Context(), Device{ID: "a1", TenantID: "t_b"}, "", []egress.Family{4}); !errors.Is(err, ErrConflict) {
		t.Fatalf("device moved: %v", err)
	}
	for _, d := range []Device{{TenantID: "t_a"}, {ID: "x"}} {
		if _, err := r.s.Begin(t.Context(), d, "", []egress.Family{4}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%+v: %v", d, err)
		}
	}
	if _, err := r.s.Begin(t.Context(), Device{ID: "a1", TenantID: "t_a"}, "", nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("no families: %v", err)
	}
}

// The system clock is set back while the server runs: time goes on a little
// slower until it has caught up. TestClockPutBackBeforeARestart has the other
// case.
func TestClockCorrectionKeepsRecordsInOrder(t *testing.T) {
	r := newRig(t, Config{})
	passed := 100.0
	r.s.clock = func() (time.Time, time.Duration) { return r.now, time.Duration(passed * float64(time.Second)) }
	r.at(100)
	r.begin("a1")
	last := r.s.Now()
	set := -60.0 // the system clock is a minute behind from now on
	for round := int64(1); round <= 200; round++ {
		r.at(passed + set)
		now := r.s.Now()
		if round > 1 && now.Sub(last) < 4*time.Second || now.Sub(last) > 5*time.Second {
			t.Fatalf("round %d: %v after the one before", round, now.Sub(last))
		}
		last = now
		v, err := r.s.Observe(t.Context(), Sample{DeviceID: "a1", SessionID: r.sess["a1"], Round: round, Family: 4, Addr: netip.MustParseAddr(a4), At: now})
		if v != Recorded || err != nil {
			t.Fatalf("round %d at %v: %v %v", round, now, v, err)
		}
		passed += 5
	}
	r.at(passed + set)
	if now := r.s.Now(); !now.Equal(r.now) {
		t.Fatalf("still %v ahead", now.Sub(r.now))
	}
	if got := r.spans("a1", 4); strings.Contains(got, "gap") || strings.Contains(got, ",") {
		t.Fatal(got)
	}
}

func TestClockReturnsToWallTimeAfterCorrection(t *testing.T) {
	r := newRig(t, Config{})
	var elapsed time.Duration
	r.s.clock = func() (time.Time, time.Duration) { return r.now, elapsed }
	// Ten minutes pass with the system clock an hour behind.
	for i := 1; i <= 120; i++ {
		elapsed = time.Duration(i) * 5 * time.Second
		r.now = t0.Add(elapsed - time.Hour)
		if got, want := r.s.Now(), t0.Add(elapsed * 9 / 10); !got.Equal(want) {
			t.Fatalf("sample %d: got %v, want %v", i, got, want)
		}
	}
	r.now = t0.Add(elapsed)
	for range 5 {
		if got := r.s.Now(); !got.Equal(r.now) {
			t.Fatalf("after correction: got %v, want %v", got, r.now)
		}
		elapsed += 5 * time.Second
		r.now = r.now.Add(5 * time.Second)
	}
}

// Simulate a system correction, keeping the elapsed time independent of the
// displayed time. Use real time.Now values so the wall readings carry a
// monotonic component, as they do in a running server.
func TestClockUnderRandomCorrections(t *testing.T) {
	r := newRig(t, Config{})
	r.now = time.Now()
	r.reopen()
	var elapsed time.Duration
	r.s.clock = func() (time.Time, time.Duration) { return r.now, elapsed }
	last, upper := r.s.Now(), r.now.Round(0)
	if r.s.last != r.s.last.Round(0) {
		t.Fatal("store is comparing monotonic readings instead of wall times")
	}
	rnd := rand.New(rand.NewPCG(7, 7))
	for i := range 20000 {
		step := time.Duration(rnd.Int64N(int64(10 * time.Second)))
		elapsed += step
		upper = upper.Add(step)
		r.now = r.now.Add(step)
		if rnd.IntN(50) == 0 {
			r.now = r.now.Add(time.Duration(rnd.Int64N(int64(2*time.Hour))) - time.Hour)
		}
		wall := r.now.Round(0)
		if wall.After(upper) {
			upper = wall
		}
		now := r.s.Now()
		if now.Sub(last) < step-step/10-time.Millisecond || now.Add(time.Millisecond).Before(wall) || now.After(upper) {
			t.Fatalf("step %d, %v elapsed: %v follows %v, wall %v, at most %v", i, step, now, last, wall, upper)
		}
		last = now
	}
}

// Acceptance 23: a sample that does not fit on the disk is not confirmed, and
// leaves neither half a record nor a wrong state behind.
func TestFullDiskIsNotConfirmed(t *testing.T) {
	r := newRig(t, Config{})
	r.begin("a1")
	r.want(r.send("a1", 1, a4), Recorded)
	pages := func(sql string) {
		t.Helper()
		if _, err := r.s.db.Exec(sql); err != nil {
			t.Fatal(err)
		}
	}
	var used int
	if err := r.s.db.QueryRow("PRAGMA page_count").Scan(&used); err != nil {
		t.Fatal(err)
	}
	pages(fmt.Sprintf("PRAGMA max_page_count = %d", used))
	confirmed := 1
	round := int64(2)
	for ; round < 400; round++ {
		r.at(float64(5 * (round - 1)))
		in := Sample{DeviceID: "a1", SessionID: r.sess["a1"], Round: round, Family: 4, Addr: netip.AddrFrom4([4]byte{8, 8, byte(round / 250), byte(1 + round%250)}), At: r.now}
		v, err := r.s.Observe(t.Context(), in)
		if err != nil {
			if v != Gone {
				t.Fatalf("round %d: %v with %v", round, v, err)
			}
			break
		}
		confirmed++
	}
	if round == 400 {
		t.Fatal("the disk never filled up")
	}
	count := func(where string) (n int) {
		t.Helper()
		if err := r.s.db.QueryRow("SELECT count(*) FROM span WHERE " + where).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n, open := count("kind = 'address'"), count("open = 1 AND family = 4"); n != confirmed || open != 1 {
		t.Fatalf("%d records for %d confirmed samples, %d open", n, confirmed, open)
	}
	// With space again it goes on, and the missing round is not covered up.
	pages("PRAGMA max_page_count = 1000000")
	r.at(float64(5 * round)).sweep()
	r.want(r.send("a1", round+1, b4), Recorded)
	if count("kind = 'gap' AND family = 4") != 1 || count("open = 1 AND family = 4") != 1 {
		t.Fatal(r.spans("a1", 4))
	}
}

func TestOverloadIsRefusedInsteadOfQueued(t *testing.T) {
	r := newRig(t, Config{})
	r.begin("a1")
	for range writeSlots {
		r.s.slots <- struct{}{}
	}
	in := Sample{DeviceID: "a1", SessionID: r.sess["a1"], Round: 1, Family: 4, Addr: netip.MustParseAddr(a4), At: r.now}
	if _, err := r.s.Observe(t.Context(), in); !errors.Is(err, ErrBusy) {
		t.Fatalf("full queue: %v", err)
	}
	for range writeSlots {
		<-r.s.slots
	}
	// A caller that gave up must not leave a committed sample behind.
	tx, err := r.s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if _, err := r.s.Observe(ctx, in); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("blocked database: %v", err)
	}
	tx.Rollback()
	r.timeline("a1", 4, "")
	r.want(r.send("a1", 1, a4), Recorded)
}
