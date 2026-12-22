package egressstore

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/netip"
	"slices"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/egress"
)

// How rounds are settled
//
// A device has one session. Its rounds are due every five seconds, counted
// from the first arrival of the round before, or from the start of the session
// for round 1. The first family that arrives opens a round. The other one may
// follow until three seconds after that arrival or after the due time,
// whichever is earlier. Then the round is settled: a family that is still
// missing is unknown, and a gap starts at the time its first missing round was
// due. More missing rounds extend the same gap. The next sample ends it and
// starts a new segment, even with the same address.
//
// Replacing a session (another process took over, tickets were lost in a
// server restart) does not interrupt the timeline. A gap appears only if a
// round really went missing meanwhile. Ending a session (sign-out, revocation,
// app exit) closes everything without inventing a gap. If the next session
// starts before a round went missing, the closed records continue.

// Event says what started a record.
type Event string

const (
	EventFirst   Event = "first"   // first address of this family on this device
	EventChange  Event = "change"  // the address differs from the one before
	EventResume  Event = "resume"  // first address after a gap
	EventRestart Event = "restart" // same address after collection had stopped
	EventGap     Event = "gap"     // rounds went missing
	EventAbsent  Event = "absent"  // nothing arrived since collection started
)

// Verdict is the outcome of one sample.
type Verdict int

const (
	// Gone: the session is no longer current.
	Gone Verdict = iota
	// Recorded: committed.
	Recorded
	// Repeated: this family already reported this round. Nothing changed.
	Repeated
	// Late: the round is settled. Nothing changed.
	Late
	// Resync: the round number does not match the schedule.
	Resync
)

// Device identifies who reports. Name and OS are kept as a snapshot.
type Device struct{ ID, TenantID, Name, OS string }

// Sample is one address the entry received.
type Sample struct {
	DeviceID, SessionID string
	Round               int64
	Family              egress.Family
	Addr                netip.Addr
	// At is when the request arrived, on this store's clock.
	At time.Time
}

type head struct {
	family    egress.Family
	live      bool
	seen      int64
	due, miss int64
	span      int64
	gap       bool
	ip        netip.Addr
	// start is when the open record began, last the latest observation.
	start, last int64
}

type device struct {
	id, tenant      int64
	session         string
	generation      int64
	lastRound       int64
	deadline        int64
	refRound, refAt int64
	heads           [2]head
}

func (d *device) head(f egress.Family) *head {
	if f == egress.V6 {
		return &d.heads[1]
	}
	return &d.heads[0]
}

