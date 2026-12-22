package egressstore

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"net/netip"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/egress"
	"github.com/ninjaz0/oliver-helper-accts/internal/geoip"
)

const (
	// MaxDevices bounds one call of Current.
	MaxDevices = 200
	// MaxPage bounds one page of history.
	MaxPage = 100
	// maxCount bounds the work spent on counting.
	maxCount = 1000
)

// State is what can be said about a family right now.
type State string

const (
	StateSeen    State = "seen"    // the latest round brought an address
	StateWaiting State = "waiting" // a round is in progress, this family has not reported yet
	StateUnknown State = "unknown" // rounds are missing
	StateStopped State = "stopped" // no session, nothing is expected
)

type FamilyNow struct {
	State State
	// Record is the open record in the history, 0 if there is none.
	Record int64
	// Addr, Place, First and Last are set for StateSeen only. First and Since
	// are zero if that was before the retention window.
	Addr        netip.Addr
	Place       geoip.Place
	First, Last time.Time
	// Since is when the open gap began.
	Since time.Time
}

type DeviceNow struct {
	TenantID string
	Family   map[egress.Family]FamilyNow
}

// Current returns the present state of the given devices. Expired values are
// hidden by comparing times here, so a late sweep cannot show an old address.
// Devices that never reported are missing from the result.
func (s *Store) Current(ctx context.Context, deviceIDs []string) (map[string]DeviceNow, error) {
	if len(deviceIDs) > MaxDevices {
		return nil, ErrInvalid
	}
	out := make(map[string]DeviceNow, len(deviceIDs))
	if len(deviceIDs) == 0 {
		return out, nil
	}
	args := make([]any, len(deviceIDs))
	for i, id := range deviceIDs {
		args[i] = id
	}
	rows, err := s.db.QueryContext(ctx, `SELECT d.device_id, t.tenant_id, d.last_round, h.family, h.live, h.seen_round, h.due_at,
		COALESCE(h.miss_at, 0), h.span, COALESCE(s.kind, ''), s.ip, COALESCE(s.start_at, 0), COALESCE(s.end_at, 0), COALESCE(s.clipped, 0),
		COALESCE(s.country, ''), COALESCE(s.region, ''), COALESCE(s.city, ''), COALESCE(s.geo_version, '')
		FROM device d JOIN tenant t ON t.id = d.tenant AND t.erasing = 0 JOIN head h ON h.device = d.id
		LEFT JOIN span s ON s.id = h.span WHERE d.device_id IN (?`+strings.Repeat(", ?", len(args)-1)+")", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := s.Now().UnixMilli()
	// begun is empty if the time has expired and must not be shown.
	begun := func(at int64) time.Time {
		if at < now-Retention.Milliseconds() {
			return time.Time{}
		}
		return millis(at)
	}
	for rows.Next() {
		var id, tenant, kind string
		var family egress.Family
		var live, clipped bool
		var last, seen, due, miss, record, start, end int64
		var ip []byte
		var p geoip.Place
		if err := rows.Scan(&id, &tenant, &last, &family, &live, &seen, &due, &miss, &record, &kind, &ip, &start, &end, &clipped,
			&p.Country, &p.Region, &p.City, &p.Version); err != nil {
			return nil, err
		}
		d, ok := out[id]
		if !ok {
			d = DeviceNow{TenantID: tenant, Family: map[egress.Family]FamilyNow{}}
			out[id] = d
		}
		if clipped {
			start = 0
		}
		var f FamilyNow
		switch {
		case !live:
			f.State = StateStopped
		case kind == "gap":
			f.State, f.Since = StateUnknown, begun(start)
		case now >= miss:
			f.State, f.Since = StateUnknown, begun(due)
		case kind == "" || seen < last:
			f.State = StateWaiting
		default:
			f = FamilyNow{State: StateSeen, Place: p, First: begun(start), Last: millis(end)}
			f.Addr, _ = netip.AddrFromSlice(ip)
		}
		f.Record = record
		d.Family[family] = f
	}
	return out, rows.Err()
}

// Revision changes whenever a record of the user is added, closed or removed.
// It is 0 without any record.
func (s *Store) Revision(ctx context.Context, tenantID string) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, "SELECT revision FROM tenant WHERE tenant_id = ? AND erasing = 0", tenantID).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return n, err
}

// KnownDevice is a device that has records, running or not.
type KnownDevice struct {
	ID, Name, OS string
	Running      bool
}

