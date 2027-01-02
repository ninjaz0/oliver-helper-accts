package agentusage

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

const (
	blockSize         = 128 << 10
	MaxRoundBytes     = 16 << 20
	MaxRoundFiles     = 64
	fingerprintBudget = 2*(4096+64) + 2*usage.BufSize // header read-ahead and oversized prefix
)

func FileIdentity(path string) (string, bool, os.FileInfo, error) { return identity(path, false) }
func DirIdentity(path string) (string, bool, error) {
	k, l, _, err := identity(path, true)
	return k, l, err
}

type cursor struct {
	offset, size, mtime int64
	head, guard         []byte
	more                bool
	state               usage.CodexParserState
	blocks              []blockDigest
	reset               bool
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

// A reply already covered on the preceding clock is ready to checkpoint
// now. Re-reading it later could put it in the new clock's overlap.
func (h home) waitForProbe(ms int64) bool {
	return h.closedAt == 0 && ms > max(h.to, h.beforeRollback) && ms <= h.to+5000
}

func (r *round) file(j *candidate) error {
	h, key, path := j.h, j.key, j.path
	var c cursor
	var raw []byte
	err := r.db.QueryRow(`SELECT committed_offset,observed_size,mtime_ns,head_hash,guard_hash,needs_continue,parser_state
 FROM rollout_cursors WHERE home_key=? AND file_key=?`, h.key, key).Scan(&c.offset, &c.size, &c.mtime, &c.head, &c.guard, &c.more, &raw)
	exists := err == nil
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if exists {
		if err = json.Unmarshal(raw, &c.state); err != nil {
			return err
		}
	}
	if id, link, err := DirIdentity(h.path); err != nil || link || id != h.identity {
		return os.ErrInvalid
	}
	f, err := OpenReadShared(path)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(fi, j.info) || fi.Size() < j.size {
		return os.ErrInvalid
	}
	if c.offset > 0 && j.size >= c.offset {
		head, guard, err := fingerprint(f, c.offset)
		if err != nil {
			return err
		}
		if !bytes.Equal(head, c.head) || !bytes.Equal(guard, c.guard) {
			if h.closedAt != 0 {
				return os.ErrInvalid
			}
			c = cursor{}
		}
	} else if j.size < c.offset {
		if h.closedAt != 0 {
			return os.ErrInvalid
		}
		c = cursor{}
	}
	if j.verify && (c.offset > 0 || j.size == 0) {
		same, e := r.verifyBlock(f, j, c.offset)
		if e != nil || same {
			return e
		}
		c = cursor{}
	}
	// The next digest covers this partial block again. Compare it first, or an
	// append would turn a rewrite into the trusted baseline.
	if start := c.offset - c.offset%blockSize; !j.verify && start < c.offset && j.size > c.offset {
		same, e := r.sameTail(f, j, start, c.offset-start)
		if e != nil {
			return e
		}
		if !same {
			if h.closedAt != 0 {
				return os.ErrInvalid
			}
			c = cursor{}
		}
	}
	c.reset = c.offset == 0
	c.size, c.mtime = j.size, j.mtime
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
		unread := c.size - c.offset
		// Hash only committed bytes. A partial final block is replaced on
		// append, so small appends do not grow an unbounded list of checks.
		start := c.offset - c.offset%blockSize
		prefix := c.offset - start
		if unread == 0 {
			prefix = 0
			start = c.offset
		}
		n := min(unread, r.remaining-prefix)
		r.remaining -= n + prefix
		buf := make([]byte, n+prefix)
		if _, err = io.ReadFull(checkedReader{r, io.NewSectionReader(f, start, int64(len(buf)))}, buf); err != nil {
			return err
		}
		result, err := usage.ParseChunk(checkedReader{r, bytes.NewReader(buf[prefix:])}, &c.state, n, h.to, filepath.Base(path))
		if err != nil {
			return err
		}
		events = result.Events
		c.offset += result.BytesConsumed
		c.more = c.offset < c.size && (result.BudgetExhausted || n < unread)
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
			if usage.IsUsageLinePrefix(prefix[:]) {
				c.state.OversizeLines++
			}
			c.state.DiscardUntilLF = true
			c.offset += n
			c.more = c.offset < c.size
		}
		for start < c.offset {
			size := min(c.offset-start, int64(blockSize))
			c.blocks = append(c.blocks, blockDigest{start, size, sha256.Sum256(buf[:size])})
			start += size
			buf = buf[size:]
		}
		if !c.more && c.offset == c.size {
			if e := usage.FlushPending(&c.state, h.to, false); e != nil {
				events = append(events, *e)
			}
		}
		// Keep the original checkpoint until the next probe confirms the tail.
		// Far-future events are excluded instead of permanently pinning a file.
		for _, e := range events {
			if h.waitForProbe(e.LoggedMs) {
				return r.rotate(j)
			}
		}
	}
	c.head, c.guard, err = fingerprint(f, c.offset)
	if err != nil {
		return err
	}
	return r.commit(j, c, events)
}