// Begin starts a session for dev at the current time, or keeps the running one
// if resume still names it. It returns the id of the session that is current.
func (s *Store) Begin(ctx context.Context, dev Device, resume string, families []egress.Family) (string, error) {
	if dev.ID == "" || dev.TenantID == "" || len(families) == 0 {
		return "", ErrInvalid
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	id := "es_" + hex.EncodeToString(raw[:])
	err := s.write(ctx, func(tx *sql.Tx) error {
		at := s.Now().UnixMilli()
		tenant, err := ensureTenant(tx, dev.TenantID, at)
		if err != nil {
			return err
		}
		d, err := load(tx, dev.ID)
		if errors.Is(err, sql.ErrNoRows) {
			res, err := tx.Exec("INSERT INTO device(tenant, device_id) VALUES(?, ?)", tenant, dev.ID)
			if err != nil {
				return err
			}
			rowID, err := res.LastInsertId()
			if err != nil {
				return err
			}
			d = newDevice(rowID, tenant)
		} else if err != nil {
			return err
		}
		if d.tenant != tenant {
			return ErrConflict
		}
		if _, err := tx.Exec("UPDATE device SET name = ?, os = ? WHERE id = ?", dev.Name, dev.OS, d.id); err != nil {
			return err
		}
		same := resume != "" && d.session == resume
		for i := range d.heads {
			same = same && d.heads[i].live == slices.Contains(families, d.heads[i].family)
		}
		if same {
			id = resume
			return nil
		}
		for i := range d.heads {
			h := &d.heads[i]
			at := max(at, h.last)
			if h.miss != 0 && at >= h.miss {
				if err := s.missed(tx, d, h, at); err != nil {
					return err
				}
			}
			h.seen = 0
			switch {
			case !slices.Contains(families, h.family):
				if err := s.finish(tx, d, h, at); err != nil {
					return err
				}
			case h.live && !h.gap:
				// Whatever was due before stays due. Round 1 is due now, and
				// the agent first has to receive the answer to this call.
				h.due, h.miss = min(h.due, at), min(h.miss, at+interval)
			case !h.live:
				h.live, h.due, h.miss = true, at, at+interval
				if err := s.reopen(tx, d, h, at); err != nil {
					return err
				}
			}
		}
		d.session, d.generation = id, d.generation+1
		d.lastRound, d.deadline, d.refRound, d.refAt = 0, 0, 1, at
		return save(tx, d)
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

// Observe records one sample. Only Recorded and Repeated mean that the sample
// is on disk.
func (s *Store) Observe(ctx context.Context, in Sample) (Verdict, error) {
	addr, fam, ok := egress.Public(in.Addr)
	if !ok || fam != in.Family || in.Round < 1 || in.Round > maxRound || in.SessionID == "" {
		return Gone, ErrInvalid
	}
	verdict := Gone
	err := s.write(ctx, func(tx *sql.Tx) error {
		if s.Now().Sub(in.At) > maxQueue {
			return ErrBusy
		}
		d, err := load(tx, in.DeviceID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		h := d.head(fam)
		if d.session != in.SessionID || !h.live {
			return nil
		}
		at := in.At.UnixMilli()
		switch {
		case in.Round < d.lastRound:
			verdict = Late
			return nil
		case in.Round == d.lastRound && h.seen == in.Round:
			verdict = Repeated
			return nil
		case in.Round == d.lastRound && at >= d.deadline:
			verdict = Late
			return nil
		case in.Round > d.lastRound:
			due := d.refAt + (in.Round-d.refRound)*interval
			// Until the first round arrives, the start of the session is the
			// only reference, and that answer took time to reach the agent.
			tolerance := budget
			if d.lastRound == 0 {
				tolerance = interval
			}
			if at < due-budget || at >= due+tolerance {
				verdict = Resync
				return nil
			}
			for i := range d.heads {
				g := &d.heads[i]
				behind := in.Round > d.lastRound+1 || d.lastRound > 0 && g.seen < d.lastRound
				if g.miss != 0 && (behind || at >= g.miss) {
					if err := s.missed(tx, d, g, at); err != nil {
						return err
					}
				}
			}
			d.lastRound, d.refRound, d.refAt = in.Round, in.Round, at
			d.deadline = min(at+budget, due+tolerance)
			for i := range d.heads {
				if g := &d.heads[i]; g.miss != 0 {
					g.miss = min(g.miss, d.deadline)
				}
			}
		case h.miss != 0 && at >= h.miss:
			if err := s.missed(tx, d, h, at); err != nil {
				return err
			}
		}
		if err := s.seen(tx, d, h, addr, at); err != nil {
			return err
		}
		h.seen = in.Round
		h.due = d.refAt + interval
		h.miss = h.due + budget
		verdict = Recorded
		return save(tx, d)
	})
	if err != nil {
		return Gone, err
	}
	return verdict, nil
}

// End closes the running session of a device. An empty sessionID ends any
// session, otherwise only the named one: a process that hands over must not
// end the session of its successor.
func (s *Store) End(ctx context.Context, deviceID, sessionID string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		d, err := load(tx, deviceID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil || d.session == "" || sessionID != "" && d.session != sessionID {
			return err
		}
		return s.end(tx, d, true)
	})
}

// EndTenant closes every running session of a user.
func (s *Store) EndTenant(ctx context.Context, tenantID string) error {
	return s.endWhere(ctx, "session_id <> '' AND tenant = (SELECT id FROM tenant WHERE tenant_id = ?)", tenantID)
}

// EndAll closes every running session, for example while collection is off.
func (s *Store) EndAll(ctx context.Context) error {
	return s.endWhere(ctx, "session_id <> ''")
}

func (s *Store) endWhere(ctx context.Context, where string, args ...any) error {
	for {
		n := 0
		err := s.write(ctx, func(tx *sql.Tx) error {
			ids, err := column[string](tx, "SELECT device_id FROM device WHERE "+where+" LIMIT 200", args...)
			if err != nil {
				return err
			}
			n = len(ids)
			for _, id := range ids {
				d, err := load(tx, id)
				if err != nil {
					return err
				}
				if err := s.end(tx, d, true); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil || n == 0 {
			return err
		}
	}
}

// end closes the session of d. Rounds that are overdue by now become a gap,
// unless the time the device stopped reporting on purpose is not known.
func (s *Store) end(tx *sql.Tx, d *device, known bool) error {
	at := s.Now().UnixMilli()
	for i := range d.heads {
		h := &d.heads[i]
		at := max(at, h.last)
		if known && h.miss != 0 && at >= h.miss {
			if err := s.missed(tx, d, h, at); err != nil {
				return err
			}
		}
		if err := s.finish(tx, d, h, at); err != nil {
			return err
		}
	}
	d.session, d.lastRound, d.deadline, d.refRound, d.refAt = "", 0, 0, 0, 0
	return save(tx, d)
}

// Sweep opens gaps for rounds that are overdue although no request arrived.
func (s *Store) Sweep(ctx context.Context) error {
	// Each device is looked at once, even if it cannot be settled now.
	for after := int64(0); ; {
		n, err := s.sweepSome(ctx, &after)
		if err != nil || n < sweepBatch {
			return err
		}
	}
}

func (s *Store) sweepSome(ctx context.Context, after *int64) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, maintainTimeout)
	defer cancel()
	limit := s.Now().Add(-sweepGrace).UnixMilli()
	rows, err := s.db.QueryContext(ctx, `SELECT d.id, d.device_id FROM device d WHERE d.id > ?1 AND d.id IN (SELECT device FROM head
		WHERE miss_at IS NOT NULL AND miss_at <= ?2) ORDER BY d.id LIMIT ?3`, *after, limit, sweepBatch)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(after, &id); err != nil {
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(ids) == 0 {
		return 0, err
	}
	// Ask before the write transaction: the licensing database may be busy.
	active, err := s.active(ctx, ids)
	if err != nil {
		return 0, err
	}
	return len(ids), s.write(ctx, func(tx *sql.Tx) error {
		for _, id := range ids {
			d, err := load(tx, id)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			if !active[id] {
				if err := s.end(tx, d, false); err != nil {
					return err
				}
				continue
			}
			for i := range d.heads {
				if h := &d.heads[i]; h.miss != 0 && h.miss <= limit {
					if err := s.missed(tx, d, h, s.Now().UnixMilli()); err != nil {
						return err
					}
				}
			}
			if err := save(tx, d); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) active(ctx context.Context, ids []string) (map[string]bool, error) {
	if s.cfg.Active != nil {
		return s.cfg.Active(ctx, ids)
	}
	all := make(map[string]bool, len(ids))
	for _, id := range ids {
		all[id] = true
	}
	return all, nil
}

// missed turns the outstanding rounds of h into a gap that ends no earlier
// than now. Consecutive missing rounds share one gap.
func (s *Store) missed(tx *sql.Tx, d *device, h *head, now int64) error {
	event, start := EventAbsent, min(h.due, now-1)
	if h.span != 0 {
		event, start = EventGap, max(start, h.last+1)
	}
	if h.gap || start >= now {
		return nil
	}
	h.miss = 0
	if h.span != 0 {
		if _, err := tx.Exec("UPDATE span SET open = 0 WHERE id = ?", h.span); err != nil {
			return err
		}
	}
	res, err := tx.Exec(`INSERT INTO span(tenant, device, family, kind, event, open, start_at) VALUES(?, ?, ?, 'gap', ?, 1, ?)`,
		d.tenant, d.id, h.family, event, start)
	if err != nil {
		return err
	}
	if h.span, err = res.LastInsertId(); err != nil {
		return err
	}
	h.gap, h.ip, h.start, h.last = true, netip.Addr{}, start, 0
	return touch(tx, d.tenant)
}

// seen applies an observed address to h.
func (s *Store) seen(tx *sql.Tx, d *device, h *head, ip netip.Addr, at int64) error {
	event := EventChange
	switch {
	case h.span != 0 && !h.gap && h.ip == ip:
		h.last = max(at, h.last)
		_, err := tx.Exec("UPDATE span SET end_at = ? WHERE id = ?", h.last, h.span)
		return err
	case h.span != 0 && !h.gap:
		at = max(at, h.last+1)
		if _, err := tx.Exec("UPDATE span SET open = 0 WHERE id = ?", h.span); err != nil {
			return err
		}
	default:
		var before []byte
		err := tx.QueryRow(`SELECT ip FROM span WHERE device = ? AND family = ? AND kind = 'address'
			ORDER BY start_at DESC, id DESC LIMIT 1`, d.id, h.family).Scan(&before)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			event = EventFirst
		case err != nil:
			return err
		case h.gap:
			event = EventResume
		case slices.Equal(before, ip.AsSlice()):
			event = EventRestart
		}
		if h.gap {
			at = max(at, h.start+1)
			if _, err := tx.Exec("UPDATE span SET open = 0, end_at = ? WHERE id = ?", at, h.span); err != nil {
				return err
			}
		}
	}
	var place struct{ Country, Region, City, Version string }
	if s.cfg.Locate != nil {
		place = s.cfg.Locate(ip)
	}
	res, err := tx.Exec(`INSERT INTO span(tenant, device, family, kind, event, open, start_at, end_at, ip, country, region, city, geo_version)
		VALUES(?, ?, ?, 'address', ?, 1, ?, ?, ?, ?, ?, ?, ?)`,
		d.tenant, d.id, h.family, event, at, at, ip.AsSlice(), place.Country, place.Region, place.City, place.Version)
	if err != nil {
		return err
	}
	if h.span, err = res.LastInsertId(); err != nil {
		return err
	}
	h.gap, h.ip, h.start, h.last = false, ip, at, at
	return touch(tx, d.tenant)
}

// finish closes the open record of h. An address ends when it was last seen, a
// gap ends now.
func (s *Store) finish(tx *sql.Tx, d *device, h *head, at int64) error {
	if h.span != 0 {
		var err error
		if h.gap {
			_, err = tx.Exec("UPDATE span SET open = 0, end_at = ? WHERE id = ?", max(at, h.start+1), h.span)
		} else {
			_, err = tx.Exec("UPDATE span SET open = 0 WHERE id = ?", h.span)
		}
		if err != nil {
			return err
		}
	}
	changed := h.live
	*h = head{family: h.family}
	if !changed {
		return nil
	}
	return touch(tx, d.tenant)
}

// reopen continues the record that the end of the previous session closed,
// provided no round went missing since. An app that restarts at once, or hands
// over to another process, leaves no trace in the history.
func (s *Store) reopen(tx *sql.Tx, d *device, h *head, at int64) error {
	var id, start, end int64
	var ip []byte
	err := tx.QueryRow(`SELECT id, start_at, COALESCE(end_at, 0), ip FROM span WHERE device = ? AND family = ?
		ORDER BY start_at DESC, id DESC LIMIT 1`, d.id, h.family).Scan(&id, &start, &end, &ip)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil || at >= end+interval+budget {
		return err
	}
	h.span, h.start, h.gap = id, start, ip == nil
	if h.gap {
		h.miss = 0
		_, err = tx.Exec("UPDATE span SET open = 1, end_at = NULL WHERE id = ?", id)
	} else {
		h.ip, _ = netip.AddrFromSlice(ip)
		h.last, h.due, h.miss = end, min(at, end+interval), min(at+interval, end+interval+budget)
		_, err = tx.Exec("UPDATE span SET open = 1 WHERE id = ?", id)
	}
	if err != nil {
		return err
	}
	return touch(tx, d.tenant)
}

func newDevice(id, tenant int64) *device {
	d := &device{id: id, tenant: tenant}
	for i, f := range egress.Families {
		d.heads[i].family = f
	}
	return d
}

func load(tx *sql.Tx, deviceID string) (*device, error) {
	d := newDevice(0, 0)
	if err := tx.QueryRow(`SELECT id, tenant, session_id, generation, last_round, round_deadline, ref_round, ref_at
		FROM device WHERE device_id = ?`, deviceID).
		Scan(&d.id, &d.tenant, &d.session, &d.generation, &d.lastRound, &d.deadline, &d.refRound, &d.refAt); err != nil {
		return nil, err
	}
	rows, err := tx.Query(`SELECT h.family, h.live, h.seen_round, h.due_at, COALESCE(h.miss_at, 0), COALESCE(s.id, 0),
		COALESCE(s.kind, '') = 'gap', s.ip, COALESCE(s.start_at, 0), COALESCE(s.end_at, 0)
		FROM head h LEFT JOIN span s ON s.id = h.span WHERE h.device = ?`, d.id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var h head
		var ip []byte
		if err := rows.Scan(&h.family, &h.live, &h.seen, &h.due, &h.miss, &h.span, &h.gap, &ip, &h.start, &h.last); err != nil {
			return nil, err
		}
		h.ip, _ = netip.AddrFromSlice(ip)
		*d.head(h.family) = h
	}
	return d, rows.Err()
}

func save(tx *sql.Tx, d *device) error {
	if _, err := tx.Exec(`UPDATE device SET session_id = ?, generation = ?, last_round = ?, round_deadline = ?, ref_round = ?, ref_at = ? WHERE id = ?`,
		d.session, d.generation, d.lastRound, d.deadline, d.refRound, d.refAt, d.id); err != nil {
		return err
	}
	for i := range d.heads {
		h := &d.heads[i]
		if _, err := tx.Exec(`INSERT INTO head(device, family, live, seen_round, due_at, miss_at, span) VALUES(?, ?, ?, ?, ?, NULLIF(?, 0), ?)
			ON CONFLICT(device, family) DO UPDATE SET live = excluded.live, seen_round = excluded.seen_round,
			due_at = excluded.due_at, miss_at = excluded.miss_at, span = excluded.span
			WHERE (live, seen_round, due_at, miss_at, span) IS NOT (excluded.live, excluded.seen_round, excluded.due_at, excluded.miss_at, excluded.span)`,
			d.id, h.family, h.live, h.seen, h.due, h.miss, h.span); err != nil {
			return err
		}
	}
	return nil
}

func ensureTenant(tx *sql.Tx, tenantID string, now int64) (int64, error) {
	if _, err := tx.Exec("INSERT INTO tenant(tenant_id, revision) VALUES(?, ?) ON CONFLICT(tenant_id) DO NOTHING", tenantID, now); err != nil {
		return 0, err
	}
	var id int64
	var erasing bool
	err := tx.QueryRow("SELECT id, erasing FROM tenant WHERE tenant_id = ?", tenantID).Scan(&id, &erasing)
	if err == nil && erasing {
		err = ErrErasing
	}
	return id, err
}

func touch(tx *sql.Tx, tenant int64) error {
	_, err := tx.Exec("UPDATE tenant SET revision = revision + 1 WHERE id = ?", tenant)
	return err
}

type querier interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

func column[T any](q querier, query string, args ...any) ([]T, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		var v T
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
