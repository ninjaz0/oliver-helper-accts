// Package egressstore keeps the exit addresses that the ACCTS entry observed,
// as address segments and gaps per device and family.
//
// It has its own SQLite file, so a write per family every five seconds never
// waits for the licensing database and never delays it. Both listeners of one
// server process share one Store. Several processes must not share a file.
package egressstore

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"

	"github.com/ninjaz0/oliver-helper-accts/internal/egress"
	"github.com/ninjaz0/oliver-helper-accts/internal/geoip"
)

//go:embed schema.sql
var schemaSQL string

const (
	schemaVersion = 1

	// Retention is a rolling window in UTC, not calendar days.
	Retention = 180 * 24 * time.Hour

	interval = int64(egress.Interval / time.Millisecond)
	budget   = int64(egress.Budget / time.Millisecond)

	// maxQueue bounds how long a sample may wait for the database. The sweep
	// starts later than that, so it never settles a round while a sample that
	// arrived in time is still being stored.
	maxQueue   = time.Second
	sweepGrace = 1500 * time.Millisecond
	sweepEvery = time.Second
	sweepBatch = 200

	// writeSlots bounds the memory of waiting requests: a thousand computers
	// that all report both families in the same moment. That takes a fraction
	// of maxQueue, which is the limit that matters on a slow disk.
	writeSlots      = 2048
	maintainEvery   = time.Hour
	maintainBatch   = 500
	maintainTimeout = 5 * time.Second
	maxRound        = 1 << 40
)

var (
	// ErrBusy: too many writes are waiting. The sample is dropped.
	ErrBusy = errors.New("观测库繁忙")
	// ErrInvalid: the caller passed a sample or query that can never be valid.
	ErrInvalid = errors.New("观测参数无效")
	// ErrCursor: the cursor belongs to another query.
	ErrCursor = errors.New("翻页位置无效，请重新查询")
	// ErrConflict: the device already belongs to another user.
	ErrConflict = errors.New("设备归属不一致")
	// ErrErasing: the history of this user is being removed.
	ErrErasing = errors.New("该用户的观测记录正在清除")
)

// Config connects the store to the rest of the server. Everything is optional.
type Config struct {
	Now func() time.Time
	// Locate estimates the region of an address. It runs once per new segment.
	Locate func(netip.Addr) geoip.Place
	// Active returns those of the given devices that may still report. The
	// sweep asks before it opens a gap, so a device that was signed out while
	// this store could not be written ends quietly instead.
	Active func(ctx context.Context, deviceIDs []string) (map[string]bool, error)
	// MissingTenants returns those of the given users that no longer exist.
	MissingTenants func(ctx context.Context, tenantIDs []string) ([]string, error)
	// Problem reports background failures to the administrator's error list.
	Problem func(msg string)
}

type Store struct {
	db    *sql.DB
	cfg   Config
	slots chan struct{}

	mu    sync.Mutex
	now   func() time.Time
	mono  func() time.Duration // a clock that is never set
	last  time.Time            // the latest time handed out
	read  time.Duration        // mono at that moment
	ahead time.Duration        // of the system clock, after it was put back

	wake      chan struct{}
	stop      chan struct{}
	started   atomic.Bool
	closed    atomic.Bool
	closeOnce sync.Once
	closeErr  error
	wg        sync.WaitGroup
}

// Open opens the database at path, creating it if needed.
func Open(path string, cfg Config) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("egressstore: path is required")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, fmt.Errorf("egressstore: create data dir: %w", err)
		}
		// SQLite would create the file with the process umask.
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, fmt.Errorf("egressstore: create database: %w", err)
		}
		if err := f.Close(); err != nil {
			return nil, err
		}
	}
	// auto_vacuum only takes effect before the first table exists. Deleted
	// rows are overwritten and leave the file, see Maintain.
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=auto_vacuum(2)&_pragma=secure_delete(1)&_pragma=temp_store(2)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)
	db.SetConnMaxIdleTime(0)
	start := time.Now()
	s := &Store{db: db, cfg: cfg, now: cfg.Now, mono: func() time.Duration { return time.Since(start) }, slots: make(chan struct{}, writeSlots), wake: make(chan struct{}, 1), stop: make(chan struct{})}
	if err := s.init(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) init() error {
	for _, q := range []string{"PRAGMA journal_mode=WAL", "PRAGMA synchronous=NORMAL"} {
		if _, err := s.db.Exec(q); err != nil {
			return fmt.Errorf("egressstore: %s: %w", q, err)
		}
	}
	var v int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		return fmt.Errorf("egressstore: user_version: %w", err)
	}
	if v > schemaVersion {
		return fmt.Errorf("egressstore: database schema version %d is newer than supported %d", v, schemaVersion)
	}
	if _, err := s.db.Exec(schemaSQL); err != nil {
		return fmt.Errorf("egressstore: apply schema: %w", err)
	}
	if _, err := s.db.Exec(fmt.Sprintf("PRAGMA user_version=%d", schemaVersion)); err != nil {
		return fmt.Errorf("egressstore: set user_version: %w", err)
	}
	if err := s.settleClock(); err != nil {
		return fmt.Errorf("egressstore: settle clock: %w", err)
	}
	return nil
}

