package egressstore

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"io"
	"net/netip"
	"time"
)

// QuotaWindow is how long an address that was looked up can be looked up again
// without counting against the quota.
const QuotaWindow = 30 * 24 * time.Hour

const maxRaw = 256 << 10

// Lookup is one answer about an address. A nil pointer or an empty string
// means that the answer did not say.
type Lookup struct {
	ID       int64
	Addr     netip.Addr
	At       time.Time
	Source   string
	Score    *int
	Grade    string
	Type     string
	Nature   string
	AI       *int
	ISO      string
	City     string
	Flags    LookupFlags
	Reports  *int64
	Level    string
	ASN      *int64
	Operator string
	// DataAt is when the service last examined the address.
	DataAt time.Time
	// Raw is the whole answer. It is only set where it is asked for.
	Raw []byte
}

type LookupFlags struct {
	VPN, Proxy, ResidentialProxy, Tor, Relay, Hosting, Abuser, Mobile, Anycast *bool
}

// SaveLookup keeps an answer.
func (s *Store) SaveLookup(ctx context.Context, l Lookup) error {
	if !l.Addr.IsValid() || len(l.Raw) == 0 || len(l.Raw) > maxRaw {
		return ErrInvalid
	}
	var packed bytes.Buffer
	z := zlib.NewWriter(&packed)
	if _, err := z.Write(l.Raw); err != nil {
		return err
	}
	if err := z.Close(); err != nil {
		return err
	}
	hash := sha256.Sum256(l.Raw)
	return s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT INTO ip_raw(hash, data) VALUES(?, ?) ON CONFLICT(hash) DO NOTHING", hash[:], packed.Bytes()); err != nil {
			return err
		}
		var raw int64
		if err := tx.QueryRow("SELECT id FROM ip_raw WHERE hash = ?", hash[:]).Scan(&raw); err != nil {
			return err
		}
		data := int64(0)
		if !l.DataAt.IsZero() {
			data = l.DataAt.UnixMilli()
		}
		f := l.Flags
		_, err := tx.Exec(`INSERT INTO ip_lookup(ip, at, source, score, grade, ip_type, nature, ai_score, iso, city,
			vpn, proxy, residential_proxy, tor, relay, hosting, abuser, mobile, anycast, abuse_reports, level, asn, organization, data_at, raw)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			l.Addr.AsSlice(), l.At.UnixMilli(), l.Source, l.Score, l.Grade, l.Type, l.Nature, l.AI, l.ISO, l.City,
			f.VPN, f.Proxy, f.ResidentialProxy, f.Tor, f.Relay, f.Hosting, f.Abuser, f.Mobile, f.Anycast, l.Reports, l.Level, l.ASN, l.Operator, data, raw)
		return err
	})
}

const lookupColumns = `l.id, l.ip, l.at, l.source, l.score, l.grade, l.ip_type, l.nature, l.ai_score, l.iso, l.city,
	l.vpn, l.proxy, l.residential_proxy, l.tor, l.relay, l.hosting, l.abuser, l.mobile, l.anycast, l.abuse_reports, l.level, l.asn, l.organization, l.data_at`

func scanLookup(rows *sql.Rows, more ...any) (Lookup, error) {
	var l Lookup
	var ip []byte
	var at, data int64
	f := &l.Flags
	err := rows.Scan(append([]any{&l.ID, &ip, &at, &l.Source, &l.Score, &l.Grade, &l.Type, &l.Nature, &l.AI, &l.ISO, &l.City,
		&f.VPN, &f.Proxy, &f.ResidentialProxy, &f.Tor, &f.Relay, &f.Hosting, &f.Abuser, &f.Mobile, &f.Anycast, &l.Reports, &l.Level, &l.ASN, &l.Operator, &data}, more...)...)
	l.Addr, _ = netip.AddrFromSlice(ip)
	l.At, l.DataAt = millis(at), millis(data)
	return l, err
}

// LatestLookups returns the latest answer for each of the addresses that has one.
func (s *Store) LatestLookups(ctx context.Context, addrs []netip.Addr) (map[netip.Addr]Lookup, error) {
	out := make(map[netip.Addr]Lookup, len(addrs))
	keep := s.Now().Add(-Retention).UnixMilli()
	for _, addr := range addrs {
		if _, ok := out[addr]; ok {
			continue
		}
		found, err := s.lookups(ctx, "SELECT "+lookupColumns+" FROM ip_lookup l WHERE l.ip = ? AND l.at >= ? ORDER BY l.at DESC, l.id DESC LIMIT 1", addr.AsSlice(), keep)
		if err != nil {
			return nil, err
		}
		if len(found) == 1 {
			out[addr] = found[0]
		}
	}
	return out, nil
}

// Lookups returns the answers for one address, the latest first.
func (s *Store) Lookups(ctx context.Context, addr netip.Addr, limit int) ([]Lookup, error) {
	return s.lookups(ctx, "SELECT "+lookupColumns+" FROM ip_lookup l WHERE l.ip = ? AND l.at >= ? ORDER BY l.at DESC, l.id DESC LIMIT ?",
		addr.AsSlice(), s.Now().Add(-Retention).UnixMilli(), limit)
}

func (s *Store) lookups(ctx context.Context, query string, args ...any) ([]Lookup, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Lookup
	for rows.Next() {
		l, err := scanLookup(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// LookupsAt returns for each record of the history what was known about its
// address when it ended.
func (s *Store) LookupsAt(ctx context.Context, records []int64) (map[int64]Lookup, error) {
	out := make(map[int64]Lookup, len(records))
	for _, id := range records {
		found, err := s.lookups(ctx, "SELECT "+lookupColumns+` FROM span s JOIN ip_lookup l ON l.id = COALESCE(
			(SELECT x.id FROM ip_lookup x WHERE x.ip = s.ip AND x.at <= s.end_at ORDER BY x.at DESC, x.id DESC LIMIT 1),
			(SELECT x.id FROM ip_lookup x WHERE x.ip = s.ip ORDER BY x.at, x.id LIMIT 1)) WHERE s.id = ?`, id)
		if err != nil {
			return nil, err
		}
		if len(found) == 1 {
			out[id] = found[0]
		}
	}
	return out, nil
}

// LookupRaw returns the whole answer of one lookup.
func (s *Store) LookupRaw(ctx context.Context, id int64) ([]byte, error) {
	var packed []byte
	err := s.db.QueryRowContext(ctx, "SELECT r.data FROM ip_lookup l JOIN ip_raw r ON r.id = l.raw WHERE l.id = ? AND l.at >= ?", id, s.Now().Add(-Retention).UnixMilli()).Scan(&packed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrInvalid
	}
	if err != nil {
		return nil, err
	}
	z, err := zlib.NewReader(bytes.NewReader(packed))
	if err != nil {
		return nil, err
	}
	defer z.Close()
	return io.ReadAll(io.LimitReader(z, maxRaw+1))
}

// Charge notes that addr is about to count against the quota, unless it already
// does. It reports false, and notes nothing, if limit addresses count by now.
func (s *Store) Charge(ctx context.Context, addr netip.Addr, limit int) (bool, error) {
	ok := false
	err := s.write(ctx, func(tx *sql.Tx) error {
		now := s.Now()
		since := now.Add(-QuotaWindow).UnixMilli()
		var used int
		var counted bool
		if err := tx.QueryRow("SELECT count(*), COALESCE(max(ip = ?), 0) FROM ip_quota WHERE at > ?", addr.AsSlice(), since).Scan(&used, &counted); err != nil {
			return err
		}
		if ok = counted || used < limit; !ok || counted {
			return nil
		}
		_, err := tx.Exec("INSERT INTO ip_quota(ip, at) VALUES(?, ?) ON CONFLICT(ip) DO UPDATE SET at = excluded.at", addr.AsSlice(), now.UnixMilli())
		return err
	})
	return ok && err == nil, err
}

// Charged returns the addresses that count against the quota.
func (s *Store) Charged(ctx context.Context) (map[netip.Addr]bool, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT ip FROM ip_quota WHERE at > ?", s.Now().Add(-QuotaWindow).UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[netip.Addr]bool{}
	for rows.Next() {
		var ip []byte
		if err := rows.Scan(&ip); err != nil {
			return nil, err
		}
		addr, _ := netip.AddrFromSlice(ip)
		out[addr] = true
	}
	return out, rows.Err()
}

// expireLookups removes answers that are too old, or about an address that no
// record has any more, and then what only they needed.
func (s *Store) expireLookups(ctx context.Context) error {
	now := s.Now()
	steps := []func(context.Context) (int64, error){
		s.exec("DELETE FROM ip_lookup WHERE id IN (SELECT id FROM ip_lookup WHERE at < ? ORDER BY at LIMIT ?)", now.Add(-Retention).UnixMilli(), maintainBatch),
		s.exec("DELETE FROM ip_lookup WHERE id IN (SELECT l.id FROM ip_lookup l WHERE NOT EXISTS (SELECT 1 FROM span s WHERE s.ip = l.ip) LIMIT ?)", maintainBatch),
		s.exec("DELETE FROM ip_raw WHERE id IN (SELECT r.id FROM ip_raw r WHERE NOT EXISTS (SELECT 1 FROM ip_lookup l WHERE l.raw = r.id) LIMIT ?)", maintainBatch),
		s.exec("DELETE FROM ip_quota WHERE ip IN (SELECT ip FROM ip_quota WHERE at <= ? LIMIT ?)", now.Add(-QuotaWindow).UnixMilli(), maintainBatch),
	}
	for _, step := range steps {
		if err := s.batches(ctx, step); err != nil {
			return err
		}
	}
	return nil
}
