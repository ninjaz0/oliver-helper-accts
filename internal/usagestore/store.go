// Package usagestore is the server-side usage ledger backed by its own SQLite
// database (data/usage.db). It is deliberately isolated from the main accts.db
// store: it never imports internal/store, internal/vault, internal/agent or
// internal/agentusage, has zero foreign keys and stores no PII.
package usagestore

import (
	"context"
	"crypto/hmac"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	_ "time/tzdata" // Keep the ledger available on hosts without a zoneinfo database.

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schemaSQL string

const (
	schemaVersion           = 1
	defaultPlatformTimezone = "Asia/Shanghai"
	quotaQueueCap           = 256
	activityQueueCap        = 512
	closeDrainTimeout       = 2 * time.Second
	maintenanceInterval     = time.Hour
	maintenanceBatch        = 500
)

// KeyCheckFunc returns the deterministic key_check value for a dedup key
// version (normally Vault.UsageDedupKeyCheck). It must never expose the key.
type KeyCheckFunc func(installationID string, keyVersion int) ([]byte, error)

// Config tunes a Store. Zero values select the defaults.
type Config struct {
	// PlatformTimezone is the IANA zone used for day archives (default Asia/Shanghai).
	PlatformTimezone string
	// Now is the clock (default time.Now).
	Now func() time.Time
	// These return those of the given accounts and users that no longer exist.
	// Their quota history is deleted. Without them only age counts.
	MissingAccounts, MissingTenants func(ctx context.Context, ids []string) ([]string, error)
}

// Store is the server-side usage ledger.
type Store struct {
	db               *sql.DB
	badgeReader      *sql.DB
	badgeCache       sync.Map // tenant -> *badgeSnapshot, invalidated after commit
	installationID   string
	budgetGeneration string
	platformTZ       string
	platformLoc      *time.Location

	mu         sync.RWMutex
	keyVersion int
	keyEffMs   int64
	nowFn      func() time.Time

	quotaCh    chan QuotaSample
	activityCh chan GrantActivityRecord
	readingCh  chan QuotaReading
	forecasts  forecastCache
	// Who no longer exists, by the column of quota_history that names them.
	missing map[string]func(context.Context, []string) ([]string, error)
	// erasureWake nudges the maintenance loop to process a newly requested
	// tenant erasure without running it inside the HTTP request.
	erasureWake chan struct{}
	stop        chan struct{}
	closed      atomic.Bool
	started     atomic.Bool
	closeOnce   sync.Once
	closeErr    error
	wg          sync.WaitGroup
}

// Open opens (creating if needed) the usage database at path and verifies the
// dedup key_check. If the stored key_check does not match (master key rotated
// or cross-server restore), the key version is bumped and the new key is only
// effective from now, so old-key batches are answered with stale_key.
func Open(path, installationID string, keyCheck KeyCheckFunc, cfg Config) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("usagestore: path is required")
	}
	if strings.TrimSpace(installationID) == "" {
		return nil, errors.New("usagestore: installation id is required")
	}
	if keyCheck == nil {
		return nil, errors.New("usagestore: key check function is required")
	}
	if cfg.PlatformTimezone == "" {
		cfg.PlatformTimezone = defaultPlatformTimezone
	}
	loc, err := time.LoadLocation(cfg.PlatformTimezone)
	if err != nil {
		return nil, fmt.Errorf("usagestore: invalid platform timezone: %w", err)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	inMemory := path == ":memory:" || strings.Contains(path, "mode=memory")
	if !inMemory && !strings.HasPrefix(path, "file:") {
		if dir := filepath.Dir(path); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return nil, fmt.Errorf("usagestore: create data dir: %w", err)
			}
		}
	}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	// The service may write nowhere but in its data folder. Without temp_store a
	// large sort would look for another place and fail with a disk I/O error.
	db, err := sql.Open("sqlite", path+sep+"_pragma=busy_timeout(5000)&_pragma=temp_store(2)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	// A single connection also keeps a :memory: database alive for the Store's lifetime.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)
	db.SetConnMaxIdleTime(0)
	s := &Store{
		db:             db,
		installationID: installationID,
		platformTZ:     cfg.PlatformTimezone,
		platformLoc:    loc,
		nowFn:          cfg.Now,
		quotaCh:        make(chan QuotaSample, quotaQueueCap),
		activityCh:     make(chan GrantActivityRecord, activityQueueCap),
		readingCh:      make(chan QuotaReading, quotaQueueCap),
		missing: map[string]func(context.Context, []string) ([]string, error){
			"account_id": cfg.MissingAccounts, "tenant_id": cfg.MissingTenants},
		erasureWake: make(chan struct{}, 1),
		stop:        make(chan struct{}),
	}
	if err := s.init(keyCheck); err != nil {
		db.Close()
		return nil, err
	}
	// The collector has a single writer connection. Badge scans use their
	// own deferred, query-only WAL reader. sql.Open is lazy when disabled.
	s.badgeReader = db
	if !inMemory {
		reader, err := sql.Open("sqlite", path+sep+"_pragma=query_only(1)&_pragma=temp_store(2)&_pragma=busy_timeout(100)")
		if err != nil {
			db.Close()
			return nil, err
		}
		reader.SetMaxOpenConns(1)
		s.badgeReader = reader
	}
	return s, nil
}

