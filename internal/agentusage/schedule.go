package agentusage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

type candidate struct {
	h            home
	key, path    string
	info         os.FileInfo
	size, mtime  int64
	since, order int64
	verify       bool
}

type round struct {
	*session
	ctx                  context.Context
	tail                 *closingScan
	dirs, files          map[string]bool
	remaining            int64
	count                int
	compressed           int64
	dirty, checks        []*candidate
	blocked              map[string]bool
	unreadable, parseGap bool
	backlog, oldest      int64
}

var errChanged = errors.New("usage evidence changed")

func (r *round) check() error {
	if err := r.ctx.Err(); err != nil {
		return err
	}
	if r.tail != nil {
		if !r.tail.matches(r.ev.Load()) || r.ns != r.tail.Namespace {
			return errChanged
		}
	} else if !r.stillActive(r.prev) {
		return errChanged
	}
	return nil
}

func (s *session) scan(ctx context.Context, homes []home) error {
	return s.scanRound(ctx, homes, nil)
}

func (s *session) scanRound(ctx context.Context, homes []home, tail *closingScan) (err error) {
	r := round{session: s, ctx: ctx, tail: tail, dirs: map[string]bool{}, files: map[string]bool{}, blocked: map[string]bool{}, remaining: MaxRoundBytes}
	defer func() {
		// A byte/file limit never discards diagnostics from other trees.
		s.compressed = r.compressed
		if errors.Is(err, errChanged) {
			err = nil
		}
	}()
	var lanes [][]*candidate
	for _, h := range homes {
		if h.initialized && h.from == h.to || len(s.key) == 0 && (h.initialized || h.from < h.to) {
			continue
		}
		if err = r.check(); err != nil {
			return err
		}
		if id, link, e := DirIdentity(h.path); e != nil || link || id != h.identity {
			r.unavailable(h)
			continue
		}
		var earliest int64
		if err = s.db.QueryRow("SELECT coalesce(min(from_ms),?) FROM auth_coverage WHERE target_ns=? AND home_key=?", s.horizon, s.ns, h.key).Scan(&earliest); err != nil {
			return err
		}
		cold := time.UnixMilli(max(earliest, min(s.horizon, h.from))).Add(-24 * time.Hour)
		for _, name := range []string{"sessions", "archived_sessions"} {
			var lane []*candidate
			if err = r.walk(h, filepath.Join(h.path, name), cold, &lane); err != nil {
				return err
			}
			lanes = append(lanes, lane)
		}
	}
	// Interleave newly discovered work across homes and trees, active first.
	for i := 0; ; i++ {
		added := false
		for _, lane := range lanes {
			if i < len(lane) {
				r.dirty = append(r.dirty, lane[i])
				added = true
			}
		}
		if !added {
			break
		}
	}
	if err = r.check(); err != nil {
		return err
	}
	if tail != nil && tail.Frozen {
		for key := range tail.Files {
			if !r.files[key] {
				r.unreadable = true
			}
		}
	}
	if tail != nil && !tail.Frozen && len(tail.Files) > 0 {
		tail.Frozen = true
		if err = s.saveClosing(tail); err != nil {
			return err
		}
	}
	if err = r.schedule(); err != nil {
		return err
	}
	var verified string
	// One rotating block check precedes the dirty queue. Its read budget
	// cannot be consumed by a continuously growing file.
	jobs := r.dirty
	if len(r.checks) > 0 {
		jobs = slices.Concat(r.checks[:1], jobs)
	}
	for _, job := range jobs {
		if err = r.check(); err != nil {
			return err
		}
		if r.count >= MaxRoundFiles || r.remaining < fingerprintBudget+2*blockSize+usage.MaxSessionMetaBytes+1 {
			if !job.verify {
				r.deferFile(job)
			}
			continue
		}
		if job.verify {
			verified = job.key
		}
		r.count++
		r.remaining -= fingerprintBudget
		if err = r.file(job); err != nil {
			var local *os.PathError
			if !errors.As(err, &local) && !errors.Is(err, io.EOF) && !errors.Is(err, os.ErrInvalid) {
				return err
			}
			r.unavailable(job.h)
			r.deferFile(job)
			if err = r.rotate(job); err != nil {
				return err
			}
		}
	}
	if err = r.check(); err != nil {
		return err
	}
	if verified != "" && len(r.checks) > 1 {
		if _, err = s.db.Exec("INSERT OR REPLACE INTO meta VALUES('verify_after',?)", verified); err != nil {
			return err
		}
	}
	for _, h := range homes {
		if !h.initialized && !r.blocked[h.key] && (len(s.key) > 0 || h.from == h.to) {
			if _, err = s.db.Exec("UPDATE home_flags SET initialized=1 WHERE home_key=?", h.key); err != nil {
				return err
			}
		}
	}
	if tail != nil {
		tail.unreadable = r.unreadable
	}
	st := &s.status
	st.BacklogFiles, st.OldestPendingAt, st.CoverageGapReason = r.backlog, "", ""
	if r.oldest > 0 {
		st.OldestPendingAt = time.UnixMilli(r.oldest).UTC().Format(time.RFC3339)
	}
	switch {
	case tail != nil && (r.backlog > 0 || r.unreadable):
		st.CoverageGapReason = "closing_incomplete"
	case r.unreadable:
		st.CoverageGapReason = "file_unreadable"
	case r.backlog > 0:
		st.CoverageGapReason = "scan_budget"
	case r.parseGap:
		st.CoverageGapReason = "parse_gap"
	}
	return nil
}

