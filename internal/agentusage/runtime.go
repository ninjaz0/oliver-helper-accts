package agentusage

import (
	"context"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

// Runtime owns one asynchronous session. Only immutable snapshots cross the
// boundary to the Core. Neither Stop nor publication waits on a worker.
type Runtime struct {
	cfg       Config
	ev        atomic.Pointer[Evidence]
	opts      atomic.Pointer[LocalOptions]
	published atomic.Pointer[StatusSnapshot]
	started   atomic.Bool
	recheck   atomic.Bool
	ctx       context.Context
	cancel    context.CancelFunc
	done      chan struct{}
	wake      chan struct{}
	changes   chan struct{}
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
		wake: make(chan struct{}, 1), changes: make(chan struct{}, 1)}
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
		select {
		case <-ctx.Done():
			return false
		case <-r.wake:
		case <-time.After(tick):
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
	for _, table := range []string{"ns_stats", "usage_outbox", "rollout_cursors", "auth_coverage", "home_flags", "meta"} {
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
	if s.settle != nil && !sameEvidence(evNow, s.settle.stopped) {
		s.settle = nil
	}
	settleDue := s.settle != nil && !s.cfg.Now().Before(s.settle.due)
	grant := prior != nil || evNow.valid(s.cfg.Now(), s.cfg.NowMono())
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
		if c.OK && !grant && !(settleDue && enrolled == s.ns) {
			if err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM usage_outbox WHERE target_ns=? AND state=0)", enrolled).Scan(&c.OK); err != nil {
				return err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	now := s.cfg.Now()
	if enrolled != "" && enrolled != s.ns {
		if err := s.bind(enrolled); err != nil {
			return err
		}
		s.prev = nil
	}
	ev := s.ev.Load()
	scan := recheck || !now.Before(s.nextScan)
	var homes []home
	if scan || !sameEvidence(ev, s.prev) || !now.Before(s.lastProbe.Add(s.cfg.ProbeInterval)) || !ev.valid(now, s.cfg.NowMono()) {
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
	if c.OK && !now.Before(s.retry) && !now.Before(s.nextConfig) {
		if err := s.config(ctx, c, now); err != nil {
			return err
		}
	}
	if prior != nil && s.prev == nil && c.OK && sameEvidence(ev, s.ev.Load()) && !ev.valid(now, s.cfg.NowMono()) &&
		s.status.EnabledByServer && len(s.key) > 0 &&
		namespace(prior.ServerURL, prior.TenantID, prior.DeviceID) == s.ns {
		tail := &closingScan{prior: prior, stopped: ev, homes: confirmed, due: now.Add(time.Duration(usage.LegacyPendingIdleMs) * time.Millisecond)}
		if err := s.scanClosed(ctx, tail, now); err != nil {
			return err
		}
		if len(tail.pending) != 0 {
			s.settle = tail
		}
	} else if settleDue {
		tail := s.settle
		s.settle = nil
		if c.OK && s.status.EnabledByServer && len(s.key) != 0 && sameEvidence(ev, tail.stopped) &&
			namespace(tail.prior.ServerURL, tail.prior.TenantID, tail.prior.DeviceID) == s.ns {
			if err := s.scanClosed(ctx, tail, now); err != nil {
				return err
			}
		}
	}
	if scan {
		s.nextScan = now.Add(s.cfg.ScanInterval)
		if s.status.EnabledByServer && len(homes) > 0 {
			if err := s.scan(ctx, homes); err != nil {
				return err
			}
		}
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

type closingScan struct {
	prior, stopped *Evidence
	homes          []home
	due            time.Time
	pending        map[string]bool
}

// A stop can fall between the last successful probe and the next scan.
// One delayed pass is restricted to files with a confirmed pending legacy
// event, allowing a matching response record to supersede it before flush.
// Only the frozen intervals in SQL can authorize an event. Never estimate
// legacy events based on a process check performed after handback.
func (s *session) scanClosed(ctx context.Context, tail *closingScan, now time.Time) error {
	closed := *s
	closed.prev = tail.prior // creator identity for cursor redaction only
	r := round{session: &closed, ctx: ctx, files: map[string]bool{}, remaining: MaxRoundBytes, only: tail.pending}
	if r.only == nil {
		tail.pending = make(map[string]bool)
		r.pending = tail.pending
	}
	for _, h := range tail.homes {
		if !h.initialized || h.from >= h.to {
			continue
		}
		if _, link, err := DirIdentity(h.path); link || err != nil {
			continue
		}
		h.downgraded = true
		h.closedAt = h.to
		// The parser's tail holdback uses observation time. attributeEvent
		// separately enforces the last confirmed millisecond in auth_coverage.
		h.to = now.UnixMilli()
		for _, name := range []string{"sessions", "archived_sessions"} {
			root := filepath.Join(h.path, name)
			err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if ctx.Err() != nil || !sameEvidence(s.ev.Load(), tail.stopped) {
					return io.EOF
				}
				if entry.IsDir() {
					if _, link, e := DirIdentity(path); link || e != nil || (path != root && name != "sessions") {
						return filepath.SkipDir
					}
				} else if entry.Type().IsRegular() && strings.HasSuffix(path, ".jsonl") {
					return r.file(h, path)
				}
				return nil
			})
			if err == io.EOF {
				return nil
			}
			if err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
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
	start := now.Add(-24 * time.Hour).UnixMilli()
	rows, err = s.db.Query(`SELECT from_ms,to_ms,closed FROM auth_coverage WHERE target_ns=? AND to_ms>? AND from_ms<? ORDER BY from_ms`, s.ns, start, now.UnixMilli())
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
		covered += max(0, min(b, now.UnixMilli())-max(a, start))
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
	case !s.ev.Load().valid(now, s.cfg.NowMono()):
		st.PartialReason = "inactive"
	case st.LastError != "":
		st.PartialReason = "sync_error"
	case len(s.key) == 0:
		st.PartialReason = "awaiting_config"
	case s.prev == nil || confirmed == 0 || confirmed < len(s.prev.Homes):
		st.PartialReason = "unconfirmed_coverage"
	case st.NeedsNewSession:
		st.PartialReason = "previous_account"
	case s.compressed > 0:
		st.PartialReason = "compressed_in_window"
	default:
		st.State = usage.StateActive
	}
	return nil
}