func (s *Store) init(keyCheck KeyCheckFunc) error {
	if _, err := s.db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		return fmt.Errorf("usagestore: journal_mode: %w", err)
	}
	if _, err := s.db.Exec("PRAGMA synchronous=NORMAL"); err != nil {
		return fmt.Errorf("usagestore: synchronous: %w", err)
	}
	var uv int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil {
		return fmt.Errorf("usagestore: user_version: %w", err)
	}
	if uv > schemaVersion {
		return fmt.Errorf("usagestore: database schema version %d is newer than supported %d", uv, schemaVersion)
	}
	if _, err := s.db.Exec(schemaSQL); err != nil {
		return fmt.Errorf("usagestore: apply schema: %w", err)
	}
	// Old updated_at can reflect a batch alone. Leave the sample time unknown.
	var hasReportTime bool
	if err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('usage_device_status') WHERE name='status_reported_at')").Scan(&hasReportTime); err != nil {
		return err
	}
	if !hasReportTime {
		if _, err := s.db.Exec("ALTER TABLE usage_device_status ADD COLUMN status_reported_at INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
	}
	if _, err := s.db.Exec(fmt.Sprintf("PRAGMA user_version=%d", schemaVersion)); err != nil {
		return fmt.Errorf("usagestore: set user_version: %w", err)
	}
	return s.verifyKey(keyCheck)
}

