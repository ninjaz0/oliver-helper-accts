package agentusage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

const (
	MaxRoundBytes     = 16 << 20
	MaxRoundFiles     = 64
	fingerprintBudget = 2*(4096+64) + usage.BufSize
)

func FileIdentity(path string) (string, bool, os.FileInfo, error) { return identity(path, false) }
func DirIdentity(path string) (string, bool, error) {
	k, l, _, err := identity(path, true)
	return k, l, err
}

type round struct {
	*session
	ctx           context.Context
	dirs, files   map[string]bool
	remaining     int64
	count         int
	compressed    int64
	cutoffHome    string
	coldBefore    time.Time
	pending, only map[string]bool
}

func (s *session) scan(ctx context.Context, homes []home) error {
	r := round{session: s, ctx: ctx, dirs: map[string]bool{}, files: map[string]bool{}, remaining: MaxRoundBytes}
	for _, h := range homes {
		// Once coverage has begun, an unavailable config must not advance
		// the EOF baseline past files created while waiting for a key.
		if h.initialized && h.from == h.to || len(s.key) == 0 && (h.initialized || h.from < h.to) {
			continue
		}
		for _, name := range []string{"sessions", "archived_sessions"} {
			err := r.walk(h, filepath.Join(h.path, name), name == "sessions")
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
		}
		if !h.initialized {
			if _, err := s.db.Exec("UPDATE home_flags SET initialized=1 WHERE home_key=?", h.key); err != nil {
				return err
			}
		}
	}
	s.compressed = r.compressed
	return nil
}

func (r *round) walk(h home, path string, recursive bool) error {
	key, link, err := DirIdentity(path)
	if os.IsNotExist(err) || link {
		return nil
	}
	if err != nil {
		return err
	}
	if r.dirs[key] {
		return nil
	}
	r.dirs[key] = true
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err = r.ctx.Err(); err != nil {
			return err
		}
		if !r.stillActive(r.prev) {
			return io.EOF
		}
		if entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		p := filepath.Join(path, entry.Name())
		switch {
		case entry.IsDir():
			if recursive {
				if err = r.walk(h, p, true); err != nil {
					return err
				}
			}
		case strings.HasSuffix(entry.Name(), ".jsonl.zst"):
			// Codex retains compressed history in both trees. An archive
			// predating this home's confirmed interval cannot describe a
			// gap in it. Keep changes during coverage unverified.
			info, err := entry.Info()
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return err
			}
			if info.Mode().IsRegular() && info.Size() > 0 && info.ModTime().UnixMilli() >= h.from {
				r.compressed++
			}
		case strings.HasSuffix(entry.Name(), ".jsonl") && entry.Type().IsRegular():
			if err = r.file(h, p); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
	return nil
}

type cursor struct {
	offset, size, mtime int64
	head, guard         []byte
	more                bool
	state               usage.CodexParserState
}

func fingerprint(f *os.File, off int64) ([]byte, []byte, error) {
	var b [4096]byte
	if _, err := f.ReadAt(b[:min(off, 4096)], 0); err != nil {
		return nil, nil, err
	}
	head := sha256.Sum256(b[:min(off, 4096)])
	n := min(off, 64)
	if _, err := f.ReadAt(b[:n], off-n); err != nil {
		return nil, nil, err
	}
	tail := sha256.Sum256(b[:n])
	return head[:], tail[:], nil
}