func (r *round) unavailable(h home) { r.unreadable = true; r.blocked[h.key] = true }

func (r *round) deferFile(j *candidate) {
	r.blocked[j.h.key] = true
	r.backlog++
	if r.oldest == 0 || j.since < r.oldest {
		r.oldest = j.since
	}
}

// Inventory is independent of the content budget. No path or parser body
// goes into the scheduling queue. A failed directory cannot hide its peers.
func (r *round) walk(h home, path string, cold time.Time, lane *[]*candidate) error {
	key, link, err := DirIdentity(path)
	if os.IsNotExist(err) || link {
		return nil
	}
	if err != nil {
		r.unavailable(h)
		return nil
	}
	if r.dirs[key] {
		return nil
	}
	r.dirs[key] = true
	entries, err := os.ReadDir(path)
	if err != nil {
		r.unavailable(h)
		return nil
	}
	for _, e := range entries {
		if err = r.check(); err != nil {
			return err
		}
		if e.Type()&os.ModeSymlink != 0 {
			continue
		}
		p := filepath.Join(path, e.Name())
		switch {
		case e.IsDir():
			if err = r.walk(h, p, cold, lane); err != nil {
				return err
			}
		case strings.HasSuffix(p, ".jsonl.zst"):
			info, err := e.Info()
			if err != nil {
				if !os.IsNotExist(err) {
					r.unavailable(h)
				}
				continue
			}
			if info.Mode().IsRegular() && info.Size() > 0 && info.ModTime().UnixMilli() >= h.from {
				r.compressed++
			}
		case strings.HasSuffix(p, ".jsonl") && e.Type().IsRegular():
			key, link, info, err := FileIdentity(p)
			if err != nil {
				if !os.IsNotExist(err) {
					r.unavailable(h)
				}
				continue
			}
			if link || r.files[key] {
				continue
			}
			r.files[key] = true
			j := &candidate{h: h, key: key, path: p, info: info, size: info.Size(), mtime: info.ModTime().UnixNano(), since: h.to}
			if r.tail != nil && r.tail.Frozen {
				limit, ok := r.tail.Files[key]
				if !ok || limit.Home != h.key {
					continue
				}
				if j.size < limit.Size || j.size == limit.Size && j.mtime != limit.Mtime {
					r.unavailable(h)
					continue
				}
				j.size, j.mtime = limit.Size, limit.Mtime
			}
			var size, mtime int64
			var more bool
			var raw []byte
			err = r.db.QueryRow("SELECT observed_size,mtime_ns,needs_continue,parser_state FROM rollout_cursors WHERE home_key=? AND file_key=?", h.key, key).Scan(&size, &mtime, &more, &raw)
			if err != nil && err != sql.ErrNoRows {
				return err
			}
			if !h.initialized && err == nil && !more && (h.from == h.to || size == j.size && mtime == j.mtime) {
				continue
			}
			if h.initialized && !more && info.ModTime().Before(cold) {
				continue
			}
			if err == nil && !more && size == j.size && mtime == j.mtime {
				var state usage.CodexParserState
				if err = json.Unmarshal(raw, &state); err != nil {
					return err
				}
				if state.PendingLegacy == nil || h.to-state.PendingLegacy.ObservedAtMs < usage.LegacyPendingIdleMs {
					if r.tail != nil {
						if state.PendingLegacy != nil {
							r.tail.pending = true
							if !r.tail.Frozen {
								r.tail.Files[key] = fileLimit{h.key, j.size, j.mtime}
							}
						}
					} else {
						j.verify = true
						r.checks = append(r.checks, j)
					}
					continue
				}
			}
			if r.tail != nil && !r.tail.Frozen {
				r.tail.Files[key] = fileLimit{h.key, j.size, j.mtime}
			}
			*lane = append(*lane, j)
		}
	}
	return nil
}

// New arrivals join behind outstanding work. Partial reads move to the
// back in the same transaction as their outbox rows and byte checkpoint.
func (r *round) schedule() error {
	tx, err := r.db.BeginTx(r.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, j := range r.dirty {
		if err = r.check(); err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT OR IGNORE INTO scan_queue(target_ns,home_key,file_key,since_ms) VALUES(?,?,?,?)", r.ns, j.h.key, j.key, j.since); err != nil {
			return err
		}
		if err = tx.QueryRow("SELECT seq,since_ms FROM scan_queue WHERE target_ns=? AND home_key=? AND file_key=?", r.ns, j.h.key, j.key).Scan(&j.order, &j.since); err != nil {
			return err
		}
	}
	var after string
	if len(r.checks) > 1 {
		if err = tx.QueryRow("SELECT coalesce((SELECT v FROM meta WHERE k='verify_after'),'')").Scan(&after); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	sort.Slice(r.dirty, func(i, j int) bool { return r.dirty[i].order < r.dirty[j].order })
	// A single durable checkpoint rotates spare fingerprint checks.
	sort.Slice(r.checks, func(i, j int) bool { return r.checks[i].key < r.checks[j].key })
	n := sort.Search(len(r.checks), func(i int) bool { return r.checks[i].key > after })
	r.checks = slices.Concat(r.checks[n:], r.checks[:n])
	return nil
}

const rotateFileSQL = "INSERT OR REPLACE INTO scan_queue(target_ns,home_key,file_key,since_ms) VALUES(?,?,?,?)"

func (r *round) rotate(j *candidate) error {
	_, err := r.db.Exec(rotateFileSQL, r.ns, j.h.key, j.key, j.since)
	return err
}
