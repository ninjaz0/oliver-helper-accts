package egressstore

import (
	"context"
	"errors"
	"net/netip"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/egress"
	"github.com/ninjaz0/oliver-helper-accts/internal/geoip"
)

// Stretch is a time in which every sample brought the same address.
type Stretch struct {
	Record     int64
	Addr       netip.Addr
	Start, End time.Time // the first and the last sample
	Changed    bool      // it follows another address without a gap
	Place      geoip.Place
}

// Watched is what a device reported lately over IPv4, the latest first.
type Watched struct {
	DeviceID, TenantID string
	Stretches          []Stretch
}

// Watch returns the addresses that devices reported since the given time. An
// empty deviceID means all of them.
func (s *Store) Watch(ctx context.Context, since time.Time, deviceID string) ([]Watched, error) {
	const from = `SELECT d.id AS dev, d.device_id, t.tenant_id, s.id, s.ip, s.start_at, s.end_at, s.event, s.country, s.region, s.city, s.geo_version
		FROM span s JOIN device d ON d.id = s.device JOIN tenant t ON t.id = d.tenant AND t.erasing = 0
		WHERE s.family = 4 AND s.kind = 'address' AND s.end_at >= ?1 AND (?2 = '' OR d.device_id = ?2)`
	rows, err := s.db.QueryContext(ctx, `SELECT * FROM (`+from+` AND s.open = 1 UNION ALL `+from+` AND s.open = 0) ORDER BY dev, start_at DESC, id DESC`,
		since.UnixMilli(), deviceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Watched
	for rows.Next() {
		var dev, start, end int64
		var device, tenant, event string
		var ip []byte
		var st Stretch
		if err := rows.Scan(&dev, &device, &tenant, &st.Record, &ip, &start, &end, &event, &st.Place.Country, &st.Place.Region, &st.Place.City, &st.Place.Version); err != nil {
			return nil, err
		}
		st.Addr, _ = netip.AddrFromSlice(ip)
		st.Start, st.End, st.Changed = millis(start), millis(end), Event(event) == EventChange
		if len(out) == 0 || out[len(out)-1].DeviceID != device {
			out = append(out, Watched{DeviceID: device, TenantID: tenant})
		}
		w := &out[len(out)-1]
		w.Stretches = append(w.Stretches, st)
	}
	return out, rows.Err()
}

// Switches counts how often each device got another address since then, also
// after a gap.
func (s *Store) Switches(ctx context.Context, since time.Time) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT d.device_id, count(*) FROM (
			SELECT device, ip, lag(ip) OVER (PARTITION BY device ORDER BY start_at, id) AS before
			FROM span WHERE kind = 'address' AND family = 4 AND (open = 1 OR end_at >= ?)) x
		JOIN device d ON d.id = x.device WHERE x.before IS NOT NULL AND x.before <> x.ip GROUP BY d.device_id`, since.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// Use is a time in which a device had an address.
type Use struct {
	DeviceID, TenantID, DeviceName string
	Start, End                     time.Time
	Open                           bool
}

// UsersOf lists who had an address, the latest first.
func (s *Store) UsersOf(ctx context.Context, addr netip.Addr, limit int) ([]Use, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT d.device_id, t.tenant_id, d.name, s.start_at, s.end_at, s.open FROM span s
		JOIN device d ON d.id = s.device JOIN tenant t ON t.id = d.tenant AND t.erasing = 0
		WHERE s.ip = ? AND s.end_at >= ? ORDER BY s.end_at DESC, s.id DESC LIMIT ?`, addr.AsSlice(), s.Now().Add(-Retention).UnixMilli(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Use
	for rows.Next() {
		var u Use
		var start, end int64
		if err := rows.Scan(&u.DeviceID, &u.TenantID, &u.DeviceName, &start, &end, &u.Open); err != nil {
			return nil, err
		}
		u.Start, u.End = millis(start), millis(end)
		out = append(out, u)
	}
	return out, rows.Err()
}

// ParseAddr reads an address that an administrator asks about.
func ParseAddr(raw string) (netip.Addr, error) {
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		return netip.Addr{}, ErrInvalid
	}
	addr, _, ok := egress.Public(addr)
	if !ok {
		return netip.Addr{}, errors.Join(ErrInvalid, errors.New("not public"))
	}
	return addr, nil
}