func (r *round) file(h home, path string) error {
	key, link, info, err := FileIdentity(path)
	if err != nil || link || r.files[key] || r.only != nil && !r.only[key] {
		return err
	}
	r.files[key] = true
	var c cursor
	var raw []byte
	err = r.db.QueryRow(`SELECT committed_offset,observed_size,mtime_ns,head_hash,guard_hash,needs_continue,parser_state
 FROM rollout_cursors WHERE home_key=? AND file_key=?`, h.key, key).Scan(&c.offset, &c.size, &c.mtime, &c.head, &c.guard, &c.more, &raw)
	exists := err == nil
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if exists && !h.initialized {
		return nil
	}
	if h.initialized && !c.more {
		if r.cutoffHome != h.key {
			var earliest int64
			if err := r.db.QueryRow(`SELECT coalesce(min(from_ms),?) FROM auth_coverage WHERE target_ns=? AND home_key=?`,
				r.horizon, r.ns, h.key).Scan(&earliest); err != nil {
				return err
			}
			r.coldBefore = time.UnixMilli(max(earliest, r.horizon)).Add(-24 * time.Hour)
			r.cutoffHome = h.key
		}
		if info.ModTime().Before(r.coldBefore) {
			return nil
		}
	}
	if exists {
		same := info.Size() == c.size && info.ModTime().UnixNano() == c.mtime && !c.more
		if err = json.Unmarshal(raw, &c.state); err != nil {
			return err
		}
		// This also skips all unchanged cold files. A pending legacy slot
		// still needs an idle flush even if Windows retained an old mtime.
		if same && (c.state.PendingLegacy == nil || h.to-c.state.PendingLegacy.ObservedAtMs < usage.LegacyPendingIdleMs) {
			if r.pending != nil && c.state.PendingLegacy != nil && c.state.Meta.CreatorAccountID != "" && c.state.Meta.CreatorUserID != "" {
				r.pending[key] = true
			}
			return nil
		}
	}
	if r.count >= MaxRoundFiles || r.remaining < fingerprintBudget+usage.MaxSessionMetaBytes+1 {
		return io.EOF
	}
	r.count++
	r.remaining -= fingerprintBudget
	f, err := OpenReadShared(path)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(fi, info) {
		return nil
	}
	if c.offset > 0 && fi.Size() >= c.offset {
		head, guard, err := fingerprint(f, c.offset)
		if err != nil {
			return err
		}
		if !bytes.Equal(head, c.head) || !bytes.Equal(guard, c.guard) {
			c = cursor{}
		}
	} else if fi.Size() < c.offset {
		c = cursor{}
	}
	c.size, c.mtime = fi.Size(), fi.ModTime().UnixNano()
	var events []usage.ParsedEvent
	// Initializing a large home may span many probes. Only skip to EOF on
	// the first observation or for files older than the confirmed interval.
	// Later arrivals still have to pass the per-event coverage check.
	if !h.initialized && (h.from == h.to || len(r.key) == 0 || fi.ModTime().UnixMilli() < h.from) {
		c.offset = c.size
		if c.size > 0 {
			var b [1]byte
			if _, err = f.ReadAt(b[:], c.size-1); err != nil {
				return err
			}
			c.state.DiscardUntilLF = b[0] != '\n'
		}
	} else {
		// EOF baselines and redacted cursors have no creator identity. Recover
		// just the header on append, never replay events before the checkpoint.
		if c.offset > 0 && c.state.MetaStatus == usage.MetaInit && c.size > c.offset {
			limit := min(c.size, int64(usage.MaxSessionMetaBytes+1))
			var header usage.CodexParserState
			// A one-byte budget lets ParseChunk consume at most its first line.
			result, err := usage.ParseChunk(io.NewSectionReader(f, 0, limit), &header, 1, h.to, filepath.Base(path))
			if err != nil {
				return err
			}
			if result.BytesConsumed == 0 && limit > usage.MaxSessionMetaBytes {
				header.MetaStatus = usage.MetaUnreadable
			}
			c.state.Meta, c.state.MetaStatus = header.Meta, header.MetaStatus
			// One buffer of read-ahead is included in fingerprintBudget.
			if result.BytesConsumed == 0 {
				r.remaining -= limit
			} else {
				r.remaining -= result.BytesConsumed
			}
		}
		// Limit the reader as well as ParseChunk: its first line may otherwise
		// exceed the parser budget. Never read past the observed EOF.
		n := min(c.size-c.offset, r.remaining)
		r.remaining -= n
		result, err := usage.ParseChunk(io.NewSectionReader(f, c.offset, n), &c.state, n, h.to, filepath.Base(path))
		if err != nil {
			return err
		}
		events = result.Events
		c.offset += result.BytesConsumed
		c.more = c.offset < c.size && (result.BudgetExhausted || r.remaining == 0)
		if result.BytesConsumed == 0 && n > usage.MaxSessionMetaBytes {
			// Even a valid target cannot fit this line. Drain it across ticks without
			// treating embedded fragments as new JSON. Fail closed for oversized meta.
			var prefix [usage.BufSize]byte
			if _, err = f.ReadAt(prefix[:], c.offset); err != nil {
				return err
			}
			if c.state.MetaStatus == usage.MetaInit && usage.IsSessionMetaPrefix(prefix[:]) {
				c.state.MetaStatus = usage.MetaUnreadable
				c.state.PendingLegacy = nil
			}
			c.state.OversizeLines++
			c.state.DiscardUntilLF = true
			c.offset += n
			c.more = c.offset < c.size
		}
		if !c.more && c.offset == c.size {
			if e := usage.FlushPending(&c.state, h.to, false); e != nil {
				events = append(events, *e)
			}
		}
		// Keep the original checkpoint until the next probe confirms the tail.
		// Far-future events are excluded instead of permanently pinning a file.
		for _, e := range events {
			if e.LoggedMs > h.to && e.LoggedMs <= h.to+5000 {
				return nil
			}
		}
	}
	c.head, c.guard, err = fingerprint(f, c.offset)
	if err != nil {
		return err
	}
	return r.commit(h, key, c, events)
}

