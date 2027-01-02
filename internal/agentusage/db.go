package agentusage

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
	"modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS meta(k TEXT PRIMARY KEY,v TEXT NOT NULL) STRICT;
CREATE TABLE IF NOT EXISTS ns_stats(
 target_ns TEXT PRIMARY KEY, dropped_outbox INTEGER NOT NULL DEFAULT 0, accept_window_seconds INTEGER
) STRICT;
CREATE TABLE IF NOT EXISTS home_flags(
 home_key TEXT PRIMARY KEY, downgraded INTEGER NOT NULL DEFAULT 0, initialized INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE TABLE IF NOT EXISTS auth_coverage(
 id INTEGER PRIMARY KEY, target_ns TEXT NOT NULL, home_key TEXT NOT NULL, revision TEXT NOT NULL,
 grant_id TEXT NOT NULL, account_id TEXT NOT NULL, cg_account_id TEXT NOT NULL, cg_user_id TEXT NOT NULL,
 from_ms INTEGER NOT NULL,to_ms INTEGER NOT NULL,closed INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE UNIQUE INDEX IF NOT EXISTS open_home ON auth_coverage(home_key) WHERE closed=0;
CREATE INDEX IF NOT EXISTS interval_lookup ON auth_coverage(target_ns,home_key,to_ms);
CREATE TABLE IF NOT EXISTS observation_seen(
 eid BLOB PRIMARY KEY, day INTEGER NOT NULL
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS observation_age ON observation_seen(day);
CREATE TABLE IF NOT EXISTS observation_days(
 target_ns TEXT NOT NULL, day INTEGER NOT NULL, kind INTEGER NOT NULL,
 start_ms INTEGER NOT NULL, replies INTEGER NOT NULL, tokens INTEGER NOT NULL,
 PRIMARY KEY(target_ns,day,kind)
) STRICT;
CREATE TABLE IF NOT EXISTS gap_counts(
 target_ns TEXT PRIMARY KEY,previous_account INTEGER NOT NULL,unconfirmed_time INTEGER NOT NULL,
 clock INTEGER NOT NULL,format INTEGER NOT NULL
) STRICT;
CREATE TABLE IF NOT EXISTS queue_origins(
 target_ns TEXT PRIMARY KEY,owner TEXT NOT NULL,receipt TEXT NOT NULL,key_version INTEGER NOT NULL
) STRICT;
CREATE TABLE IF NOT EXISTS coverage_clock(
 coverage_id INTEGER PRIMARY KEY, offset_ms INTEGER NOT NULL
) STRICT;
CREATE TRIGGER IF NOT EXISTS forget_clock AFTER DELETE ON auth_coverage
BEGIN DELETE FROM coverage_clock WHERE coverage_id=OLD.id; END;
CREATE TABLE IF NOT EXISTS scan_queue(
 seq INTEGER PRIMARY KEY, target_ns TEXT NOT NULL, home_key TEXT NOT NULL, file_key TEXT NOT NULL, since_ms INTEGER NOT NULL,
 UNIQUE(target_ns,home_key,file_key)
) STRICT;
CREATE INDEX IF NOT EXISTS scan_age ON scan_queue(since_ms);
CREATE TABLE IF NOT EXISTS rollout_checks(
 seq INTEGER PRIMARY KEY, home_key TEXT NOT NULL,file_key TEXT NOT NULL,
 start INTEGER NOT NULL, size INTEGER NOT NULL, digest BLOB NOT NULL,
 UNIQUE(home_key,file_key,start)
) STRICT;
CREATE INDEX IF NOT EXISTS check_order ON rollout_checks(home_key,file_key,seq);
CREATE TABLE IF NOT EXISTS rollout_cursors(
 home_key TEXT NOT NULL,file_key TEXT NOT NULL,committed_offset INTEGER NOT NULL,
 observed_size INTEGER NOT NULL,mtime_ns INTEGER NOT NULL,head_hash BLOB NOT NULL,guard_hash BLOB NOT NULL,
 discard_until_lf INTEGER NOT NULL,needs_continue INTEGER NOT NULL,parser_state BLOB NOT NULL,
 PRIMARY KEY(home_key,file_key)
) STRICT;
CREATE TABLE IF NOT EXISTS usage_outbox(
 target_ns TEXT NOT NULL,eid TEXT NOT NULL,key_version INTEGER NOT NULL,logged_ms INTEGER NOT NULL,
 payload BLOB NOT NULL,state INTEGER NOT NULL DEFAULT 0,PRIMARY KEY(target_ns,eid)
) STRICT;
CREATE INDEX IF NOT EXISTS queue_order ON usage_outbox(state,logged_ms);
PRAGMA user_version=1;
`

func randomID() string {
	var b [32]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (s *session) homeKey(path string) string {
	h := hmac.New(sha256.New, s.secret)
	h.Write([]byte(filepath.Clean(path)))
	return hex.EncodeToString(h.Sum(nil))
}

func privateFile(path string) (*os.File, error) {
	if _, link, _, err := FileIdentity(path); link || (err != nil && !os.IsNotExist(err)) {
		return nil, os.ErrInvalid
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = harden(path, false); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// The lock handle outlives every transaction and the SQLite connection. Closing
// it releases the advisory lock on both platforms, including on panic.
func (s *session) open() error {
	if s.cfg.StateDir == "" {
		return os.ErrInvalid
	}
	dir := filepath.Join(s.cfg.StateDir, "usage")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if _, link, err := DirIdentity(dir); link || err != nil {
		return os.ErrInvalid
	}
	if err := harden(dir, true); err != nil {
		return err
	}
	lock, err := privateFile(filepath.Join(dir, "usage.lock"))
	if err != nil {
		return err
	}
	s.lock = lock
	if err = tryLock(lock); err != nil {
		return err
	}
	path := filepath.Join(dir, "usage.db")
	now := s.cfg.Now().UnixMilli()
	err = s.initDB(path, now)
	var se *sqlite.Error
	if !errors.Is(err, errCorrupt) && !(errors.As(err, &se) && (se.Code()&255 == 11 || se.Code()&255 == 26)) {
		if err == nil {
			return s.restoreClosing()
		}
		return err
	}
	if s.db != nil {
		s.db.Close()
		s.db = nil
	}
	backup := fmt.Sprintf("%s.corrupt-%d", path, now/1000)
	if _, err := os.Lstat(backup); err == nil {
		backup += "-" + randomID()[:8]
	}
	for _, suffix := range []string{"-journal", "-wal", "-shm", ""} {
		if err := os.Rename(path+suffix, backup+suffix); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return s.initDB(path, now)
}

func (s *session) close() {
	if s.lock != nil {
		defer s.lock.Close()
	}
	if s.db != nil {
		s.db.Close()
	}
}

var errCorrupt = errors.New("usage database integrity check failed")

func (s *session) initDB(path string, now int64) error {
	f, err := privateFile(path)
	if err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	dsn := url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(abs), "/")}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return err
	}
	s.db = db
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if _, err = db.Exec("PRAGMA busy_timeout=200; PRAGMA journal_mode=DELETE; PRAGMA synchronous=FULL; PRAGMA cache_size=-2048"); err != nil {
		return err
	}
	var check string
	if err = db.QueryRow("PRAGMA quick_check(1)").Scan(&check); err != nil {
		return err
	}
	if check != "ok" {
		return errCorrupt
	}
	var version, pageSize int
	if err = db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version > 1 {
		return errors.New("unsupported database version")
	}
	if err = db.QueryRow("PRAGMA page_size").Scan(&pageSize); err != nil {
		return err
	}
	s.maxPages = (128 << 20) / pageSize
	if _, err = db.Exec(fmt.Sprintf("PRAGMA max_page_count=%d", s.maxPages)); err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(schema); err != nil {
		return err
	}
	if _, err = tx.Exec("UPDATE auth_coverage SET closed=1 WHERE closed=0"); err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT OR REPLACE INTO meta VALUES('run_id',?)", randomID()); err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT OR IGNORE INTO meta VALUES('horizon_ms',?),('home_secret',?)", strconv.FormatInt(now, 10), randomID()); err != nil {
		return err
	}
	// The old aggregate has no trustworthy owner.
	if _, err = tx.Exec("DELETE FROM meta WHERE k='dropped_outbox_count'"); err != nil {
		return err
	}
	if err = tx.QueryRow("SELECT v FROM meta WHERE k='horizon_ms'").Scan(&s.horizon); err != nil {
		return err
	}
	if err = tx.QueryRow("SELECT v FROM meta WHERE k='home_secret'").Scan(&s.secret); err != nil {
		return err
	}
	return tx.Commit()
}

func drop(tx *sql.Tx, condition string, args ...any) error {
	rows, err := tx.Query("DELETE FROM usage_outbox WHERE state=0 AND "+condition+" RETURNING target_ns", args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	counts := map[string]int64{}
	for rows.Next() {
		var ns string
		if err := rows.Scan(&ns); err != nil {
			return err
		}
		counts[ns]++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for ns, n := range counts {
		if _, err := tx.Exec(`INSERT INTO ns_stats(target_ns,dropped_outbox) VALUES(?,?)
 ON CONFLICT(target_ns) DO UPDATE SET dropped_outbox=dropped_outbox+excluded.dropped_outbox`, ns, n); err != nil {
			return err
		}
	}
	return nil
}

func (s *session) prune(tx *sql.Tx, now time.Time) error {
	// Removed files cannot consume queue slots indefinitely.
	if _, err := tx.Exec("DELETE FROM scan_queue WHERE since_ms<?", now.UnixMilli()-usage.AcceptWindowSeconds*1000); err != nil {
		return err
	}
	// Leave one day for retries. Each queue keeps its own server window
	// even when another tenant is enrolled or config is unavailable.
	serverMs := s.serverNow(now).UnixMilli()
	first := usage.FirstGapDay(serverMs)
	if _, err := tx.Exec("DELETE FROM observation_seen WHERE day<?", first); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM observation_days WHERE day<?", first); err != nil {
		return err
	}
	const cutoff = `? - 1000 * max(86400, coalesce((SELECT accept_window_seconds FROM ns_stats WHERE target_ns=q.target_ns), ?) - 86400)`
	if _, err := tx.Exec("DELETE FROM auth_coverage AS q WHERE closed=1 AND to_ms + coalesce((SELECT offset_ms FROM coverage_clock WHERE coverage_id=q.id),0) < "+cutoff, serverMs, usage.AcceptWindowSeconds); err != nil {
		return err
	}
	if err := drop(tx, "rowid IN (SELECT rowid FROM usage_outbox AS q WHERE state=0 AND logged_ms < ? AND logged_ms < "+cutoff+")", serverMs-86400000, serverMs, usage.AcceptWindowSeconds); err != nil {
		return err
	}
	if err := drop(tx, "rowid IN (SELECT rowid FROM usage_outbox WHERE state=0 ORDER BY logged_ms LIMIT (SELECT max(0,count(*)-100000) FROM usage_outbox WHERE state=0))"); err != nil {
		return err
	}
	// Reserve pages for the next atomic cursor + outbox commit. SQLite reuses
	// freelist pages in DELETE mode. max_page_count is the hard ceiling.
	var used int
	if err := tx.QueryRow("SELECT page_count-freelist_count FROM pragma_page_count,pragma_freelist_count").Scan(&used); err != nil {
		return err
	}
	if used > s.maxPages*7/8 {
		return drop(tx, "rowid IN (SELECT rowid FROM usage_outbox WHERE state=0 ORDER BY logged_ms LIMIT 4096)")
	}
	return nil
}