// settleClock pulls times in the future back to now. The clock was put right
// since they were written. Left alone, records would not follow each other and
// rounds could not be settled until the clock has caught up with them.
func (s *Store) settleClock() error {
	return s.write(context.Background(), func(tx *sql.Tx) error {
		now := s.Now().UnixMilli()
		for _, q := range []string{
			"UPDATE span SET start_at = min(start_at, ?1), end_at = min(end_at, ?1) WHERE start_at > ?1 OR end_at > ?1",
			"UPDATE device SET ref_at = min(ref_at, ?1), round_deadline = min(round_deadline, ?1 + ?3) WHERE ref_at > ?1 OR round_deadline > ?1 + ?3",
			"UPDATE head SET due_at = min(due_at, ?1 + ?2), miss_at = min(miss_at, ?1 + ?2 + ?3) WHERE due_at > ?1 + ?2 OR miss_at > ?1 + ?2 + ?3",
		} {
			if _, err := tx.Exec(q, now, interval, budget); err != nil {
				return err
			}
		}
		return nil
	})
}

// Close stops the background work and closes the database. It is idempotent.
func (s *Store) Close() error {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		close(s.stop)
		s.wg.Wait()
		s.closeErr = s.db.Close()
	})
	return s.closeErr
}

// Now returns the store's clock. It never runs backwards within a process, so
// a corrected system clock cannot put records out of order. When that is put
// back, this one goes on from where it was, a tenth slower until both agree,
// so that rounds still arrive when they are due. For a correction between two
// processes see settleClock.
func (s *Store) Now() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	wall, mono := s.now(), s.mono()
	passed := max(0, mono-s.read)
	s.ahead = max(0, s.ahead-passed/10)
	now := wall.Add(s.ahead)
	if now.Before(s.last) {
		now = s.last.Add(passed)
		s.ahead = now.Sub(wall)
	}
	s.last, s.read = now, mono
	return now.Truncate(time.Millisecond).UTC()
}

// SetNow replaces the clock. For tests.
func (s *Store) SetNow(fn func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.now, s.last, s.ahead = fn, time.Time{}, 0
}

func (s *Store) write(ctx context.Context, fn func(*sql.Tx) error) error {
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		return ErrBusy
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) problem(msg string, err error) {
	log.Printf("%s: %v", msg, err)
	if s.cfg.Problem != nil {
		s.cfg.Problem(msg)
	}
}

// contained turns a panic into an error. Observation is optional, so a mistake
// in its background work must not end the server.
func contained(work func(context.Context) error) func(context.Context) error {
	return func(ctx context.Context) (err error) {
		defer func() {
			if v := recover(); v != nil {
				err = fmt.Errorf("panic: %v\n%s", v, debug.Stack())
			}
		}()
		return work(ctx)
	}
}

// StartBackground settles overdue rounds every second and cleans up hourly.
// Only the first call has an effect.
func (s *Store) StartBackground(ctx context.Context) {
	if s.closed.Load() || !s.started.CompareAndSwap(false, true) {
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	sweep, maintain := contained(s.Sweep), contained(s.Maintain)
	s.wg.Go(func() {
		select {
		case <-s.stop:
		case <-ctx.Done():
		}
		cancel()
	})
	s.wg.Go(func() {
		tick := time.NewTicker(sweepEvery)
		defer tick.Stop()
		failing := false
		for {
			err := sweep(ctx)
			if err != nil && !failing && ctx.Err() == nil {
				s.problem("出口 IP 断档结算失败", err)
			}
			failing = err != nil
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	})
	s.wg.Go(func() {
		tick := time.NewTicker(maintainEvery)
		defer tick.Stop()
		for {
			if err := maintain(ctx); err != nil && ctx.Err() == nil {
				s.problem("出口 IP 记录清理失败，稍后重试", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			case <-s.wake:
			}
		}
	})
}
