package agentusage

import (
	"context"
	"database/sql"
	"os"
	"regexp"
	"runtime"
	"slices"
	"sync/atomic"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

// Runtime owns one asynchronous session. Only immutable snapshots cross the
// boundary to the Core. Neither Stop nor publication waits on a worker.
type Runtime struct {
	cfg       Config
	ev        atomic.Pointer[Evidence]
	lastEnd   atomic.Pointer[endObservation]
	opts      atomic.Pointer[LocalOptions]
	published atomic.Pointer[StatusSnapshot]
	started   atomic.Bool
	recheck   atomic.Bool
	ctx       context.Context
	cancel    context.CancelFunc
	done      chan struct{}
	wake      chan struct{}
	changes   chan struct{}
	flush     chan flushRequest
}

type session struct {
	*Runtime
	uploader
	db                  *sql.DB
	lock                *os.File
	maxPages            int
	horizon, compressed int64
	secret              []byte
	status              StatusSnapshot
	prev                *Evidence
	confirmedHomes      []home
	settle              *closingScan
	lastHomes           []string
	processEvidence     *Evidence
	processSafeSince    time.Time
	lastProbe, nextScan time.Time
	lastSteady          time.Time
	gap                 time.Duration
	identityGap         struct {
		grant             string
		mismatch, matched int64
	}
}

func New(cfg Config) *Runtime {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.NowMono == nil {
		cfg.NowMono = time.Now
	}
	if cfg.Steady == nil {
		cfg.Steady = cfg.NowMono
	}
	if cfg.ProbeInterval <= 0 {
		cfg.ProbeInterval = 15 * time.Second
	}
	if cfg.ScanInterval <= 0 {
		cfg.ScanInterval = 30 * time.Second
	}
	if cfg.UploadInterval <= 0 {
		cfg.UploadInterval = 30 * time.Second
	}
	if cfg.StatusInterval <= 0 {
		cfg.StatusInterval = 5 * time.Minute
	}
	if cfg.ConfigInterval <= 0 {
		cfg.ConfigInterval = 10 * time.Minute
	}
	if !regexp.MustCompile(`^[a-zA-Z0-9._+-]{1,64}$`).MatchString(cfg.CollectorVersion) {
		cfg.CollectorVersion = "unknown"
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &Runtime{cfg: cfg, ctx: ctx, cancel: cancel, done: make(chan struct{}),
		flush: make(chan flushRequest), wake: make(chan struct{}, 1), changes: make(chan struct{}, 1)}
	st := r.initial()
	r.published.Store(&st)
	return r
}

func (r *Runtime) initial() StatusSnapshot {
	// No live evidence yet. The first idle probe must not broadcast a
	// second, identical desktop snapshot during personal account detection.
	return StatusSnapshot{State: usage.StatePartial, PartialReason: "inactive", EnabledByServer: true, CollectorVersion: r.cfg.CollectorVersion}
}

func (r *Runtime) PublishEvidence(ev Evidence) {
	ev.Homes = slices.Clone(ev.Homes)
	if prev := r.ev.Load(); prev != nil && !ev.Active && !ev.OpInProgress && prev.RunID == ev.RunID && ev.end == nil {
		if prev.Active {
			ev.end = r.observeEnd(prev)
		} else if prev.end != nil && prev.end.homes != nil {
			// Only Core's explicit pre-release probe can identify a repeated
			// cleanup. A new idle revision otherwise invalidates frozen work.
			ev.end = prev.end
		}
	}
	if ev.end != nil {
		r.lastEnd.Store(ev.end)
	}
	if prev := r.ev.Swap(&ev); !sameEvidence(prev, &ev) {
		notify(r.wake)
	}
}

// A rule can start enforcing while the grant stays the same. Ask the worker
// for a fresh report without resetting its probe history or retry limits.
func (r *Runtime) RequestStatus() {
	r.recheck.Store(true)
	notify(r.wake)
}

func (r *Runtime) SetLocalOptions(opts LocalOptions) {
	opts.DedicatedHomes = slices.Clone(opts.DedicatedHomes)
	if prev := r.opts.Swap(&opts); prev == nil || prev.LegacyEstimation != opts.LegacyEstimation || !slices.Equal(prev.DedicatedHomes, opts.DedicatedHomes) {
		notify(r.wake)
	}
}

// Readers always load the latest snapshot, so one queued signal is enough.
func notify(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (r *Runtime) Changes() <-chan struct{} { return r.changes }

func (r *Runtime) publish(st StatusSnapshot) {
	old := r.published.Swap(&st)
	// Avoid rebuilding the desktop inventory for each second of coverage.
	if old.State != st.State || old.PartialReason != st.PartialReason || old.LastSyncAt != st.LastSyncAt || old.PendingOutbox != st.PendingOutbox ||
		old.BacklogFiles != st.BacklogFiles || old.OldestPendingAt != st.OldestPendingAt || old.CoverageGapReason != st.CoverageGapReason ||
		old.LastError != st.LastError || old.EnabledByServer != st.EnabledByServer || old.NeedsNewSession != st.NeedsNewSession ||
		old.LegacyEstimation != st.LegacyEstimation || !slices.Equal(old.DedicatedHomes, st.DedicatedHomes) ||
		!slices.Equal(old.AutoDowngradedHomes, st.AutoDowngradedHomes) {
		notify(r.changes)
	}
}

func (r *Runtime) Snapshot() StatusSnapshot {
	st := *r.published.Load()
	st.DedicatedHomes = slices.Clone(st.DedicatedHomes)
	st.AutoDowngradedHomes = slices.Clone(st.AutoDowngradedHomes)
	return st
}
func (r *Runtime) Start(ctx context.Context) {
	if !r.started.CompareAndSwap(false, true) {
		return
	}
	go r.run(ctx)
}
func (r *Runtime) Stop()                 { r.cancel() }
func (r *Runtime) Done() <-chan struct{} { return r.done }

func (r *Runtime) fail(state, reason string) {
	st := r.Snapshot()
	st.State, st.LastError, st.PartialReason = state, reason, ""
	if state == usage.StatePartial || state == usage.StateDegraded {
		st.PartialReason = "collector_error"
	}
	r.publish(st)
}

func (r *Runtime) onPanic() {
	defer func() { recover() }()
	if r.cfg.OnPanic != nil {
		r.cfg.OnPanic("usage_worker_panic")
	}
}

func (r *Runtime) run(parent context.Context) {
	defer close(r.done)
	defer r.cancel()
	defer func() {
		if recover() != nil {
			r.fail(usage.StateDegraded, "worker_panic")
			r.onPanic()
		}
	}()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		r.fail(usage.StateUnsupported, "unsupported")
		return
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stop := context.AfterFunc(r.ctx, cancel)
	defer stop()
	delay := 100 * time.Millisecond
	panics := 0
	for ctx.Err() == nil && r.ctx.Err() == nil {
		panicked := r.serve(ctx, &panics)
		if ctx.Err() != nil {
			return
		}
		if panicked {
			panics++
			r.onPanic()
			if panics >= 3 {
				r.fail(usage.StateDegraded, "worker_panic")
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(5*time.Second, delay*2)
	}
}

func (r *Runtime) serve(ctx context.Context, panics *int) (panicked bool) {
	defer func() {
		if recover() != nil {
			panicked = true
			r.fail(usage.StatePartial, "worker_panic")
		}
	}()
	s := session{Runtime: r, status: r.initial()}
	defer s.close()
	if err := s.open(); err != nil {
		r.fail(usage.StatePartial, "storage_unavailable")
		return false
	}
	if err := s.guardRun(); err != nil {
		r.fail(usage.StatePartial, "storage_unavailable")
		return false
	}
	defer func() {
		if ctx.Err() != nil {
			last, cancel := context.WithTimeout(context.Background(), closingWait)
			defer cancel()
			s.finishIdle(last)
		}
	}()
	// Sleep relative to completion. A fixed ticker can land a few microseconds
	// before a deadline and accidentally skip an entire probe.
	tick := min(r.cfg.ProbeInterval, r.cfg.ScanInterval, r.cfg.UploadInterval, r.cfg.StatusInterval, r.cfg.ConfigInterval)
	for ctx.Err() == nil {
		// Consume only pre-existing changes. A change during I/O must trigger
		// a new pass immediately, including a stop between two probes.
		select {
		case <-r.wake:
		default:
		}
		if err := s.tick(ctx); err != nil {
			if ctx.Err() != nil {
				return false
			}
			r.fail(usage.StatePartial, "collection_failed")
		} else {
			*panics = 0
		}
		delay := tick
		if s.settle != nil && s.settle.Due.After(r.cfg.Now()) {
			delay = min(delay, s.settle.Due.Sub(r.cfg.Now()))
		}
		select {
		case <-ctx.Done():
			return false
		case <-r.wake:
		case req := <-r.flush:
			s.drain(req)
		case <-time.After(delay):
		}
	}
	return false
}

// Pin this writer on the single SQLite connection. An old upload ACK must
// never drain a successor's queue, even if the lock file was replaced.
// TEMP guards disappear when the connection closes.
func (s *session) guardRun() error {
	if ev := s.ev.Load(); ev != nil && ev.RunID != "" {
		if _, err := s.db.Exec("UPDATE meta SET v=? WHERE k='run_id'", ev.RunID); err != nil {
			return err
		}
	}
	if _, err := s.db.Exec("CREATE TEMP TABLE usage_writer AS SELECT v AS id FROM main.meta WHERE k='run_id'"); err != nil {
		return err
	}
	for _, table := range []string{"observation_days", "observation_seen", "gap_counts", "queue_origins", "coverage_clock", "ns_stats", "usage_outbox", "scan_queue", "rollout_cursors", "rollout_checks", "auth_coverage", "home_flags", "meta"} {
		for _, op := range []string{"INSERT", "UPDATE", "DELETE"} {
			if _, err := s.db.Exec(`CREATE TEMP TRIGGER guard_` + table + "_" + op + ` BEFORE ` + op + ` ON main.` + table + `
 WHEN NOT EXISTS (SELECT 1 FROM main.meta WHERE k='run_id' AND v=(SELECT id FROM usage_writer))
 BEGIN SELECT RAISE(ABORT, 'stale usage writer'); END`); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *session) tick(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	recheck := s.recheck.Swap(false)
	if recheck {
		s.nextStatus = time.Time{}
	}
	prior, confirmed := s.prev, s.confirmedHomes
	// Resolving the client locks the Core and rebuilds TLS. A queue may
	// survive a restart, so check it even when no grant is active.
	evNow := s.ev.Load()
	if s.settle != nil && (!s.settle.matches(evNow) || !s.cfg.Now().Before(s.settle.Expires)) {
		if !s.settle.matches(evNow) {
			s.status.BacklogFiles, s.status.OldestPendingAt, s.status.CoverageGapReason = 0, "", ""
		}
		if err := s.saveClosing(nil); err != nil {
			return err
		}
	}
	settleDue := s.settle != nil && !s.cfg.Now().Before(s.settle.Due)
	grant := prior != nil || s.valid(evNow, s.cfg.Now())
	var pending bool
	if !grant && s.cfg.HTTPProvider != nil {
		if err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM usage_outbox WHERE state=0)").Scan(&pending); err != nil {
			return err
		}
	}
	var c HTTPClientSnapshot
	var enrolled string
	if (grant || pending || settleDue) && s.cfg.HTTPProvider != nil {
		c = s.cfg.HTTPProvider()
		if c.Client != nil {
			defer c.Client.CloseIdleConnections()
		}
		if c.OK && c.Client != nil {
			enrolled = namespace(c.ServerURL, c.TenantID, c.DeviceID)
		}
		c.OK = enrolled != ""
		if c.OK && !grant && !(settleDue && enrolled == s.settle.Namespace) {
			if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM usage_outbox WHERE state=0 AND (target_ns=? OR target_ns IN
    (SELECT target_ns FROM queue_origins WHERE owner=?)))`, enrolled, ownerKey(c)).Scan(&c.OK); err != nil {
				return err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	now := s.cfg.Now()
	if s.settle != nil && enrolled != "" && enrolled != s.settle.Namespace {
		if err := s.saveClosing(nil); err != nil {
			return err
		}
		settleDue = false
	}
	if enrolled != "" && enrolled != s.ns {
		if err := s.bind(enrolled); err != nil {
			return err
		}
		s.prev = nil
	}
	ev := s.ev.Load()
	if ev != nil && ev.OpInProgress && !ev.Active && s.prev != nil && s.valid(s.prev, now) && now.Sub(s.lastProbe) <= 2*s.cfg.ProbeInterval {
		return nil
	}
	if err := s.extendEnd(ev); err != nil {
		return err
	}
	if s.clockChanged(now, s.cfg.Steady()) {
		s.resetTimers(now)
	}
	scan := recheck || !now.Before(s.nextScan)
	var homes []home
	if scan || !sameEvidence(ev, s.prev) || !now.Before(s.lastProbe.Add(s.cfg.ProbeInterval)) || !s.valid(ev, now) {
		var err error
		homes, err = s.probe(now, enrolled)
		if err != nil {
			return err
		}
		s.confirmedHomes = homes
		for _, h := range homes {
			if !h.initialized {
				scan = true
			}
		}
	}
	// Establish the initial EOF boundary before network I/O. A delayed
	// configuration response must not move the baseline past new sessions.
	if scan && len(s.key) == 0 && slices.ContainsFunc(homes, func(h home) bool { return !h.initialized }) {
		if err := s.scan(ctx, homes); err != nil {
			return err
		}
		homes = nil
	}
	if prior != nil && s.prev == nil && sameEvidence(ev, s.ev.Load()) && !s.valid(ev, now) &&
		s.status.EnabledByServer && len(s.key) > 0 &&
		namespace(prior.ServerURL, prior.TenantID, prior.DeviceID) == s.ns {
		if ev == nil || !ev.Active {
			tail := s.closing(prior, ev, confirmed, now)
			if err := s.scanClosed(ctx, tail, now); err != nil {
				return err
			}
		}
	}
	if c.OK && !now.Before(s.retry) && !now.Before(s.nextConfig) {
		if err := s.config(ctx, c, now); err != nil {
			return err
		}
	}
	if settleDue && s.settle != nil && c.OK && s.status.EnabledByServer && len(s.key) > 0 {
		if err := s.scanClosed(ctx, s.settle, now); err != nil {
			return err
		}
	}
	if scan {
		s.nextScan = now.Add(s.cfg.ScanInterval)
		if s.status.EnabledByServer && len(homes) > 0 {
			if err := s.scan(ctx, homes); err != nil {
				return err
			}
		}
	}
	// A restarted, offline worker cannot date another enrollment's queue
	// from an unchecked wall clock. Wait until configuration is available.
	if scan && len(s.key) > 0 {
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err = s.prune(tx, now); err != nil {
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
	}
	if c.OK && s.status.EnabledByServer && !now.Before(s.nextUpload) {
		if err := s.upload(ctx, c, now); err != nil {
			return err
		}
	}
	if err := s.refresh(now); err != nil {
		return err
	}
	if c.OK {
		s.sendStatus(ctx, c, now)
	}
	s.publish(s.status)
	return nil
}

func (s *session) refresh(now time.Time) error {
	st := &s.status
	opts := s.opts.Load()
	st.DedicatedHomes = nil
	st.AutoDowngradedHomes = nil
	if opts != nil {
		st.LegacyEstimation = opts.LegacyEstimation
		for _, path := range opts.DedicatedHomes {
			st.DedicatedHomes = append(st.DedicatedHomes, s.homeKey(path)[:16])
		}
	}
	rows, err := s.db.Query("SELECT substr(home_key,1,16) FROM home_flags WHERE downgraded=1 AND length(home_key)=64 AND home_key NOT GLOB '*[^a-f0-9]*' ORDER BY home_key")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		if err = rows.Scan(&k); err != nil {
			return err
		}
		st.AutoDowngradedHomes = append(st.AutoDowngradedHomes, k)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if err = s.db.QueryRow("SELECT count(*) FROM usage_outbox WHERE target_ns=? AND state=0", s.ns).Scan(&st.PendingOutbox); err != nil {
		return err
	}
	if err = s.db.QueryRow("SELECT COALESCE((SELECT dropped_outbox FROM ns_stats WHERE target_ns=?),0)", s.ns).Scan(&st.DroppedOutbox); err != nil {
		return err
	}
	// Count the union of coverage across homes, never the sum of overlapping spans.
	end := s.serverNow(now).UnixMilli()
	start := end - (24 * time.Hour).Milliseconds()
	rows, err = s.db.Query(`SELECT from_ms+coalesce(offset_ms,0) AS a,to_ms+coalesce(offset_ms,0) AS b,closed
 FROM auth_coverage LEFT JOIN coverage_clock ON coverage_id=id
 WHERE target_ns=? AND b>? AND a<? ORDER BY a`, s.ns, start, end)
	if err != nil {
		return err
	}
	defer rows.Close()
	var covered int64
	confirmed := 0
	for rows.Next() {
		var a, b int64
		var closed bool
		if err = rows.Scan(&a, &b, &closed); err != nil {
			return err
		}
		if !closed && b > a {
			confirmed++
		}
		covered += max(0, min(b, end)-max(a, start))
		start = max(start, b)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	st.CoveredSeconds24h = covered / 1000
	gap := s.identityGap
	st.NeedsNewSession = s.prev != nil && gap.grant == s.prev.GrantID && gap.mismatch > 0 && gap.mismatch >= gap.matched
	st.State, st.PartialReason = usage.StatePartial, ""
	switch {
	case !st.EnabledByServer:
		st.State = usage.StatePausedByServer
	case !s.valid(s.ev.Load(), now):
		st.PartialReason = "inactive"
	case st.LastError != "":
		st.PartialReason = "sync_error"
	case len(s.key) == 0:
		st.PartialReason = "awaiting_config"
	case s.prev == nil || confirmed == 0 || confirmed < len(s.prev.Homes):
		st.PartialReason = "unconfirmed_coverage"
	case st.NeedsNewSession:
		st.PartialReason = "previous_account"
	case st.CoverageGapReason != "":
		st.PartialReason = st.CoverageGapReason
	case s.compressed > 0:
		st.PartialReason = "compressed_in_window"
	default:
		st.State = usage.StateActive
	}
	return nil
}