func (s *Store) verifyKey(keyCheck KeyCheckFunc) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	meta := map[string][]byte{}
	rows, err := tx.Query("SELECT k, v FROM meta")
	if err != nil {
		return err
	}
	for rows.Next() {
		var k string
		var v []byte
		if err := rows.Scan(&k, &v); err != nil {
			rows.Close()
			return err
		}
		meta[k] = v
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("usagestore: read meta: %w", err)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	nowMs := s.Now().UnixMilli()
	put := func(k string, v []byte) error {
		_, err := tx.Exec("INSERT INTO meta(k, v) VALUES(?, ?) ON CONFLICT(k) DO UPDATE SET v = excluded.v", k, v)
		return err
	}
	var ver int
	var effMs int64
	if len(meta) == 0 {
		// Only a truly empty database may be (re)initialised with key v1
		// effective from 0. Ledger rows without key metadata mean the meta
		// table was lost or damaged: silently starting over at v1 would
		// re-accept already counted events.
		var hasData int
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM usage_event) OR EXISTS(SELECT 1 FROM usage_hourly)
			OR EXISTS(SELECT 1 FROM usage_day_archive) OR EXISTS(SELECT 1 FROM budget_rollup)
			OR EXISTS(SELECT 1 FROM budget_revision)`).Scan(&hasData); err != nil {
			return fmt.Errorf("usagestore: inspect ledger: %w", err)
		}
		if hasData != 0 {
			return errors.New("usagestore: key metadata missing from a non-empty usage database")
		}
	}
	if len(meta) == 0 {
		check, err := keyCheck(s.installationID, 1)
		if err != nil {
			return fmt.Errorf("usagestore: key check: %w", err)
		}
		ver, effMs = 1, 0
		for _, kv := range [][2]any{
			{"installation_id", []byte(s.installationID)},
			{"schema_version", []byte(strconv.Itoa(schemaVersion))},
			{"dedup_key_version", []byte("1")},
			{"key_effective_from_ms", []byte("0")},
			{"key_check", check},
		} {
			if err := put(kv[0].(string), kv[1].([]byte)); err != nil {
				return err
			}
		}
	} else {
		rawVer, ok := meta["dedup_key_version"]
		if !ok {
			return errors.New("usagestore: corrupt key metadata: dedup_key_version missing")
		}
		storedVer, err := strconv.Atoi(string(rawVer))
		if err != nil || storedVer < 1 {
			return fmt.Errorf("usagestore: corrupt dedup_key_version %q", rawVer)
		}
		rawEff, ok := meta["key_effective_from_ms"]
		if !ok {
			return errors.New("usagestore: corrupt key metadata: key_effective_from_ms missing")
		}
		storedEff, err := strconv.ParseInt(string(rawEff), 10, 64)
		if err != nil || storedEff < 0 {
			return fmt.Errorf("usagestore: corrupt key_effective_from_ms %q", rawEff)
		}
		expected, err := keyCheck(s.installationID, storedVer)
		if err != nil {
			return fmt.Errorf("usagestore: key check: %w", err)
		}
		if string(meta["installation_id"]) == s.installationID && len(expected) > 0 && hmac.Equal(meta["key_check"], expected) {
			ver, effMs = storedVer, storedEff
		} else {
			ver, effMs = storedVer+1, nowMs
			check, err := keyCheck(s.installationID, ver)
			if err != nil {
				return fmt.Errorf("usagestore: key check: %w", err)
			}
			for _, kv := range [][2]any{
				{"installation_id", []byte(s.installationID)},
				{"dedup_key_version", []byte(strconv.Itoa(ver))},
				{"key_effective_from_ms", []byte(strconv.FormatInt(effMs, 10))},
				{"key_check", check},
			} {
				if err := put(kv[0].(string), kv[1].([]byte)); err != nil {
					return err
				}
			}
		}
	}
	// A fresh usage.db (including one initialized under the same installation
	// ID) must never look like a valid all-zero snapshot from the original DB.
	if _, err := tx.Exec("INSERT OR IGNORE INTO meta(k,v) VALUES('budget_generation', randomblob(16))"); err != nil {
		return err
	}
	if err := tx.QueryRow("SELECT lower(hex(v)) FROM meta WHERE k = 'budget_generation' AND length(v)=16").Scan(&s.budgetGeneration); err != nil {
		return fmt.Errorf("usagestore: budget generation: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.mu.Lock()
	s.keyVersion, s.keyEffMs = ver, effMs
	s.mu.Unlock()
	return nil
}

// Close stops background workers, drains queued auxiliary records (bounded)
// and closes the database. It is safe to call more than once.
func (s *Store) Close() error {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		close(s.stop)
		s.wg.Wait()
		s.drainAux(time.Now().Add(closeDrainTimeout))
		if s.badgeReader != nil && s.badgeReader != s.db {
			s.badgeReader.Close()
		}
		s.closeErr = s.db.Close()
	})
	return s.closeErr
}

// Ping checks database connectivity.
func (s *Store) Ping() error { return s.db.Ping() }

// InstallationID returns the installation id the store was opened with.
func (s *Store) InstallationID() string { return s.installationID }

// BudgetGeneration identifies this instance of the usage ledger.
func (s *Store) BudgetGeneration() string { return s.budgetGeneration }

// KeyVersion returns the current dedup key version.
func (s *Store) KeyVersion() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.keyVersion
}

// KeyEffectiveFromMs returns the unix-ms instant the current key became
// effective (0 for the original key).
func (s *Store) KeyEffectiveFromMs() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.keyEffMs
}

func (s *Store) keyState() (int, int64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.keyVersion, s.keyEffMs
}

// Now returns the store clock's current time.
func (s *Store) Now() time.Time {
	s.mu.RLock()
	fn := s.nowFn
	s.mu.RUnlock()
	return fn()
}

// SetNow replaces the clock (nil restores time.Now). Intended for tests.
func (s *Store) SetNow(fn func() time.Time) {
	if fn == nil {
		fn = time.Now
	}
	s.mu.Lock()
	s.nowFn = fn
	s.mu.Unlock()
}

// PlatformTimezone returns the IANA zone used for day archives.
func (s *Store) PlatformTimezone() string { return s.platformTZ }

// StartBackground starts the auxiliary writer and the hourly
// retention/archive/erasure loop. Only the first call has effect; workers exit
// on ctx.Done() or Close().
func (s *Store) StartBackground(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.closed.Load() || !s.started.CompareAndSwap(false, true) {
		return
	}
	s.wg.Add(2)
	go s.auxLoop(ctx)
	go s.maintenanceLoop(ctx)
}

func (s *Store) maintenanceLoop(ctx context.Context) {
	defer s.wg.Done()
	s.runMaintenance(ctx)
	t := time.NewTicker(maintenanceInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stop:
			return
		case <-t.C:
			s.runMaintenance(ctx)
		case <-s.erasureWake:
			s.runErasures(ctx)
		}
	}
}

// RunMaintenance performs one bounded retention/archive/erasure pass.
func (s *Store) RunMaintenance() { s.runMaintenance(context.Background()) }

func (s *Store) runMaintenance(ctx context.Context) {
	stopped := func() bool {
		select {
		case <-ctx.Done():
			return true
		case <-s.stop:
			return true
		default:
			return false
		}
	}
	safe := func(fn func()) {
		defer func() { _ = recover() }()
		fn()
	}
	// Each step commits short batches so lease/ingest traffic interleaves.
	safe(func() {
		for i := 0; i < 200 && !stopped(); i++ {
			if n, err := s.PruneOldEvents(maintenanceBatch); err != nil || n < maintenanceBatch {
				return
			}
		}
	})
	safe(func() {
		cutoff := s.Now().UnixMilli() - retentionMs
		for _, q := range []string{
			"DELETE FROM budget_probe_floor WHERE rowid IN (SELECT rowid FROM budget_probe_floor WHERE through_ms < ? LIMIT ?)",
			"DELETE FROM budget_probe WHERE rowid IN (SELECT rowid FROM budget_probe WHERE sampled_at < ?/1000 LIMIT ?)",
			"DELETE FROM budget_coverage WHERE rowid IN (SELECT rowid FROM budget_coverage WHERE at_ms < ? LIMIT ?)",
		} {
			for i := 0; i < 200 && !stopped(); i++ {
				res, err := s.db.Exec(q, cutoff, maintenanceBatch)
				if err != nil {
					return
				}
				if n, err := res.RowsAffected(); err != nil || n < maintenanceBatch {
					break
				}
			}
		}
	})
	safe(func() {
		for i := 0; i < 200 && !stopped(); i++ {
			if n, err := s.ArchiveOldHourly(maintenanceBatch); err != nil || n < maintenanceBatch {
				return
			}
		}
	})
	safe(func() {
		// A chart with a hole is no reason to go without the ledger.
		if err := s.importProbes(ctx); err != nil && !stopped() {
			log.Printf("usagestore: 号池的额度记录没有补上: %v", err)
		}
	})
	safe(func() {
		if !stopped() {
			_ = s.pruneQuotaHistory(ctx) // the next hour tries again
		}
	})
	if !stopped() {
		s.runErasures(ctx)
	}
}

func (s *Store) runErasures(ctx context.Context) {
	if ctx.Err() != nil || s.isStopping() {
		return
	}
	defer func() { _ = recover() }()
	_, _ = s.ProcessTenantErasures(maintenanceBatch)
}

// wakeErasures asks the background loop to process pending erasures soon.
// It never blocks; a pending wake-up already covers new requests.
func (s *Store) wakeErasures() {
	select {
	case s.erasureWake <- struct{}{}:
	default:
	}
}

func (s *Store) isStopping() bool {
	select {
	case <-s.stop:
		return true
	default:
		return false
	}
}