func (r *round) commit(j *candidate, c cursor, events []usage.ParsedEvent) error {
	h, key := j.h, j.key
	if err := r.check(); err != nil {
		return err
	}
	tx, err := r.db.BeginTx(r.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var gaps usage.GapCounts
	for _, e := range events {
		if err := r.check(); err != nil {
			return err
		}
		w, err := r.attributeEvent(tx, h, e, &gaps, false)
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
			if h.waitForProbe(pending.LoggedMs) {
				if err = tx.Rollback(); err != nil {
					return err
				}
				return r.rotate(j)
			}
			w, err := r.attributeEvent(tx, h, *pending, &gaps, true)
			if err != nil {
				return err
			}
			if w == nil {
				c.state.PendingLegacy = nil
			} else if r.tail != nil && w.Quality == usage.QualityObservedHigh {
				r.tail.pending = true
			}
		}
	}
	oversize, unknown := c.state.OversizeLines, c.state.UnknownFormatLines
	anomalies := c.state.AnomalyCount
	c.state.AnomalyCount = 0
	// Do not persist session details for unverified creators. A different
	// grant may own this file later, so distinguish redaction from corruption.
	m := &c.state.Meta
	owned := m.CreatorAccountID == r.prev.ChatGPTAccountID && m.CreatorUserID == r.prev.ChatGPTUserID
	legacy := m.CreatorAccountID == "" && m.CreatorUserID == "" && c.state.MetaStatus == usage.MetaOK &&
		r.estimate(h, usage.ParsedEvent{Originator: m.Originator, IsDerived: m.IsDerived, LoggedMs: h.to})
	if owned {
		gaps.Format = oversize + unknown + anomalies
	} else {
		oversize, unknown, anomalies = 0, 0, 0
	}
	if err = r.addGaps(tx, gaps); err != nil {
		return err
	}
	if !owned && !legacy {
		status := usage.MetaInit
		if c.state.MetaStatus == usage.MetaUnreadable {
			status = usage.MetaUnreadable
		}
		next := usage.CodexParserState{MetaStatus: status, DiscardUntilLF: c.state.DiscardUntilLF}
		if c.state.LedgerMode == usage.LedgerRequest {
			// This belongs to the file. Otherwise a repeated total would count as a
			// new response once the first account is back.
			next.LedgerMode = usage.LedgerRequest
		}
		c.state = next
	} else {
		m.ForkedFromID, m.ParentThreadID, m.CLIVersion = "", "", ""
		if !usage.IsFirstPartyOriginator(m.Originator) {
			m.Originator = ""
		}
	}

	c.state.OversizeLines, c.state.UnknownFormatLines = 0, 0
	raw, err := json.Marshal(c.state)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT OR REPLACE INTO rollout_cursors(home_key,file_key,committed_offset,observed_size,mtime_ns,head_hash,guard_hash,discard_until_lf,needs_continue,parser_state)
 VALUES(?,?,?,?,?,?,?,?,?,?)`, h.key, key, c.offset, c.size, c.mtime, c.head, c.guard, c.state.DiscardUntilLF, c.more, raw); err != nil {
		return err
	}
	if c.reset {
		if _, err = tx.Exec("DELETE FROM rollout_checks WHERE home_key=? AND file_key=?", h.key, key); err != nil {
			return err
		}
	}
	for _, b := range c.blocks {
		if _, err = tx.Exec(saveBlockSQL, h.key, key, b.start, b.size, b.digest[:]); err != nil {
			return err
		}
	}
	if len(events) > 0 {
		if err = r.prune(tx, time.UnixMilli(h.to)); err != nil {
			return err
		}
	}
	if c.more {
		_, err = tx.Exec(rotateFileSQL, r.ns, h.key, key, j.since)
	} else {
		_, err = tx.Exec("DELETE FROM scan_queue WHERE target_ns=? AND home_key=? AND file_key=?", r.ns, h.key, key)
	}
	if err != nil {
		return err
	}
	if err = r.check(); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if c.more {
		r.deferFile(j)
	}
	if unknown > 0 || oversize > 0 || anomalies > 0 {
		r.parseGap = true
	}
	r.status.OversizeLines += oversize
	r.status.UnknownFormat += unknown
	return nil
}

// ParseChunk can span many buffers. Stop at the next read when a grant
// changes, even while draining an oversized JSON line.
type checkedReader struct {
	round  *round
	reader io.Reader
}

func (r checkedReader) Read(p []byte) (int, error) {
	if err := r.round.check(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

type blockDigest struct {
	start, size int64
	digest      [sha256.Size]byte
}

func (r *round) sameTail(f *os.File, j *candidate, start, size int64) (bool, error) {
	var saved int64
	var digest []byte
	err := r.db.QueryRow("SELECT size,digest FROM rollout_checks WHERE home_key=? AND file_key=? AND start=?", j.h.key, j.key, start).Scan(&saved, &digest)
	if errors.Is(err, sql.ErrNoRows) || err == nil && saved != size {
		return true, nil // not recorded yet, as in older databases
	}
	if err != nil {
		return false, err
	}
	buf := make([]byte, size)
	if _, err = f.ReadAt(buf, start); err != nil {
		return false, err
	}
	r.remaining -= size
	sum := sha256.Sum256(buf)
	return bytes.Equal(sum[:], digest), nil
}

const saveBlockSQL = "INSERT OR REPLACE INTO rollout_checks(home_key,file_key,start,size,digest) VALUES(?,?,?,?,?)"

func (r *round) verifyBlock(f *os.File, j *candidate, offset int64) (bool, error) {
	var start, size int64
	var digest []byte
	// Older cursors and EOF baselines have no checks. Fill their prefix
	// backwards, one block per visit, without replaying personal history.
	if offset == 0 {
		return true, nil
	}
	var first int64
	err := r.db.QueryRow("SELECT coalesce(min(start),?) FROM rollout_checks WHERE home_key=? AND file_key=?", offset, j.h.key, j.key).Scan(&first)
	if err != nil {
		return false, err
	}
	if first > 0 {
		start = (first - 1) / blockSize * blockSize
		size = first - start
	} else if err = r.db.QueryRow("SELECT start,size,digest FROM rollout_checks WHERE home_key=? AND file_key=? ORDER BY seq LIMIT 1", j.h.key, j.key).Scan(&start, &size, &digest); err != nil {
		return false, err
	}
	if size < 1 || size > blockSize || start < 0 || start > offset-size {
		return false, os.ErrInvalid
	}
	r.remaining -= size
	buf := make([]byte, size)
	if _, err = f.ReadAt(buf, start); err != nil {
		return false, err
	}
	sum := sha256.Sum256(buf)
	if first == 0 && !bytes.Equal(sum[:], digest) {
		return false, nil
	}
	_, err = r.db.Exec(saveBlockSQL, j.h.key, j.key, start, size, sum[:])
	return true, err
}