func (r *round) commit(h home, key string, c cursor, events []usage.ParsedEvent) error {
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, e := range events {
		w, err := r.attributeEvent(tx, h, e)
		if err != nil {
			return err
		}
		if w == nil {
			continue
		}
		payload, err := json.Marshal(w)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT OR IGNORE INTO usage_outbox(target_ns,eid,key_version,logged_ms,payload) VALUES(?,?,?,?,?)`, r.ns, w.EID, r.version, w.LoggedMs, payload); err != nil {
			return err
		}
	}
	if c.state.PendingLegacy != nil {
		tmp := c.state
		if pending := usage.FlushPending(&tmp, h.to, true); pending != nil {
			if pending.LoggedMs > h.to && pending.LoggedMs <= h.to+5000 {
				return nil
			}
			w, err := r.attributeEvent(tx, h, *pending)
			if err != nil {
				return err
			}
			if w == nil {
				c.state.PendingLegacy = nil
			} else if r.pending != nil && w.Quality == usage.QualityObservedHigh {
				r.pending[key] = true
			}
		}
	}
	// Do not persist session details for unverified creators. A different
	// grant may own this file later, so distinguish redaction from corruption.
	m := &c.state.Meta
	owned := m.CreatorAccountID == r.prev.ChatGPTAccountID && m.CreatorUserID == r.prev.ChatGPTUserID
	legacy := m.CreatorAccountID == "" && m.CreatorUserID == "" && c.state.MetaStatus == usage.MetaOK &&
		r.estimate(h, usage.ParsedEvent{Originator: m.Originator, IsDerived: m.IsDerived, LoggedMs: h.to})
	if !owned && !legacy {
		status := usage.MetaInit
		if c.state.MetaStatus == usage.MetaUnreadable {
			status = usage.MetaUnreadable
		}
		c.state = usage.CodexParserState{MetaStatus: status, DiscardUntilLF: c.state.DiscardUntilLF}
	} else {
		m.ForkedFromID, m.ParentThreadID, m.CLIVersion = "", "", ""
		if !usage.IsFirstPartyOriginator(m.Originator) {
			m.Originator = ""
		}
	}
	oversize, unknown := c.state.OversizeLines, c.state.UnknownFormatLines
	c.state.OversizeLines, c.state.UnknownFormatLines = 0, 0
	raw, err := json.Marshal(c.state)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT OR REPLACE INTO rollout_cursors(home_key,file_key,committed_offset,observed_size,mtime_ns,head_hash,guard_hash,discard_until_lf,needs_continue,parser_state)
 VALUES(?,?,?,?,?,?,?,?,?,?)`, h.key, key, c.offset, c.size, c.mtime, c.head, c.guard, c.state.DiscardUntilLF, c.more, raw); err != nil {
		return err
	}
	if len(events) > 0 {
		if err = r.prune(tx, time.UnixMilli(h.to)); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	r.status.OversizeLines += oversize
	r.status.UnknownFormat += unknown
	return nil
}
