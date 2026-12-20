package store

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// poolFixture is a store with a controllable clock and helpers for building
// tenants, pools, accounts and devices.
type poolFixture struct {
	t   *testing.T
	st  *Store
	now time.Time
	seq int
}

func newPoolFixture(t *testing.T) *poolFixture {
	f := &poolFixture{t: t, st: openTestStore(t), now: time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC)}
	f.st.SetClock(func() time.Time { return f.now })
	return f
}

func (f *poolFixture) unix(d time.Duration) int64 { return f.now.Add(d).Unix() }

func (f *poolFixture) account(label, dispatch string) string {
	f.t.Helper()
	id, _, _, err := f.st.UpsertAccount(AccountUpsertInput{
		Label: label, Email: label + "@example.com", ChatGPTAccountID: "cg-" + label, ChatGPTUserID: "u-" + label,
		PlanType: "plus", DispatchMode: dispatch, MaxShared: 5, ATExpiresAt: f.unix(6 * time.Hour),
		Bundle: vault.TokenBundle{AccessToken: "at-" + label, RefreshToken: "rt-" + label, ChatGPTAccountID: "cg-" + label},
		Actor:  "platform",
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *poolFixture) pool(name string, accountIDs ...string) string {
	f.t.Helper()
	id, err := f.st.CreatePool(name, "", accountIDs, "platform")
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *poolFixture) tenant(name string, pools ...TenantPoolInput) string {
	f.t.Helper()
	if pools == nil {
		pools = []TenantPoolInput{}
	}
	id, err := f.st.CreateTenant(TenantInput{
		Name: name, Username: name, Password: "password-123456", MaxDevices: 10, MaxSharedGrants: 10, MaxLeases: 5, Pools: pools,
	}, "platform")
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *poolFixture) setPools(tenantID, name string, pools ...TenantPoolInput) []string {
	f.t.Helper()
	if pools == nil {
		pools = []TenantPoolInput{}
	}
	devices, err := f.st.UpdateTenantWithSync(tenantID, TenantInput{
		Name: name, Status: "active", MaxDevices: 10, MaxSharedGrants: 10, MaxLeases: 5, Pools: pools,
	}, "platform")
	if err != nil {
		f.t.Fatal(err)
	}
	return devices
}

func (f *poolFixture) device(tenantID string) string {
	f.t.Helper()
	f.seq++
	code, _, err := f.st.CreateEnrollmentCode(tenantID, "", "platform")
	if err != nil {
		f.t.Fatal(err)
	}
	dev, _, err := f.st.RegisterDevice(code, fmt.Sprintf("Dev-%d", f.seq), "darwin", "arm64", "h", AppInfo{}, fmt.Sprintf("fp-pool-%d", f.seq))
	if err != nil {
		f.t.Fatal(err)
	}
	return dev.ID
}

func (f *poolFixture) grantRow(id string) (status string, endsAt int64, viaPool, follow bool) {
	f.t.Helper()
	if err := f.st.db.QueryRow(`SELECT status, ends_at, via_pool, follow_pool_expiry FROM grants WHERE id=?`, id).
		Scan(&status, &endsAt, &viaPool, &follow); err != nil {
		f.t.Fatal(err)
	}
	return
}

func (f *poolFixture) expire() (shares, returning, lost []Grant) {
	f.t.Helper()
	shares, returning, lost, err := f.st.ExpireGrants(0)
	if err != nil {
		f.t.Fatal(err)
	}
	return
}

func grantIDs(gs []Grant) []string {
	out := []string{}
	for _, g := range gs {
		out = append(out, g.ID)
	}
	return out
}

func findAccount(snap DashboardSnapshot, id string) *AccountSnapshot {
	for i := range snap.Accounts {
		if snap.Accounts[i].ID == id {
			return &snap.Accounts[i]
		}
	}
	return nil
}

func TestLegacyTenantExpiryMigratesToTenantPools(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "legacy-pools.db")
	rawDB, err := sql.Open("sqlite", dbPath+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	// Pre-v1.2 layout: tenant-level expiry, tenant_pools without expiry, grants without standby.
	legacyDDL := `
CREATE TABLE tenants (
    id TEXT PRIMARY KEY, name TEXT UNIQUE NOT NULL, key_hash TEXT UNIQUE NOT NULL,
    status TEXT NOT NULL DEFAULT 'active', plan_name TEXT NOT NULL DEFAULT 'Standard',
    max_devices INTEGER NOT NULL DEFAULT 10, max_shared_grants INTEGER NOT NULL DEFAULT 10, max_leases INTEGER NOT NULL DEFAULT 2,
    expires_at INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL
);
CREATE TABLE pools (id TEXT PRIMARY KEY, name TEXT UNIQUE NOT NULL, description TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL);
CREATE TABLE tenant_pools (
    tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    pool_id TEXT NOT NULL REFERENCES pools(id) ON DELETE CASCADE,
    PRIMARY KEY (tenant_id, pool_id)
);
CREATE TABLE accounts (
    id TEXT PRIMARY KEY, label TEXT NOT NULL, email TEXT NOT NULL DEFAULT '', chatgpt_account_id TEXT NOT NULL DEFAULT '',
    chatgpt_user_id TEXT NOT NULL DEFAULT '', org_id TEXT NOT NULL DEFAULT '', plan_type TEXT NOT NULL DEFAULT '',
    mode TEXT NOT NULL DEFAULT 'idle', refresh_owner TEXT NOT NULL DEFAULT 'server', generation INTEGER NOT NULL DEFAULT 1,
    proxy_url TEXT NOT NULL DEFAULT '', has_refresh_token INTEGER NOT NULL DEFAULT 0, max_shared INTEGER NOT NULL DEFAULT 5,
    at_expires_at INTEGER NOT NULL DEFAULT 0, last_refresh_at INTEGER NOT NULL DEFAULT 0, last_error TEXT NOT NULL DEFAULT '',
    quota_json TEXT NOT NULL DEFAULT '', quota_updated_at INTEGER NOT NULL DEFAULT 0, enc_tokens BLOB NOT NULL,
    created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL
);
CREATE TABLE pool_accounts (
    pool_id TEXT NOT NULL REFERENCES pools(id) ON DELETE CASCADE,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    PRIMARY KEY (pool_id, account_id)
);
CREATE TABLE devices (
    id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE, name TEXT NOT NULL,
    os TEXT NOT NULL DEFAULT '', arch TEXT NOT NULL DEFAULT '', hostname TEXT NOT NULL DEFAULT '',
    app_info_json TEXT NOT NULL DEFAULT '{}', cert_fingerprint TEXT UNIQUE, status TEXT NOT NULL DEFAULT 'active',
    last_seen_at INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL
);
CREATE TABLE grants (
    id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE, device_id TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK(kind IN ('share','lease')),
    status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','returning','revoked','expired')),
    starts_at INTEGER NOT NULL, ends_at INTEGER NOT NULL, last_ack_generation INTEGER NOT NULL DEFAULT 0,
    last_push_at INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL
);
`
	if _, err := rawDB.Exec(legacyDDL); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	limit := now + 7*86400
	v, _ := vault.New(make([]byte, 32))
	encA, _ := v.Encrypt("acc_in", vault.TokenBundle{AccessToken: "at-in", RefreshToken: "rt-in"})
	encB, _ := v.Encrypt("acc_out", vault.TokenBundle{AccessToken: "at-out", RefreshToken: "rt-out"})
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO tenants(id,name,key_hash,expires_at,created_at) VALUES('ten_limited','Limited','kh_1',?,?)`, []any{limit, now}},
		{`INSERT INTO tenants(id,name,key_hash,expires_at,created_at) VALUES('ten_forever','Forever','kh_2',0,?)`, []any{now}},
		{`INSERT INTO pools(id,name,created_at) VALUES('pool_a','A',?),('pool_b','B',?)`, []any{now, now}},
		{`INSERT INTO tenant_pools(tenant_id,pool_id) VALUES('ten_limited','pool_a'),('ten_limited','pool_b'),('ten_forever','pool_a')`, nil},
		{`INSERT INTO accounts(id,label,mode,has_refresh_token,enc_tokens,created_at,updated_at) VALUES('acc_in','In','shared',1,?,?,?)`, []any{encA, now, now}},
		{`INSERT INTO accounts(id,label,mode,has_refresh_token,enc_tokens,created_at,updated_at) VALUES('acc_out','Out','shared',1,?,?,?)`, []any{encB, now, now}},
		{`INSERT INTO pool_accounts(pool_id,account_id) VALUES('pool_a','acc_in')`, nil},
		{`INSERT INTO devices(id,tenant_id,name,cert_fingerprint,created_at) VALUES('dev_l','ten_limited','Mac','fp_l',?)`, []any{now}},
		{`INSERT INTO grants(id,tenant_id,account_id,device_id,kind,status,starts_at,ends_at,created_at) VALUES
			('grt_in','ten_limited','acc_in','dev_l','share','active',?,?,?),
			('grt_closed','ten_limited','acc_in','dev_l','share','expired',?,?,?)`, []any{now, now + 3600, now, now - 7200, now - 3600, now - 7200}},
	} {
		if _, err := rawDB.Exec(stmt.sql, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}
	rawDB.Close()

	st, err := Open(dbPath, v)
	if err != nil {
		t.Fatalf("legacy migration failed: %v", err)
	}
	poolExp := func(tenant, pool string) int64 {
		var exp int64
		if err := st.db.QueryRow(`SELECT expires_at FROM tenant_pools WHERE tenant_id=? AND pool_id=?`, tenant, pool).Scan(&exp); err != nil {
			t.Fatal(err)
		}
		return exp
	}
	if poolExp("ten_limited", "pool_a") != limit || poolExp("ten_limited", "pool_b") != limit || poolExp("ten_forever", "pool_a") != 0 {
		t.Fatalf("tenant expiry not moved onto pools: a=%d b=%d forever=%d", poolExp("ten_limited", "pool_a"), poolExp("ten_limited", "pool_b"), poolExp("ten_forever", "pool_a"))
	}
	var nonZero int
	if err := st.db.QueryRow(`SELECT count(*) FROM tenants WHERE expires_at <> 0`).Scan(&nonZero); err != nil || nonZero != 0 {
		t.Fatalf("tenants.expires_at must be cleared, got %d err=%v", nonZero, err)
	}
	var viaOpen, viaClosed bool
	if err := st.db.QueryRow(`SELECT via_pool FROM grants WHERE id='grt_in'`).Scan(&viaOpen); err != nil || !viaOpen {
		t.Fatalf("open pool grant must be marked via_pool, got %v err=%v", viaOpen, err)
	}
	if err := st.db.QueryRow(`SELECT via_pool FROM grants WHERE id='grt_closed'`).Scan(&viaClosed); err != nil || viaClosed {
		t.Fatalf("closed grant must stay untouched, got %v err=%v", viaClosed, err)
	}
	// The migrated DB supports standby grants and the new columns.
	g, _, err := st.CreateShareGrant("acc_out", "dev_l", "", 60, "platform")
	if err != nil || g.Status != GrantStatusStandby || g.ViaPool {
		t.Fatalf("cross-pool standby grant on migrated DB: %+v err=%v", g, err)
	}
	// Runs once: re-introducing a legacy tenant expiry is not migrated again.
	if _, err := st.db.Exec(`UPDATE tenants SET expires_at=? WHERE id='ten_forever'`, limit); err != nil {
		t.Fatal(err)
	}
	st.Close()
	st, err = Open(dbPath, v)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if exp := poolExp("ten_forever", "pool_a"); exp != 0 {
		t.Fatalf("migration must be idempotent, pool expiry became %d", exp)
	}
}

func TestTenantWithoutValidPoolsStillSignsInAndBindsDevices(t *testing.T) {
	f := newPoolFixture(t)
	acc := f.account("Lonely", GrantShare)
	expiredPool := f.pool("Expired", acc)
	bare := f.tenant("bare")
	lapsed := f.tenant("lapsed", TenantPoolInput{PoolID: expiredPool, ExpiresAt: f.unix(time.Hour)})
	f.now = f.now.Add(2 * time.Hour)

	for _, tc := range []struct{ name, id string }{{"bare", bare}, {"lapsed", lapsed}} {
		id, _, status, kv, _, err := f.st.LookupTenantByCredentials(tc.name, "password-123456")
		if err != nil || id != tc.id || status != "active" {
			t.Fatalf("%s: credentials: id=%s status=%s err=%v", tc.name, id, status, err)
		}
		if err := f.st.CreateTenantSession("sess-"+tc.name, tc.id, kv, time.Hour); err != nil {
			t.Fatalf("%s: portal login must work without valid pools: %v", tc.name, err)
		}
		if _, tid, _, err := f.st.LookupSession("sess-" + tc.name); err != nil || tid != tc.id {
			t.Fatalf("%s: session lookup: %s %v", tc.name, tid, err)
		}
		dev, _, _, err := f.st.LoginDevice(tc.name, "password-123456", "Mac-"+tc.name, "darwin", "arm64", "h", AppInfo{})
		if err != nil {
			t.Fatalf("%s: desktop login must work without valid pools: %v", tc.name, err)
		}
		devCode := f.device(tc.id)
		if ids, err := f.st.ListTenantAccountIDs(tc.id); err != nil || len(ids) != 0 {
			t.Fatalf("%s: expired pool accounts must not refresh quota: %v %v", tc.name, ids, err)
		}
		if _, _, err := f.st.CreateShareGrantTerm(acc, dev.ID, tc.id, GrantTerm{FollowPoolExpiry: true}, "tenant"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("%s: tenant must not assign accounts outside valid pools, got %v", tc.name, err)
		}
		snap, err := f.st.BuildSnapshot("tenant", tc.id, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(snap.Accounts) != 0 || len(snap.Pools) != 0 || len(snap.Tenants) != 1 || len(snap.Tenants[0].PoolIDs) != 0 {
			t.Fatalf("%s: expired pools must hide accounts: accounts=%d pools=%d tenant=%+v", tc.name, len(snap.Accounts), len(snap.Pools), snap.Tenants)
		}
		if len(snap.Devices) != 2 || snap.Tenants[0].ExpiresAt != "" {
			t.Fatalf("%s: devices must stay visible and tenant has no expiry: devices=%d expiresAt=%q (%s)", tc.name, len(snap.Devices), snap.Tenants[0].ExpiresAt, devCode)
		}
	}
	snap, err := f.st.BuildSnapshot("tenant", lapsed, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if pools := snap.Tenants[0].Pools; len(pools) != 1 || !pools[0].Expired || pools[0].PoolName != "Expired" || pools[0].ExpiresAt == "" {
		t.Fatalf("expired binding must stay listed as expired: %+v", pools)
	}
}

func TestPerPoolExpiryVisibilityAndWidestCoverage(t *testing.T) {
	f := newPoolFixture(t)
	acc1 := f.account("OnlyP1", GrantShare)
	acc2 := f.account("OnlyPermanent", GrantShare)
	acc3 := f.account("OnlyExpired", GrantShare)
	accPerm := f.account("P1AndPermanent", GrantShare)
	accWide := f.account("P1AndP4", GrantShare)
	p1 := f.pool("P1", acc1, accPerm, accWide)
	p2 := f.pool("Permanent", acc2, accPerm)
	p3 := f.pool("Gone", acc3)
	p4 := f.pool("P4", accWide)
	ten := f.tenant("multi",
		TenantPoolInput{PoolID: p1, ExpiresAt: f.unix(24 * time.Hour)},
		TenantPoolInput{PoolID: p2},
		TenantPoolInput{PoolID: p3, ExpiresAt: f.unix(time.Minute)},
		TenantPoolInput{PoolID: p4, ExpiresAt: f.unix(72 * time.Hour)},
	)
	dev := f.device(ten)
	f.now = f.now.Add(2 * time.Minute)

	cases := []struct {
		acc  string
		has  bool
		exp  int64
		name string
	}{
		{acc1, true, f.unix(24*time.Hour - 2*time.Minute), "single limited pool"},
		{acc2, true, 0, "permanent pool"},
		{acc3, false, 0, "expired pool"},
		{accPerm, true, 0, "permanent wins over limited"},
		{accWide, true, f.unix(72*time.Hour - 2*time.Minute), "widest limited pool"},
	}
	tx, err := f.st.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		has, exp, err := effectivePoolExpiryTx(tx, ten, tc.acc, f.now.Unix())
		if err != nil || has != tc.has || exp != tc.exp {
			t.Fatalf("%s: got has=%v exp=%d err=%v, want has=%v exp=%d", tc.name, has, exp, err, tc.has, tc.exp)
		}
	}
	tx.Rollback()

	snap, err := f.st.BuildSnapshot("tenant", ten, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if findAccount(snap, acc3) != nil || len(snap.Accounts) != 4 {
		t.Fatalf("expired pool account must be hidden, accounts=%d", len(snap.Accounts))
	}
	for _, tc := range cases {
		a := findAccount(snap, tc.acc)
		if !tc.has {
			continue
		}
		if a == nil || a.ATExpiresAt != "" || a.AvailableUntil != FormatTime(tc.exp) {
			t.Fatalf("%s: tenant view account %+v, want availableUntil=%q and no AT clock", tc.name, a, FormatTime(tc.exp))
		}
		if slices.Contains(a.PoolIDs, p3) {
			t.Fatalf("%s: expired pool id leaked: %v", tc.name, a.PoolIDs)
		}
	}
	if ts := snap.Tenants[0]; len(ts.PoolIDs) != 3 || slices.Contains(ts.PoolIDs, p3) || len(ts.Pools) != 4 {
		t.Fatalf("tenant poolIds must list only valid pools, pools all bindings: %+v", ts)
	}
	platform, err := f.st.BuildSnapshot("platform", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if a := findAccount(platform, acc1); a == nil || a.ATExpiresAt == "" || a.AvailableUntil != "" {
		t.Fatalf("platform view keeps the AT clock: %+v", a)
	}
	if ids, _ := f.st.ListTenantAccountIDs(ten); len(ids) != 4 || slices.Contains(ids, acc3) {
		t.Fatalf("quota refresh scope must skip expired pools: %v", ids)
	}

	// Assignment rules.
	if _, _, err := f.st.CreateShareGrant(acc3, dev, ten, 60, "tenant"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expired pool account must not be assignable, got %v", err)
	}
	if _, _, err := f.st.ValidateGrantPreconditionsTerm(acc3, dev, GrantShare, ten, GrantTerm{FollowPoolExpiry: true}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("precondition must reject expired pool account, got %v", err)
	}
	follow, _, err := f.st.CreateShareGrantTerm(acc1, dev, ten, GrantTerm{FollowPoolExpiry: true}, "tenant")
	if err != nil || follow.EndsAt != cases[0].exp || !follow.ViaPool || !follow.FollowPoolExpiry {
		t.Fatalf("follow grant must end with its pool: %+v err=%v", follow, err)
	}
	capped, _, err := f.st.CreateShareGrant(accWide, dev, ten, 43200, "tenant")
	if err != nil || capped.EndsAt != cases[4].exp || capped.FollowPoolExpiry {
		t.Fatalf("custom duration must be capped by the widest pool: %+v err=%v", capped, err)
	}
	permanent, _, err := f.st.CreateShareGrantTerm(accPerm, dev, ten, GrantTerm{FollowPoolExpiry: true}, "tenant")
	if err != nil || permanent.EndsAt != 0 {
		t.Fatalf("follow grant on permanent pool must be permanent: %+v err=%v", permanent, err)
	}
	uncapped, _, err := f.st.CreateShareGrant(acc2, dev, ten, 60, "tenant")
	if err != nil || uncapped.EndsAt != f.unix(time.Hour) {
		t.Fatalf("permanent pool must not cap custom duration: %+v err=%v", uncapped, err)
	}
	if _, _, err := f.st.CreateShareGrantTerm(acc1, dev, ten, GrantTerm{}, "tenant"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("custom duration still requires minutes, got %v", err)
	}
	// Permanent grants sort after limited ones within the same status, and survive time.
	snap, _ = f.st.BuildSnapshot("tenant", ten, "", nil)
	if last := snap.Grants[len(snap.Grants)-1]; last.ID != permanent.ID || last.EndsAt != "" || !last.FollowPoolExpiry {
		t.Fatalf("permanent grant must sort last with empty endsAt: %+v", last)
	}
	f.now = f.now.Add(25 * time.Hour)
	shares, _, _ := f.expire()
	if got := grantIDs(shares); !slices.Contains(got, follow.ID) || slices.Contains(got, permanent.ID) || slices.Contains(got, capped.ID) {
		t.Fatalf("only the grant whose pool lapsed may expire: %v", got)
	}
	// An expired pool's accounts cannot be switched to by rotation either.
	if _, _, err := f.st.RotateShareGrant(capped.ID, acc1, ten, "tenant"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("rotation into a lapsed pool must be forbidden, got %v", err)
	}
}

func TestFollowPoolExpiryRenewShortenAndReclaim(t *testing.T) {
	f := newPoolFixture(t)
	share := f.account("ShareAcc", GrantShare)
	lease := f.account("LeaseAcc", GrantLease)
	pool := f.pool("Main", share, lease)
	day := 24 * time.Hour
	ten := f.tenant("renew", TenantPoolInput{PoolID: pool, ExpiresAt: f.unix(day)})
	devFollow, devCustom, devLease := f.device(ten), f.device(ten), f.device(ten)

	follow, _, err := f.st.CreateShareGrantTerm(share, devFollow, ten, GrantTerm{FollowPoolExpiry: true}, "tenant")
	if err != nil || follow.EndsAt != f.unix(day) {
		t.Fatalf("follow grant: %+v %v", follow, err)
	}
	custom, _, err := f.st.CreateShareGrant(share, devCustom, ten, 5*24*60, "tenant")
	if err != nil || custom.EndsAt != f.unix(day) {
		t.Fatalf("custom grant capped to pool: %+v %v", custom, err)
	}
	// Renew: follow grant extends, a capped custom grant stays put.
	devices := f.setPools(ten, "renew", TenantPoolInput{PoolID: pool, ExpiresAt: f.unix(10 * day)})
	if _, ends, _, _ := f.grantRow(follow.ID); ends != f.unix(10*day) || !slices.Contains(devices, devFollow) || slices.Contains(devices, devCustom) {
		t.Fatalf("renewal must extend follow grant: ends=%d devices=%v", ends, devices)
	}
	if _, ends, _, _ := f.grantRow(custom.ID); ends != f.unix(day) {
		t.Fatalf("renewal must not extend custom grant: %d", ends)
	}
	custom2, _, err := f.st.CreateShareGrant(share, devLease, ten, 5*24*60, "tenant")
	if err != nil || custom2.EndsAt != f.unix(5*day) {
		t.Fatalf("custom grant within pool: %+v %v", custom2, err)
	}
	// Shorten: both kinds are lowered.
	devices = f.setPools(ten, "renew", TenantPoolInput{PoolID: pool, ExpiresAt: f.unix(2 * day)})
	if _, ends, _, _ := f.grantRow(follow.ID); ends != f.unix(2*day) {
		t.Fatalf("shortening must lower follow grant: %d", ends)
	}
	if _, ends, _, _ := f.grantRow(custom2.ID); ends != f.unix(2*day) || !slices.Contains(devices, devLease) {
		t.Fatalf("shortening must lower custom grant: ends=%d devices=%v", ends, devices)
	}
	// Permanent: follow grant becomes permanent, custom grants keep their end.
	f.setPools(ten, "renew", TenantPoolInput{PoolID: pool})
	if _, ends, _, _ := f.grantRow(follow.ID); ends != 0 {
		t.Fatalf("permanent pool must make follow grant permanent: %d", ends)
	}
	if _, ends, _, _ := f.grantRow(custom2.ID); ends != f.unix(2*day) {
		t.Fatalf("permanent pool must not extend custom grant: %d", ends)
	}
	if g, valid, err := f.st.CheckActiveGrantValid(devFollow); err != nil || !valid || g.EndsAt != 0 {
		t.Fatalf("permanent grant must be valid: %+v %v %v", g, valid, err)
	}
	f.now = f.now.Add(365 * day)
	if shares, _, _ := f.expire(); slices.Contains(grantIDs(shares), follow.ID) {
		t.Fatal("permanent grant must never expire by time")
	}
	for _, id := range []string{custom.ID, custom2.ID} {
		if status, _, _, _ := f.grantRow(id); status != GrantStatusExpired {
			t.Fatalf("custom grant %s must expire by time, got %s", id, status)
		}
	}

	// Natural pool expiry reclaims a follow grant.
	f.setPools(ten, "renew", TenantPoolInput{PoolID: pool, ExpiresAt: f.unix(time.Hour)})
	f.now = f.now.Add(2 * time.Hour)
	if open, _ := f.st.ListOpenGrantsForDevice(devFollow); len(open) != 0 {
		t.Fatalf("lapsed share must disappear from device grant list before reclaim: %+v", open)
	}
	if shares, _, _ := f.expire(); !slices.Contains(grantIDs(shares), follow.ID) {
		t.Fatalf("pool expiry must reclaim follow grant: %v", grantIDs(shares))
	}

	// Mode B follow lease on a permanent pool goes through two-phase return once unbound.
	f.setPools(ten, "renew", TenantPoolInput{PoolID: pool})
	acc, err := f.st.GetAccount(lease)
	if err != nil {
		t.Fatal(err)
	}
	fresh := vault.TokenBundle{AccessToken: "at-lease-2", RefreshToken: "rt-lease-2", ChatGPTAccountID: "cg-LeaseAcc"}
	lg, _, err := f.st.CreateLeaseGrantTerm(lease, devLease, ten, GrantTerm{FollowPoolExpiry: true}, acc.Generation, fresh, f.unix(time.Hour), "tenant")
	if err != nil || lg.EndsAt != 0 || !lg.ViaPool || !lg.FollowPoolExpiry {
		t.Fatalf("follow lease: %+v %v", lg, err)
	}
	if err := f.st.RecordGrantPush(lg.ID); err != nil {
		t.Fatal(err)
	}
	f.setPools(ten, "renew")
	_, returning, _ := f.expire()
	if !slices.Contains(grantIDs(returning), lg.ID) {
		t.Fatalf("unbinding the pool must start lease return: %v", grantIDs(returning))
	}
	final := vault.TokenBundle{AccessToken: "at-lease-3", RefreshToken: "rt-lease-3", ChatGPTAccountID: "cg-LeaseAcc"}
	gen, err := f.st.StageLeaseReturnUpload(lg.ID, lease, devLease, acc.Generation+2, final, "cg-LeaseAcc", "u-LeaseAcc", f.unix(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.ConfirmLeaseReturnWipe(lg.ID, lease, devLease, gen, true); err != nil {
		t.Fatal(err)
	}
	if status, _, _, _ := f.grantRow(lg.ID); status != GrantStatusExpired {
		t.Fatalf("lease returned because its pool lapsed must be expired, got %s", status)
	}
}

func TestPoolMembershipChangesReclaimPoolGrants(t *testing.T) {
	f := newPoolFixture(t)
	a1 := f.account("M1", GrantShare)
	a2 := f.account("M2", GrantShare)
	a3 := f.account("M3", GrantShare)
	outside := f.account("Outside", GrantShare)
	pool := f.pool("Members", a1, a2, a3)
	doomed := f.pool("Doomed", a3)
	ten := f.tenant("members", TenantPoolInput{PoolID: pool}, TenantPoolInput{PoolID: doomed, ExpiresAt: f.unix(48 * time.Hour)})
	dev := f.device(ten)

	g1, _, err := f.st.CreateShareGrantTerm(a1, dev, ten, GrantTerm{FollowPoolExpiry: true}, "tenant")
	if err != nil {
		t.Fatal(err)
	}
	g2, _, err := f.st.CreateShareGrant(a2, dev, ten, 60, "tenant")
	if err != nil {
		t.Fatal(err)
	}
	g3, _, err := f.st.CreateShareGrantTerm(a3, dev, ten, GrantTerm{FollowPoolExpiry: true}, "tenant")
	if err != nil || g3.EndsAt != 0 {
		t.Fatalf("g3: %+v %v", g3, err)
	}
	// Platform admin: in-pool grants are pool bound, cross-pool grants are not.
	gIn, _, err := f.st.CreateShareGrant(a1, f.device(ten), "", 60, "platform")
	if err != nil || !gIn.ViaPool {
		t.Fatalf("platform grant on a pool account must be pool bound: %+v %v", gIn, err)
	}
	devCross := f.device(ten)
	gCross, _, err := f.st.CreateShareGrant(outside, devCross, "", 60, "platform")
	if err != nil || gCross.ViaPool {
		t.Fatalf("platform cross-pool grant must not be pool bound: %+v %v", gCross, err)
	}
	if _, _, err := f.st.CreateShareGrantTerm(outside, f.device(ten), "", GrantTerm{FollowPoolExpiry: true}, "platform"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("cross-pool follow grant must be invalid, got %v", err)
	}

	// Removing a1 from the pool (pool edit) reclaims g1 and gIn.
	if _, err := f.st.UpdatePoolWithSync(pool, "Members", "", []string{a2, a3}, "platform"); err != nil {
		t.Fatal(err)
	}
	shares, _, _ := f.expire()
	if got := grantIDs(shares); !slices.Contains(got, g1.ID) || !slices.Contains(got, gIn.ID) || len(got) != 2 {
		t.Fatalf("removing the account from the pool must reclaim only its pool grants: %v", got)
	}
	// Removing the pool from the account (account edit) reclaims g2.
	if _, err := f.st.UpdateAccountMetaWithSync(a2, "M2", "", "", 0, []string{}, "platform"); err != nil {
		t.Fatal(err)
	}
	if shares, _, _ := f.expire(); !slices.Equal(grantIDs(shares), []string{g2.ID}) {
		t.Fatalf("account pool removal must reclaim g2: %v", grantIDs(shares))
	}
	// Deleting the permanent pool narrows g3 to the remaining limited pool.
	devices, err := f.st.DeletePoolWithSync(pool, "platform")
	if err != nil {
		t.Fatal(err)
	}
	if _, ends, _, _ := f.grantRow(g3.ID); ends != f.unix(48*time.Hour) || !slices.Contains(devices, dev) {
		t.Fatalf("deleting a covering pool must lower the follow grant: ends=%d devices=%v", ends, devices)
	}
	if shares, _, _ := f.expire(); len(shares) != 0 {
		t.Fatalf("g3 is still covered: %v", grantIDs(shares))
	}
	if _, err := f.st.DeletePoolWithSync(doomed, "platform"); err != nil {
		t.Fatal(err)
	}
	if shares, _, _ := f.expire(); !slices.Equal(grantIDs(shares), []string{g3.ID}) {
		t.Fatalf("deleting the last covering pool must reclaim g3: %v", grantIDs(shares))
	}
	// The explicit cross-pool grant is never reclaimed by pool changes.
	f.setPools(ten, "members")
	f.expire()
	if status, _, via, _ := f.grantRow(gCross.ID); status != GrantStatusActive || via {
		t.Fatalf("cross-pool grant must survive pool changes: %s via=%v", status, via)
	}
	if _, valid, err := f.st.CheckActiveGrantValid(devCross); err != nil || !valid {
		t.Fatalf("cross-pool grant must stay deliverable: %v %v", valid, err)
	}
}

func TestRotationInheritsPoolBinding(t *testing.T) {
	f := newPoolFixture(t)
	from := f.account("From", GrantShare)
	to := f.account("To", GrantShare)
	limited := f.pool("Limited", from, to)
	forever := f.pool("Forever", to)
	ten := f.tenant("rotate", TenantPoolInput{PoolID: limited, ExpiresAt: f.unix(24 * time.Hour)}, TenantPoolInput{PoolID: forever})
	dev := f.device(ten)

	follow, _, err := f.st.CreateShareGrantTerm(from, dev, ten, GrantTerm{FollowPoolExpiry: true}, "tenant")
	if err != nil || follow.EndsAt != f.unix(24*time.Hour) {
		t.Fatalf("follow: %+v %v", follow, err)
	}
	rotated, _, err := f.st.RotateShareGrant(follow.ID, "", ten, "tenant")
	if err != nil || rotated.AccountID != to {
		t.Fatalf("rotate: %+v %v", rotated, err)
	}
	if _, ends, via, fol := f.grantRow(rotated.ID); ends != 0 || !via || !fol {
		t.Fatalf("rotated follow grant must align with target's permanent coverage: ends=%d via=%v follow=%v", ends, via, fol)
	}
	if _, _, err := f.st.ReleaseGrant(rotated.ID, ten, false, "tenant"); err != nil {
		t.Fatal(err)
	}
	custom, _, err := f.st.CreateShareGrant(from, dev, ten, 120, "tenant")
	if err != nil {
		t.Fatal(err)
	}
	rotated, _, err = f.st.RotateShareGrant(custom.ID, to, ten, "tenant")
	if err != nil {
		t.Fatal(err)
	}
	if _, ends, via, fol := f.grantRow(rotated.ID); ends != custom.EndsAt || !via || fol {
		t.Fatalf("rotated custom grant must keep its end: ends=%d want=%d via=%v follow=%v", ends, custom.EndsAt, via, fol)
	}
	// Once the original pool lapses, the old grant can no longer be rotated.
	if _, _, err := f.st.ReleaseGrant(rotated.ID, ten, false, "tenant"); err != nil {
		t.Fatal(err)
	}
	stale, _, err := f.st.CreateShareGrantTerm(from, dev, ten, GrantTerm{FollowPoolExpiry: true}, "tenant")
	if err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(25 * time.Hour)
	if _, _, err := f.st.RotateShareGrant(stale.ID, to, ten, "tenant"); !errors.Is(err, ErrConflict) {
		t.Fatalf("lapsed grant must not rotate, got %v", err)
	}
	if _, _, err := f.st.SwitchActiveGrant(dev, stale.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("lapsed grant must not be switched to, got %v", err)
	}
}