// Devices lists the devices of a user that report or still have records.
func (s *Store) Devices(ctx context.Context, tenantID string) ([]KnownDevice, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT d.device_id, d.name, d.os, d.session_id <> '' FROM device d
		JOIN tenant t ON t.id = d.tenant AND t.erasing = 0 WHERE t.tenant_id = ? AND (d.session_id <> ''
			OR EXISTS (SELECT 1 FROM span s WHERE s.device = d.id AND (s.open = 1 OR s.end_at >= ?)))
		ORDER BY d.id DESC LIMIT 1000`, tenantID, s.Now().Add(-Retention).UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []KnownDevice
	for rows.Next() {
		var d KnownDevice
		if err := rows.Scan(&d.ID, &d.Name, &d.OS, &d.Running); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// Query selects the history of one user.
type Query struct {
	TenantID string
	DeviceID string        // empty = all devices of the user
	Family   egress.Family // 0 = both
	Days     int           // 1 to 180, counted back from the first page
	Limit    int
	Cursor   string // Page.Next of the page before
}

// Record is one address segment or gap, cut to the queried window.
type Record struct {
	ID                   int64
	DeviceID, DeviceName string
	Family               egress.Family
	Gap, Open            bool
	Event                Event
	// Start is the first observation, or the window start if StartedBefore.
	Start         time.Time
	StartedBefore bool
	// End is the last observation, or when the gap ended. Zero for an open gap.
	End   time.Time
	Addr  netip.Addr
	Place geoip.Place
	// Before is the address segment before this one, if it is visible.
	Before *Earlier
}

type Earlier struct {
	Addr  netip.Addr
	Place geoip.Place
	Last  time.Time
}

type Page struct {
	Records []Record
	Next    string
	// Total counts the records of the whole window, up to a limit.
	Total      int
	TotalMore  bool
	Revision   int64
	From, AsOf time.Time
}

// cursor repeats the query it belongs to, so it cannot be used for another
// user, device or range. It extends no access: the retention limit and the
// ownership checks apply again on every page.
type cursor struct {
	Tenant string        `json:"t"`
	Device string        `json:"d,omitempty"`
	Family egress.Family `json:"f,omitempty"`
	Days   int           `json:"n"`
	AsOf   int64         `json:"a"`
	MaxID  int64         `json:"m,omitempty"`
	Start  int64         `json:"s"`
	ID     int64         `json:"i"`
}

func (c cursor) String() string {
	raw, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(raw)
}

// History returns records in descending order of start time and id.
func (s *Store) History(ctx context.Context, q Query) (Page, error) {
	if q.TenantID == "" || q.Days < 1 || time.Duration(q.Days)*24*time.Hour > Retention || q.Family != 0 && !q.Family.Valid() {
		return Page{}, ErrInvalid
	}
	q.Limit = min(max(q.Limit, 1), MaxPage)
	now := s.Now().UnixMilli()
	at := cursor{AsOf: now, Start: math.MaxInt64, ID: math.MaxInt64}
	if q.Cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(q.Cursor)
		if err != nil || json.Unmarshal(raw, &at) != nil || at.Tenant != q.TenantID || at.Device != q.DeviceID ||
			at.Family != q.Family || at.Days != q.Days || at.AsOf <= 0 || at.AsOf > now || at.MaxID <= 0 {
			return Page{}, ErrCursor
		}
	}
	// The window stays the same from page to page. What expires in the
	// meantime is hidden, so nothing older than keep is shown.
	from := at.AsOf - int64(q.Days)*24*time.Hour.Milliseconds()
	keep := max(from, now-Retention.Milliseconds())
	page := Page{From: millis(keep), AsOf: millis(at.AsOf)}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Page{}, err
	}
	defer tx.Rollback()
	var tenant, device int64
	var erasing bool
	err = tx.QueryRow("SELECT id, revision, erasing FROM tenant WHERE tenant_id = ?", q.TenantID).Scan(&tenant, &page.Revision, &erasing)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Page{}, err
	}
	if erasing {
		return Page{}, ErrErasing
	}
	if q.DeviceID != "" {
		var owner int64
		err = tx.QueryRow("SELECT id, tenant FROM device WHERE device_id = ?", q.DeviceID).Scan(&device, &owner)
		if err == nil && owner != tenant {
			return Page{}, ErrInvalid
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return page, nil // Nothing was ever reported.
	}
	if err != nil {
		return Page{}, err
	}

	if q.Cursor == "" {
		if err := tx.QueryRow("SELECT COALESCE(MAX(id), 0) FROM span WHERE tenant = ?", tenant).Scan(&at.MaxID); err != nil {
			return Page{}, err
		}
	}

	inside, across := q.parts(device)
	args := func(start, id int64, limit int) []any {
		return []any{sql.Named("tenant", tenant), sql.Named("device", device), sql.Named("family", q.Family),
			sql.Named("from", from), sql.Named("keep", keep), sql.Named("asOf", at.AsOf), sql.Named("maxID", at.MaxID),
			sql.Named("start", start), sql.Named("id", id), sql.Named("limit", limit)}
	}
	if err := tx.QueryRow("SELECT count(*) FROM (SELECT * FROM ("+inside+") UNION ALL SELECT * FROM ("+across+"))",
		args(math.MaxInt64, math.MaxInt64, maxCount+1)...).Scan(&page.Total); err != nil {
		return Page{}, err
	}
	if page.TotalMore = page.Total > maxCount; page.TotalMore {
		page.Total = maxCount
	}

	var devices, starts []int64
	read := func(part, order string, start, id int64) error {
		rows, err := tx.Query(`SELECT s.id, d.device_id, d.name, s.family, s.kind = 'gap', s.open, s.event, s.start_at, COALESCE(s.end_at, 0),
			s.ip, s.country, s.region, s.city, s.geo_version, s.device FROM (`+part+`) p JOIN span s ON s.id = p.id JOIN device d ON d.id = s.device ORDER BY `+order,
			args(start, id, q.Limit+1-len(page.Records))...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r Record
			var began, ended, device int64
			var ip []byte
			if err := rows.Scan(&r.ID, &r.DeviceID, &r.DeviceName, &r.Family, &r.Gap, &r.Open, &r.Event, &began, &ended,
				&ip, &r.Place.Country, &r.Place.Region, &r.Place.City, &r.Place.Version, &device); err != nil {
				return err
			}
			r.Addr, _ = netip.AddrFromSlice(ip)
			r.Start, r.End = millis(began), millis(ended)
			if start == cut || began < keep {
				r.Start, r.StartedBefore = millis(keep), true
			}
			if start == cut {
				began = cut
			}
			page.Records, devices, starts = append(page.Records, r), append(devices, device), append(starts, began)
		}
		return rows.Err()
	}
	if at.Start != cut {
		if err := read(inside, byStart, at.Start, at.ID); err != nil {
			return Page{}, err
		}
		at.ID = math.MaxInt64
	}
	if len(page.Records) <= q.Limit {
		if err := read(across, byID, cut, at.ID); err != nil {
			return Page{}, err
		}
	}
	if len(page.Records) > q.Limit {
		page.Records = page.Records[:q.Limit]
		last := page.Records[q.Limit-1]
		page.Next = cursor{Tenant: q.TenantID, Device: q.DeviceID, Family: q.Family, Days: q.Days, AsOf: at.AsOf, MaxID: at.MaxID, Start: starts[q.Limit-1], ID: last.ID}.String()
	}
	for i := range page.Records {
		r := &page.Records[i]
		if r.StartedBefore {
			continue
		}
		var b Earlier
		var ip []byte
		var last int64
		err := tx.QueryRow(`SELECT ip, end_at, country, region, city, geo_version FROM span
			WHERE device = ? AND family = ? AND kind = 'address' AND (start_at, id) < (?, ?)
			ORDER BY start_at DESC, id DESC LIMIT 1`, devices[i], r.Family, starts[i], r.ID).
			Scan(&ip, &last, &b.Place.Country, &b.Place.Region, &b.Place.City, &b.Place.Version)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return Page{}, err
		}
		// The earlier address follows the same window as the records.
		if last >= keep {
			b.Addr, _ = netip.AddrFromSlice(ip)
			b.Last = millis(last)
			r.Before = &b
		}
	}
	return page, nil
}

// cut replaces the start time in a cursor that points at a record which began
// before the window. Cleaning up moves the stored start of such a record, so
// they are ordered by id alone.
const cut = 0

const byStart, byID = "s.start_at DESC, s.id DESC", "s.id DESC"

// parts selects the ids of the records that begin inside the window, and of
// those that began before it and reach into it. A device and family has at
// most one of the latter: the one that a cleaning has cut meanwhile, which is
// then its earliest, or its latest record before the window. Looking these up
// directly keeps a short window cheap for a user with a long history.
//
// An address that was last seen exactly at the start is still visible. A gap
// that ended exactly then is not, because gaps are half open.
func (q Query) parts(device int64) (inside, across string) {
	const visible = ` AND (s.kind = 'address' AND s.end_at >= @keep OR s.kind = 'gap' AND (s.open = 1 OR s.end_at > @keep))`
	inside = `SELECT s.id FROM span s WHERE s.tenant = @tenant AND s.start_at >= @from AND s.start_at <= @asOf AND s.id <= @maxID AND s.clipped = 0 AND (s.start_at, s.id) < (@start, @id)` + visible
	across = `SELECT s.id FROM device d JOIN (SELECT 4 AS family UNION ALL SELECT 6) f JOIN span s ON s.id = COALESCE(
			(SELECT CASE WHEN x.clipped = 1 THEN x.id END FROM span x WHERE x.device = d.id AND x.family = f.family AND x.start_at >= @from AND x.start_at <= @asOf AND x.id <= @maxID
				ORDER BY x.start_at, x.id LIMIT 1),
			(SELECT x.id FROM span x WHERE x.device = d.id AND x.family = f.family AND x.start_at < @from AND x.id <= @maxID
				ORDER BY x.start_at DESC, x.id DESC LIMIT 1))
		WHERE d.tenant = @tenant AND s.id <= @maxID AND s.id < @id` + visible
	if device != 0 {
		inside += " AND s.device = @device"
		across += " AND d.id = @device"
	}
	if q.Family != 0 {
		inside += " AND s.family = @family"
		across += " AND f.family = @family"
	}
	return inside + " ORDER BY " + byStart + " LIMIT @limit", across + " ORDER BY " + byID + " LIMIT @limit"
}

func millis(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}
