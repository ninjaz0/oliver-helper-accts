package usagestore

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

var baseNow = time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)

func keyCheckWith(secret string) KeyCheckFunc {
	return func(inst string, ver int) ([]byte, error) {
		h := hmac.New(sha256.New, []byte(secret))
		fmt.Fprintf(h, "check|%s|v%d", inst, ver)
		return h.Sum(nil), nil
	}
}

func fixedClock(t time.Time) func() time.Time { return func() time.Time { return t } }

func openAt(t *testing.T, path, inst, secret string, now time.Time) *Store {
	t.Helper()
	s, err := Open(path, inst, keyCheckWith(secret), Config{Now: fixedClock(now)})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s
}

func newStore(t *testing.T) *Store {
	t.Helper()
	s := openAt(t, filepath.Join(t.TempDir(), "data", "usage.db"), "inst-1", "secret-1", baseNow)
	t.Cleanup(func() { s.Close() })
	return s
}

func eidOf(name string) string {
	sum := sha256.Sum256([]byte(name))
	return hex.EncodeToString(sum[:])
}

func mkEvent(name, grant string, at time.Time, quality int, inp, out int64) usage.WireUsageEvent {
	return usage.WireUsageEvent{
		EID: eidOf(name), GrantID: grant, LoggedMs: at.UnixMilli(),
		Semantics: usage.SemanticsV1, Source: usage.SourceResponseRecord, Quality: quality, Model: "gpt-5",
		Tokens: usage.TokenCounts{Input: inp, CachedInput: inp / 5, CacheWriteInput: inp / 10, Output: out, ReasoningOutput: out / 5, ReportedTotal: inp + out},
	}
}

func defaultGrants() map[string]GrantAuth {
	return map[string]GrantAuth{"g1": {AccountID: "acct-1", StartsAt: baseNow.Add(-60 * 24 * time.Hour).Unix()}}
}

func ingest(t *testing.T, s *Store, tenant, device string, events ...usage.WireUsageEvent) usage.UsageBatchResponse {
	t.Helper()
	resp, err := s.IngestBatch(tenant, device, usage.UsageBatchRequest{KeyVersion: s.KeyVersion(), Events: events}, defaultGrants())
	if err != nil {
		t.Fatalf("IngestBatch: %v", err)
	}
	return resp
}

type hourlyRow struct {
	device string
	n      int64
	inp    int64
}

func hourlyRows(t *testing.T, s *Store, tenant string) map[string]hourlyRow {
	t.Helper()
	rows, err := s.db.Query("SELECT device_id, SUM(event_count), SUM(inp) FROM usage_hourly WHERE tenant_id = ? GROUP BY device_id", tenant)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]hourlyRow{}
	for rows.Next() {
		var r hourlyRow
		if err := rows.Scan(&r.device, &r.n, &r.inp); err != nil {
			t.Fatal(err)
		}
		out[r.device] = r
	}
	return out
}

func eventFlags(t *testing.T, s *Store, tenant, eid string) (deviceConflict, payloadConflict, xdev int) {
	t.Helper()
	b, _ := hex.DecodeString(eid)
	if err := s.db.QueryRow("SELECT device_conflict, payload_conflict, xdev_dup_count FROM usage_event WHERE tenant_id = ? AND eid = ?", tenant, b).
		Scan(&deviceConflict, &payloadConflict, &xdev); err != nil {
		t.Fatalf("event flags: %v", err)
	}
	return
}

func count(t *testing.T, s *Store, q string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := s.db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

func wideFilter() QueryFilter {
	return QueryFilter{FromMs: baseNow.Add(-80 * 24 * time.Hour).UnixMilli(), ToMs: baseNow.Add(24 * time.Hour).UnixMilli()}
}

func reasons(resp usage.UsageBatchResponse) map[string]string {
	m := map[string]string{}
	for _, r := range resp.Rejected {
		m[r.EID] = r.Reason
	}
	return m
}

// 1. Key check verification and rotation.
func TestKeyCheckRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	s := openAt(t, path, "inst-1", "secret-1", baseNow)
	if s.KeyVersion() != 1 || s.KeyEffectiveFromMs() != 0 || s.InstallationID() != "inst-1" {
		t.Fatalf("fresh: ver=%d eff=%d", s.KeyVersion(), s.KeyEffectiveFromMs())
	}
	var uv int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil || uv != 1 {
		t.Fatalf("user_version=%d err=%v", uv, err)
	}
	if err := s.Ping(); err != nil {
		t.Fatal(err)
	}
	s.Close()

	// Same key + installation: version kept.
	s = openAt(t, path, "inst-1", "secret-1", baseNow.Add(time.Hour))
	if s.KeyVersion() != 1 || s.KeyEffectiveFromMs() != 0 {
		t.Fatalf("reopen same key: ver=%d eff=%d", s.KeyVersion(), s.KeyEffectiveFromMs())
	}
	s.Close()

	// Master key rotated: version bumped, effective from now.
	rotateAt := baseNow.Add(-2 * time.Hour)
	s = openAt(t, path, "inst-1", "secret-2", rotateAt)
	if s.KeyVersion() != 2 || s.KeyEffectiveFromMs() != rotateAt.UnixMilli() {
		t.Fatalf("rotated: ver=%d eff=%d", s.KeyVersion(), s.KeyEffectiveFromMs())
	}
	s.SetNow(fixedClock(baseNow))
	stale, err := s.IngestBatch("t1", "dev-a", usage.UsageBatchRequest{KeyVersion: 1, Events: []usage.WireUsageEvent{
		mkEvent("e1", "g1", baseNow.Add(-time.Hour), 1, 100, 50)}}, defaultGrants())
	if err != nil || !stale.StaleKey || stale.KeyVersion != 2 {
		t.Fatalf("stale batch: %+v err=%v", stale, err)
	}
	raw, _ := json.Marshal(stale)
	if !strings.Contains(string(raw), `"accepted":[]`) || !strings.Contains(string(raw), `"rejected":[]`) || !strings.Contains(string(raw), `"duplicate":[]`) {
		t.Fatalf("stale response must serialize empty arrays: %s", raw)
	}
	if n := count(t, s, "SELECT COUNT(*) FROM usage_event"); n != 0 {
		t.Fatalf("stale batch wrote %d events", n)
	}

	pre := mkEvent("pre", "g1", rotateAt.Add(-time.Minute), 1, 100, 50)
	post := mkEvent("post", "g1", rotateAt.Add(time.Minute), 1, 100, 50)
	resp := ingest(t, s, "t1", "dev-a", pre, post)
	if reasons(resp)[pre.EID] != RejectBeforeKeyEffective || len(resp.Accepted) != 1 || resp.Accepted[0] != post.EID || resp.StaleKey {
		t.Fatalf("pre/post effective: %+v", resp)
	}
	var kv int
	if err := s.db.QueryRow("SELECT key_version FROM usage_event").Scan(&kv); err != nil || kv != 2 {
		t.Fatalf("stored key_version=%d err=%v", kv, err)
	}
	s.Close()

	// Reopen with the rotated key: stays at v2 and keeps its effective time.
	s = openAt(t, path, "inst-1", "secret-2", baseNow.Add(3*time.Hour))
	if s.KeyVersion() != 2 || s.KeyEffectiveFromMs() != rotateAt.UnixMilli() {
		t.Fatalf("reopen rotated: ver=%d eff=%d", s.KeyVersion(), s.KeyEffectiveFromMs())
	}
	s.Close()

	// Cross-server restore (different installation id) bumps again.
	restoreAt := baseNow.Add(4 * time.Hour)
	s = openAt(t, path, "inst-other", "secret-2", restoreAt)
	defer s.Close()
	if s.KeyVersion() != 3 || s.KeyEffectiveFromMs() != restoreAt.UnixMilli() || s.InstallationID() != "inst-other" {
		t.Fatalf("restore: ver=%d eff=%d", s.KeyVersion(), s.KeyEffectiveFromMs())
	}
	var storedInst []byte
	if err := s.db.QueryRow("SELECT v FROM meta WHERE k = 'installation_id'").Scan(&storedInst); err != nil || string(storedInst) != "inst-other" {
		t.Fatalf("meta installation_id=%q err=%v", storedInst, err)
	}
}

func TestOpenValidation(t *testing.T) {
	if _, err := Open(":memory:", "", keyCheckWith("x"), Config{}); err == nil {
		t.Fatal("empty installation id accepted")
	}
	if _, err := Open(":memory:", "inst", nil, Config{}); err == nil {
		t.Fatal("nil keyCheck accepted")
	}
	if _, err := Open(":memory:", "inst", keyCheckWith("x"), Config{PlatformTimezone: "Mars/Olympus"}); err == nil {
		t.Fatal("invalid timezone accepted")
	}
	if _, err := Open(":memory:", "inst", func(string, int) ([]byte, error) { return nil, errors.New("boom") }, Config{}); err == nil {
		t.Fatal("keyCheck error ignored")
	}
	s, err := Open(":memory:", "inst", keyCheckWith("x"), Config{Now: fixedClock(baseNow)})
	if err != nil {
		t.Fatalf("memory open: %v", err)
	}
	defer s.Close()
	resp := ingest(t, s, "t1", "dev-a", mkEvent("m1", "g1", baseNow.Add(-time.Minute), 1, 10, 5))
	if len(resp.Accepted) != 1 {
		t.Fatalf("memory ingest: %+v", resp)
	}
	if _, err := s.IngestBatch("", "dev", usage.UsageBatchRequest{KeyVersion: 1}, nil); err == nil {
		t.Fatal("empty tenant accepted")
	}
	if _, err := s.IngestBatch("t1", usage.ConflictDeviceID, usage.UsageBatchRequest{KeyVersion: 1}, nil); err == nil {
		t.Fatal("reserved device accepted")
	}
}

// 2. Idempotency and the A -> B -> C -> A cross-device conflict migration.
func TestCrossDeviceConflictMigration(t *testing.T) {
	s := newStore(t)
	at := baseNow.Add(-90 * time.Minute)
	e := mkEvent("shared", "g1", at, 1, 1000, 200)
	other := mkEvent("only-a", "g1", at.Add(time.Minute), 1, 10, 5)

	if r := ingest(t, s, "t1", "dev-a", e, other); len(r.Accepted) != 2 {
		t.Fatalf("A initial: %+v", r)
	}
	totalsOK := func(stage string) {
		t.Helper()
		sum, err := s.TenantSummary("t1", wideFilter())
		if err != nil {
			t.Fatal(err)
		}
		if sum.Formal.EventCount != 2 || sum.Formal.Input != 1010 || sum.Formal.Output != 205 || sum.Formal.ObservedTotal != 1215 {
			t.Fatalf("%s: tenant totals not 1x: %+v", stage, sum.Formal)
		}
	}
	totalsOK("after A")

	// B replays the same payload (synced ~/.codex).
	if r := ingest(t, s, "t1", "dev-b", e); len(r.Duplicate) != 1 || r.Duplicate[0] != e.EID {
		t.Fatalf("B: %+v", r)
	}
	h := hourlyRows(t, s, "t1")
	if h["dev-a"].n != 1 || h["dev-a"].inp != 10 || h[usage.ConflictDeviceID].n != 1 || h[usage.ConflictDeviceID].inp != 1000 || len(h) != 2 {
		t.Fatalf("after B hourly: %+v", h)
	}
	if dc, pc, x := eventFlags(t, s, "t1", e.EID); dc != 1 || pc != 0 || x != 1 {
		t.Fatalf("after B flags: dc=%d pc=%d x=%d", dc, pc, x)
	}
	totalsOK("after B")

	// C replays: no second migration.
	ingest(t, s, "t1", "dev-c", e)
	h = hourlyRows(t, s, "t1")
	if h[usage.ConflictDeviceID].n != 1 || h["dev-a"].n != 1 || len(h) != 2 {
		t.Fatalf("after C hourly: %+v", h)
	}
	if dc, _, x := eventFlags(t, s, "t1", e.EID); dc != 1 || x != 2 {
		t.Fatalf("after C flags: dc=%d x=%d", dc, x)
	}
	totalsOK("after C")

	// A replays again: plain duplicate.
	if r := ingest(t, s, "t1", "dev-a", e); len(r.Duplicate) != 1 || len(r.Accepted) != 0 {
		t.Fatalf("A replay: %+v", r)
	}
	h = hourlyRows(t, s, "t1")
	if h[usage.ConflictDeviceID].n != 1 || h["dev-a"].n != 1 || len(h) != 2 {
		t.Fatalf("after A replay hourly: %+v", h)
	}
	if _, _, x := eventFlags(t, s, "t1", e.EID); x != 2 {
		t.Fatalf("after A replay xdev=%d", x)
	}
	totalsOK("after A replay")

	bd, err := s.TenantBreakdown("t1", QueryFilter{FromMs: wideFilter().FromMs, ToMs: wideFilter().ToMs, By: ByDevice})
	if err != nil {
		t.Fatal(err)
	}
	if len(bd) != 2 || bd[0].Key != usage.ConflictDeviceID || !bd[0].Conflict || bd[1].Key != "dev-a" || bd[1].Conflict {
		t.Fatalf("device breakdown: %+v", bd)
	}
	sum, _ := s.TenantSummary("t1", wideFilter())
	if sum.ConflictEvents != 1 || sum.ActiveDevices != 1 {
		t.Fatalf("summary conflict=%d active=%d", sum.ConflictEvents, sum.ActiveDevices)
	}

	// Single-device row fully migrated away is deleted, not left at zero.
	solo := mkEvent("solo", "g1", at.Add(-3*time.Hour), 1, 7, 3)
	ingest(t, s, "t1", "dev-x", solo)
	ingest(t, s, "t1", "dev-y", solo)
	if n := count(t, s, "SELECT COUNT(*) FROM usage_hourly WHERE device_id = 'dev-x'"); n != 0 {
		t.Fatalf("dev-x zero row left behind: %d", n)
	}
	if n := count(t, s, "SELECT COUNT(*) FROM usage_hourly WHERE event_count <= 0"); n != 0 {
		t.Fatalf("non-positive hourly rows: %d", n)
	}
}

func TestPayloadConflictDoesNotMutateHourly(t *testing.T) {
	s := newStore(t)
	at := baseNow.Add(-time.Hour)
	e1 := mkEvent("p1", "g1", at, 1, 100, 50)
	e2 := mkEvent("p2", "g1", at, 1, 300, 60)
	ingest(t, s, "t1", "dev-a", e1, e2)
	before := hourlyRows(t, s, "t1")

	// Same device, contradicting payload.
	bad1 := e1
	bad1.Tokens = usage.TokenCounts{Input: 999, Output: 1, ReportedTotal: 1000}
	if r := ingest(t, s, "t1", "dev-a", bad1); len(r.Duplicate) != 1 {
		t.Fatalf("same-device conflict: %+v", r)
	}
	if dc, pc, x := eventFlags(t, s, "t1", e1.EID); dc != 0 || pc != 1 || x != 0 {
		t.Fatalf("same-device flags: dc=%d pc=%d x=%d", dc, pc, x)
	}

	// Different device, contradicting payload (different model).
	bad2 := e2
	bad2.Model = "gpt-4.1"
	if r := ingest(t, s, "t1", "dev-b", bad2); len(r.Duplicate) != 1 {
		t.Fatalf("cross-device conflict: %+v", r)
	}
	if dc, pc, x := eventFlags(t, s, "t1", e2.EID); dc != 0 || pc != 1 || x != 1 {
		t.Fatalf("cross-device flags: dc=%d pc=%d x=%d", dc, pc, x)
	}
	after := hourlyRows(t, s, "t1")
	if fmt.Sprint(before) != fmt.Sprint(after) {
		t.Fatalf("hourly mutated by payload conflict: %v -> %v", before, after)
	}
	sum, _ := s.TenantSummary("t1", wideFilter())
	if sum.PayloadConflicts != 2 || sum.Formal.EventCount != 2 || sum.Formal.Input != 400 {
		t.Fatalf("summary: %+v", sum)
	}
}

// 3. Mixed batch: every event gets its own verdict, no poison pill.
func TestMixedBatchNoPoisonPill(t *testing.T) {
	s := newStore(t)
	grants := map[string]GrantAuth{
		"g1":     {AccountID: "acct-1", StartsAt: baseNow.Add(-60 * 24 * time.Hour).Unix()},
		"closed": {AccountID: "acct-2", StartsAt: baseNow.Add(-3 * time.Hour).Unix(), EndsAt: baseNow.Add(-4 * time.Hour).Unix(), ClosedAt: baseNow.Add(-2 * time.Hour).Unix()},
		"noacct": {StartsAt: 1},
	}
	ok := mkEvent("ok", "g1", baseNow.Add(-time.Hour), 1, 100, 50)
	dupInBatch := ok
	old := mkEvent("old", "g1", baseNow.Add(-46*24*time.Hour), 1, 100, 50)
	future := mkEvent("future", "g1", baseNow.Add(10*time.Minute), 1, 100, 50)
	nearFuture := mkEvent("near-future", "g1", baseNow.Add(4*time.Minute), 1, 100, 50)
	unknown := mkEvent("unknown", "nope", baseNow.Add(-time.Hour), 1, 100, 50)
	noAcct := mkEvent("noacct", "noacct", baseNow.Add(-time.Hour), 1, 100, 50)
	beforeStart := mkEvent("before-start", "closed", baseNow.Add(-3*time.Hour-time.Second), 1, 100, 50)
	inGrace := mkEvent("in-grace", "closed", baseNow.Add(-2*time.Hour+100*time.Second), 1, 100, 50)
	afterGrace := mkEvent("after-grace", "closed", baseNow.Add(-2*time.Hour+121*time.Second), 1, 100, 50)
	badTokens := mkEvent("bad-tokens", "g1", baseNow.Add(-time.Hour), 1, 100, 50)
	badTokens.Tokens.ReportedTotal = 1
	tooBig := mkEvent("too-big", "g1", baseNow.Add(-time.Hour), 1, usage.MaxTokenPerEvent+1, 1)
	badEID := mkEvent("bad-eid", "g1", baseNow.Add(-time.Hour), 1, 100, 50)
	badEID.EID = "XYZ"
	badQuality := mkEvent("bad-quality", "g1", baseNow.Add(-time.Hour), 3, 100, 50)

	resp, err := s.IngestBatch("t1", "dev-a", usage.UsageBatchRequest{KeyVersion: 1, Events: []usage.WireUsageEvent{
		ok, dupInBatch, old, future, nearFuture, unknown, noAcct, beforeStart, inGrace, afterGrace, badTokens, tooBig, badEID, badQuality,
	}}, grants)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(resp.Accepted) != fmt.Sprint([]string{ok.EID, nearFuture.EID, inGrace.EID}) {
		t.Fatalf("accepted: %v", resp.Accepted)
	}
	if len(resp.Duplicate) != 1 || resp.Duplicate[0] != ok.EID {
		t.Fatalf("duplicate: %v", resp.Duplicate)
	}
	want := map[string]string{
		old.EID: RejectOutOfWindow, future.EID: RejectOutOfWindow,
		unknown.EID: RejectUnknownGrant, noAcct.EID: RejectUnknownGrant,
		beforeStart.EID: RejectOutsideGrantWindow, afterGrace.EID: RejectOutsideGrantWindow,
		badTokens.EID: RejectInvalidEvent, tooBig.EID: RejectInvalidEvent, "XYZ": RejectInvalidEvent, badQuality.EID: RejectInvalidEvent,
	}
	got := reasons(resp)
	if len(resp.Rejected) != len(want) {
		t.Fatalf("rejected=%v", resp.Rejected)
	}
	for eid, reason := range want {
		if got[eid] != reason {
			t.Errorf("eid %s: reason %q want %q", eid[:min(8, len(eid))], got[eid], reason)
		}
	}
	if n := count(t, s, "SELECT COUNT(*) FROM usage_event"); n != 3 {
		t.Fatalf("stored events=%d", n)
	}
	var acct string
	b, _ := hex.DecodeString(inGrace.EID)
	if err := s.db.QueryRow("SELECT account_id FROM usage_event WHERE eid = ?", b).Scan(&acct); err != nil || acct != "acct-2" {
		t.Fatalf("account from grant: %q %v", acct, err)
	}
}

func TestDeviceStatusAndSync(t *testing.T) {
	s := newStore(t)
	st := usage.UsageStatusRequest{State: usage.StatePartial, CollectorVersion: "1.2.3", CoveredSeconds24h: 3600, GapNotManagedMin: 5}
	if err := s.UpsertDeviceStatus("t1", "dev-a", st, false); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertDeviceStatus("t1", "dev-a", usage.UsageStatusRequest{State: "bogus"}, false); err == nil {
		t.Fatal("invalid state accepted")
	}
	if err := s.UpsertDeviceStatus("", "dev-a", st, false); err == nil {
		t.Fatal("empty tenant accepted")
	}
	rows, _ := s.TenantDeviceStatuses("t1")
	if len(rows) != 1 || rows[0].LastSyncAt != 0 || rows[0].CollectionState != usage.StatePartial || rows[0].CoveredSeconds24h != 3600 {
		t.Fatalf("status: %+v", rows)
	}
	syncAt := baseNow.Add(time.Minute)
	s.SetNow(fixedClock(syncAt))
	ingest(t, s, "t1", "dev-a", mkEvent("s1", "g1", baseNow.Add(-time.Minute), 1, 10, 5))
	rows, _ = s.TenantDeviceStatuses("t1")
	if rows[0].LastSyncAt != syncAt.Unix() {
		t.Fatalf("ingest did not touch last_sync_at: %+v", rows[0])
	}
	s.SetNow(fixedClock(syncAt.Add(time.Hour)))
	st.State = usage.StateActive
	if err := s.UpsertDeviceStatus("t1", "dev-a", st, false); err != nil {
		t.Fatal(err)
	}
	rows, _ = s.TenantDeviceStatuses("t1")
	if rows[0].LastSyncAt != syncAt.Unix() || rows[0].CollectionState != usage.StateActive {
		t.Fatalf("unsynced status must preserve last_sync_at: %+v", rows[0])
	}
	if err := s.UpsertDeviceStatus("t1", "dev-a", st, true); err != nil {
		t.Fatal(err)
	}
	if err := s.TouchDeviceSync("t1", "dev-a"); err != nil {
		t.Fatal(err)
	}
	rows, _ = s.TenantDeviceStatuses("t1")
	if rows[0].LastSyncAt != syncAt.Add(time.Hour).Unix() {
		t.Fatalf("synced status: %+v", rows[0])
	}
	if _, err := s.TenantDeviceStatuses(" "); !errors.Is(err, ErrTenantRequired) {
		t.Fatalf("blank tenant statuses err=%v", err)
	}
	s.UpsertDeviceStatus("t2", "dev-z", st, true)
	all, _ := s.PlatformDeviceStatuses("")
	if len(all) != 2 {
		t.Fatalf("platform statuses: %+v", all)
	}
	sum, _ := s.TenantSummary("t1", wideFilter())
	if sum.DeviceStates[usage.StateActive] != 1 || len(sum.DeviceStates) != 1 {
		t.Fatalf("device states: %+v", sum.DeviceStates)
	}
	s.SetNow(fixedClock(s.Now().Add(collectorTimeout)))
	rows, err := s.TenantDeviceStatuses("t1")
	if err != nil || len(rows) != 1 || rows[0].CollectionState != usage.StatePartial {
		t.Fatalf("expired collector: %+v %v", rows, err)
	}
	sum, err = s.TenantSummary("t1", wideFilter())
	if err != nil || sum.DeviceStates[usage.StatePartial] != 1 || sum.DeviceStates[usage.StateActive] != 0 {
		t.Fatalf("expired summary: %+v %v", sum.DeviceStates, err)
	}
}

// 4. Tenant scope hard-rejects empty tenant and isolates tenants.
func TestTenantIsolation(t *testing.T) {
	s := newStore(t)
	ingest(t, s, "tA", "dev-a", mkEvent("a1", "g1", baseNow.Add(-time.Hour), 1, 100, 10))
	ingest(t, s, "tB", "dev-b", mkEvent("b1", "g1", baseNow.Add(-time.Hour), 1, 500, 50), mkEvent("b2", "g1", baseNow.Add(-2*time.Hour), 1, 500, 50))
	// The same eid in another tenant is an independent event.
	ingest(t, s, "tB", "dev-b", mkEvent("a1", "g1", baseNow.Add(-time.Hour), 1, 100, 10))

	for _, tenant := range []string{"", "   "} {
		if _, err := s.TenantSummary(tenant, wideFilter()); !errors.Is(err, ErrTenantRequired) {
			t.Fatalf("TenantSummary(%q) err=%v", tenant, err)
		}
		if _, err := s.TenantSeries(tenant, wideFilter()); !errors.Is(err, ErrTenantRequired) {
			t.Fatalf("TenantSeries(%q) err=%v", tenant, err)
		}
		f := wideFilter()
		f.By = ByDevice
		if _, err := s.TenantBreakdown(tenant, f); !errors.Is(err, ErrTenantRequired) {
			t.Fatalf("TenantBreakdown(%q) err=%v", tenant, err)
		}
	}

	// A caller-supplied TenantID can never widen tenant scope.
	f := wideFilter()
	f.TenantID = "tB"
	sum, err := s.TenantSummary("tA", f)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Formal.EventCount != 1 || sum.Formal.Input != 100 {
		t.Fatalf("tenant A summary leaked: %+v", sum.Formal)
	}
	series, _ := s.TenantSeries("tA", f)
	var n int64
	for _, p := range series {
		n += p.Formal.EventCount
	}
	if n != 1 {
		t.Fatalf("tenant A series leaked: %+v", series)
	}
	f.By = ByDevice
	bd, _ := s.TenantBreakdown("tA", f)
	if len(bd) != 1 || bd[0].Key != "dev-a" {
		t.Fatalf("tenant A breakdown leaked: %+v", bd)
	}
	f.By = ByTenant
	if _, err := s.TenantBreakdown("tA", f); !errors.Is(err, ErrInvalidFilter) {
		t.Fatalf("by=tenant in tenant scope err=%v", err)
	}

	pf := wideFilter()
	pf.By = ByTenant
	pbd, err := s.PlatformBreakdown(pf)
	if err != nil {
		t.Fatal(err)
	}
	if len(pbd) != 2 || pbd[0].Key != "tB" || pbd[0].Formal.EventCount != 3 || pbd[1].Key != "tA" {
		t.Fatalf("platform breakdown: %+v", pbd)
	}
	psum, _ := s.PlatformSummary(wideFilter())
	if psum.Formal.EventCount != 4 || psum.ActiveDevices != 2 {
		t.Fatalf("platform summary: %+v", psum)
	}
	pf = wideFilter()
	pf.TenantID = "tB"
	psum, _ = s.PlatformSummary(pf)
	if psum.Formal.EventCount != 3 {
		t.Fatalf("platform tenant filter: %+v", psum.Formal)
	}
	pf.By = ByAccount
	if acc, _ := s.PlatformBreakdown(pf); len(acc) != 1 || acc[0].Key != "acct-1" {
		t.Fatalf("account breakdown: %+v", acc)
	}
	if _, err := s.PlatformBreakdown(QueryFilter{By: "email"}); !errors.Is(err, ErrInvalidFilter) {
		t.Fatalf("invalid by err=%v", err)
	}
}

// 5. Asia/Shanghai local calendar day boundaries.
func TestShanghaiDayBoundary(t *testing.T) {
	s := newStore(t)
	late := time.Date(2026, 6, 1, 16, 30, 0, 0, time.UTC)  // 2026-06-02 00:30 +08:00
	early := time.Date(2026, 6, 1, 15, 30, 0, 0, time.UTC) // 2026-06-01 23:30 +08:00
	ingest(t, s, "t1", "dev-a", mkEvent("late", "g1", late, 1, 100, 10), mkEvent("early", "g1", early, 1, 200, 20))
	rng := QueryFilter{FromMs: time.Date(2026, 5, 30, 0, 0, 0, 0, time.UTC).UnixMilli(), ToMs: time.Date(2026, 6, 5, 0, 0, 0, 0, time.UTC).UnixMilli()}

	f := rng
	f.Granularity = GranularityDay
	f.Timezone = "Asia/Shanghai"
	pts, err := s.TenantSeries("t1", f)
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 2 || pts[0].Bucket != "2026-06-01" || pts[0].Formal.Input != 200 || pts[1].Bucket != "2026-06-02" || pts[1].Formal.Input != 100 {
		t.Fatalf("shanghai days: %+v", pts)
	}
	f.Timezone = "UTC"
	pts, _ = s.TenantSeries("t1", f)
	if len(pts) != 1 || pts[0].Bucket != "2026-06-01" || pts[0].Formal.EventCount != 2 {
		t.Fatalf("utc days: %+v", pts)
	}
	f.Timezone = ""
	pts, _ = s.TenantSeries("t1", f)
	if len(pts) != 2 {
		t.Fatalf("default timezone must be Asia/Shanghai: %+v", pts)
	}
	f.Granularity = GranularityHour
	f.Timezone = "Asia/Shanghai"
	pts, _ = s.TenantSeries("t1", f)
	if len(pts) != 2 || pts[0].Bucket != "2026-06-01T23:00:00+08:00" || pts[1].Bucket != "2026-06-02T00:00:00+08:00" {
		t.Fatalf("shanghai hours: %+v", pts)
	}
	f.Timezone = "Not/AZone"
	if _, err := s.TenantSeries("t1", f); !errors.Is(err, ErrInvalidFilter) {
		t.Fatalf("invalid tz err=%v", err)
	}
	f.Timezone = "UTC"
	f.Granularity = "week"
	if _, err := s.TenantSeries("t1", f); !errors.Is(err, ErrInvalidFilter) {
		t.Fatalf("invalid granularity err=%v", err)
	}
	if _, err := s.TenantSummary("t1", QueryFilter{FromMs: 10, ToMs: 5}); !errors.Is(err, ErrInvalidFilter) {
		t.Fatalf("inverted range err=%v", err)
	}
}

// 6. Formal and Estimated are never merged.
func TestFormalEstimatedSeparation(t *testing.T) {
	s := newStore(t)
	formal := mkEvent("formal", "g1", baseNow.Add(-time.Hour), usage.QualityObservedHigh, 1000, 100)
	est := mkEvent("est", "g1", baseNow.Add(-time.Hour), usage.QualityObservedEstimated, 50, 5)
	est.Model = "gpt-4.1"
	est.Source = usage.SourceLegacyTokenCount
	ingest(t, s, "t1", "dev-a", formal, est)

	sum, _ := s.TenantSummary("t1", wideFilter())
	if sum.Formal.EventCount != 1 || sum.Formal.Input != 1000 || sum.Formal.ObservedTotal != 1100 {
		t.Fatalf("formal polluted: %+v", sum.Formal)
	}
	if sum.Estimated.EventCount != 1 || sum.Estimated.Input != 50 || sum.Estimated.ObservedTotal != 55 {
		t.Fatalf("estimated: %+v", sum.Estimated)
	}
	if want := int64(1000 - 200 - 100); sum.Formal.NonCachedInput != want || sum.Formal.CachedInput != 200 || sum.Formal.CacheWriteInput != 100 || sum.Formal.ReasoningOutput != 20 {
		t.Fatalf("formal subsets: %+v", sum.Formal)
	}

	f := wideFilter()
	pts, _ := s.TenantSeries("t1", f)
	if len(pts) != 1 || pts[0].Formal.EventCount != 1 || pts[0].Estimated.EventCount != 0 {
		t.Fatalf("series without estimated: %+v", pts)
	}
	f.IncludeEstimated = true
	pts, _ = s.TenantSeries("t1", f)
	if len(pts) != 1 || pts[0].Formal.EventCount != 1 || pts[0].Formal.Input != 1000 || pts[0].Estimated.EventCount != 1 {
		t.Fatalf("series with estimated: %+v", pts)
	}

	f = wideFilter()
	f.By = ByModel
	bd, _ := s.TenantBreakdown("t1", f)
	if len(bd) != 1 || bd[0].Key != "gpt-5" {
		t.Fatalf("breakdown without estimated: %+v", bd)
	}
	f.IncludeEstimated = true
	bd, _ = s.TenantBreakdown("t1", f)
	if len(bd) != 2 || bd[1].Key != "gpt-4.1" || bd[1].Formal.EventCount != 0 || bd[1].Estimated.EventCount != 1 || bd[0].Estimated.EventCount != 0 {
		t.Fatalf("breakdown with estimated: %+v", bd)
	}
	f.Model = "gpt-4.1"
	sum, _ = s.TenantSummary("t1", f)
	if sum.Formal.EventCount != 0 || sum.Estimated.EventCount != 1 {
		t.Fatalf("model filter: %+v", sum)
	}
}

// 7a. 90-day raw event pruning in batches; hourly totals survive.
func TestPruneOldEvents(t *testing.T) {
	s := newStore(t)
	for i := 0; i < 5; i++ {
		ingest(t, s, "t1", "dev-a", mkEvent(fmt.Sprintf("old-%d", i), "g1", baseNow.Add(-30*24*time.Hour+time.Duration(i)*time.Minute), 1, 10, 1))
	}
	ingest(t, s, "t1", "dev-a", mkEvent("recent", "g1", baseNow.Add(-time.Hour), 1, 10, 1))
	s.SetNow(fixedClock(baseNow.Add(65 * 24 * time.Hour))) // old events are now 95 days old
	var total int64
	for i := 0; i < 10; i++ {
		n, err := s.PruneOldEvents(2)
		if err != nil {
			t.Fatal(err)
		}
		if n > 2 {
			t.Fatalf("batch limit exceeded: %d", n)
		}
		total += n
		if n == 0 {
			break
		}
	}
	if total != 5 || count(t, s, "SELECT COUNT(*) FROM usage_event") != 1 {
		t.Fatalf("pruned=%d", total)
	}
	f := QueryFilter{FromMs: baseNow.Add(-40 * 24 * time.Hour).UnixMilli(), ToMs: baseNow.UnixMilli()}
	sum, _ := s.TenantSummary("t1", f)
	if sum.Formal.EventCount != 6 {
		t.Fatalf("hourly totals lost after prune: %+v", sum.Formal)
	}
}

// 7b. 13-month hourly -> day archive move preserves totals.
func TestArchiveOldHourly(t *testing.T) {
	s := newStore(t)
	late := time.Date(2026, 6, 1, 16, 30, 0, 0, time.UTC)  // Shanghai 2026-06-02
	early := time.Date(2026, 6, 1, 15, 30, 0, 0, time.UTC) // Shanghai 2026-06-01
	ingest(t, s, "t1", "dev-a",
		mkEvent("late", "g1", late, 1, 100, 10), mkEvent("early", "g1", early, 1, 200, 20),
		mkEvent("early-est", "g1", early, 2, 30, 3))
	ingest(t, s, "t2", "dev-b", mkEvent("t2", "g1", late, 1, 7, 1))
	rng := QueryFilter{FromMs: time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC).UnixMilli(), ToMs: time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC).UnixMilli(), Granularity: GranularityDay, IncludeEstimated: true}
	beforeSum, _ := s.PlatformSummary(rng)
	beforeSeries, _ := s.TenantSeries("t1", rng)
	rng.By = ByTenant
	beforeBD, _ := s.PlatformBreakdown(rng)
	rng.By = ""

	// Not yet 13 months old: nothing moves.
	if n, err := s.ArchiveOldHourly(10); err != nil || n != 0 {
		t.Fatalf("premature archive n=%d err=%v", n, err)
	}
	s.SetNow(fixedClock(time.Date(2027, 7, 15, 0, 0, 0, 0, time.UTC)))
	var moved int64
	for i := 0; i < 10; i++ {
		n, err := s.ArchiveOldHourly(1)
		if err != nil {
			t.Fatal(err)
		}
		if n > 1 {
			t.Fatalf("batch limit exceeded: %d", n)
		}
		moved += n
		if n == 0 {
			break
		}
	}
	if moved != 4 || count(t, s, "SELECT COUNT(*) FROM usage_hourly") != 0 {
		t.Fatalf("moved=%d", moved)
	}
	if n := count(t, s, "SELECT COUNT(*) FROM usage_day_archive WHERE tenant_id = 't1' AND timezone = 'Asia/Shanghai'"); n != 3 {
		t.Fatalf("t1 archive rows=%d", n)
	}
	if n := count(t, s, "SELECT event_count FROM usage_day_archive WHERE tenant_id = 't1' AND local_date = '2026-06-02' AND quality = 1"); n != 1 {
		t.Fatalf("2026-06-02 archive count=%d", n)
	}

	afterSum, _ := s.PlatformSummary(rng)
	afterSeries, _ := s.TenantSeries("t1", rng)
	rng.By = ByTenant
	afterBD, _ := s.PlatformBreakdown(rng)
	if afterSum.Formal != beforeSum.Formal || afterSum.Estimated != beforeSum.Estimated || afterSum.ActiveDevices != beforeSum.ActiveDevices {
		t.Fatalf("summary changed by archive:\n%+v\n%+v", beforeSum, afterSum)
	}
	if fmt.Sprint(afterSeries) != fmt.Sprint(beforeSeries) || len(afterSeries) != 2 {
		t.Fatalf("day series changed by archive:\n%+v\n%+v", beforeSeries, afterSeries)
	}
	if fmt.Sprint(afterBD) != fmt.Sprint(beforeBD) {
		t.Fatalf("breakdown changed by archive:\n%+v\n%+v", beforeBD, afterBD)
	}
	// Archived days outside the range are excluded.
	narrow := QueryFilter{FromMs: time.Date(2026, 6, 1, 16, 0, 0, 0, time.UTC).UnixMilli(), ToMs: time.Date(2026, 6, 2, 16, 0, 0, 0, time.UTC).UnixMilli()}
	ns, _ := s.TenantSummary("t1", narrow)
	if ns.Formal.EventCount != 1 || ns.Formal.Input != 100 {
		t.Fatalf("narrow archive range: %+v", ns.Formal)
	}
}

// 7c. Tenant erasure tombstone.
func TestTenantErasure(t *testing.T) {
	s := newStore(t)
	old := mkEvent("old", "g1", baseNow.Add(-2*time.Hour), 1, 100, 10)
	ingest(t, s, "t1", "dev-a", old, mkEvent("old2", "g1", baseNow.Add(-3*time.Hour), 1, 100, 10))
	ingest(t, s, "t2", "dev-b", mkEvent("keep", "g1", baseNow.Add(-2*time.Hour), 1, 100, 10))
	s.UpsertDeviceStatus("t1", "dev-a", usage.UsageStatusRequest{State: usage.StateActive}, true)
	if err := s.RecordGrantActivity(GrantActivityRecord{GrantID: "g1", TenantID: "t1", DeviceID: "dev-a", AccountID: "acct-1", Action: "activate", AtMs: baseNow.Add(-time.Hour).UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	s.db.Exec(`INSERT INTO usage_day_archive(tenant_id, local_date, timezone, account_id, device_id, model, quality, event_count, inp, outp)
		VALUES('t1', '2025-01-01', 'Asia/Shanghai', 'acct-1', 'dev-a', 'gpt-5', 1, 1, 1, 1)`)

	if _, err := s.RequestTenantErasure(""); !errors.Is(err, ErrTenantRequired) {
		t.Fatalf("empty tenant erasure err=%v", err)
	}
	req, err := s.RequestTenantErasure("t1")
	if err != nil || req.AlreadyPending || req.ErasedBeforeMs != baseNow.UnixMilli() {
		t.Fatalf("request: %+v err=%v", req, err)
	}
	// The request itself is asynchronous: nothing is deleted yet.
	if n := count(t, s, "SELECT COUNT(*) FROM usage_event WHERE tenant_id = 't1'"); n != 2 {
		t.Fatalf("request must not erase synchronously: %d", n)
	}
	// A retried request while pending keeps the original cutoff.
	s.SetNow(fixedClock(baseNow.Add(time.Minute)))
	again, err := s.RequestTenantErasure("t1")
	if err != nil || !again.AlreadyPending || again.ErasedBeforeMs != baseNow.UnixMilli() {
		t.Fatalf("retry advanced cutoff: %+v err=%v", again, err)
	}
	s.SetNow(fixedClock(baseNow))
	if n, err := s.ProcessTenantErasures(defaultBatchLimit); err != nil || n != 1 {
		t.Fatalf("process n=%d err=%v", n, err)
	}
	for _, tbl := range []string{"usage_event", "usage_hourly", "usage_day_archive", "usage_device_status", "grant_activity_log"} {
		if n := count(t, s, "SELECT COUNT(*) FROM "+tbl+" WHERE tenant_id = 't1'"); n != 0 {
			t.Fatalf("%s still has %d rows for t1", tbl, n)
		}
	}
	var status string
	s.db.QueryRow("SELECT status FROM tenant_erasure_tombstones WHERE tenant_id = 't1'").Scan(&status)
	if status != "done" {
		t.Fatalf("tombstone status=%q", status)
	}
	if n := count(t, s, "SELECT COUNT(*) FROM usage_event WHERE tenant_id = 't2'"); n != 1 {
		t.Fatalf("t2 affected: %d", n)
	}

	// Late replays of pre-erasure history are blocked; fresh usage is allowed.
	s.SetNow(fixedClock(baseNow.Add(2 * time.Minute)))
	lateOld := mkEvent("late-old", "g1", baseNow.Add(-time.Minute), 1, 5, 5)
	fresh := mkEvent("fresh", "g1", baseNow.Add(time.Minute), 1, 9, 1)
	resp := ingest(t, s, "t1", "dev-a", old, lateOld, fresh)
	r := reasons(resp)
	if r[old.EID] != RejectTenantErased || r[lateOld.EID] != RejectTenantErased || len(resp.Accepted) != 1 || resp.Accepted[0] != fresh.EID {
		t.Fatalf("post-erasure ingest: %+v", resp)
	}
	if err := s.RecordGrantActivity(GrantActivityRecord{GrantID: "g1", TenantID: "t1", Action: "old", AtMs: baseNow.Add(-time.Hour).UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, "SELECT COUNT(*) FROM grant_activity_log WHERE tenant_id = 't1'"); n != 0 {
		t.Fatalf("pre-erasure activity resurrected: %d", n)
	}
	sum, _ := s.TenantSummary("t1", QueryFilter{FromMs: baseNow.Add(-24 * time.Hour).UnixMilli(), ToMs: baseNow.Add(time.Hour).UnixMilli()})
	if sum.Formal.EventCount != 1 || sum.Formal.Input != 9 {
		t.Fatalf("fresh usage after erasure: %+v", sum.Formal)
	}
	if n, err := s.ProcessTenantErasures(10); err != nil || n != 0 {
		t.Fatalf("done tombstones must not be reprocessed: n=%d err=%v", n, err)
	}
	if n := count(t, s, "SELECT COUNT(*) FROM usage_event WHERE tenant_id = 't1'"); n != 1 {
		t.Fatalf("fresh event erased: %d", n)
	}
}

func TestTenantErasureBatches(t *testing.T) {
	s := newStore(t)
	for i := 0; i < 7; i++ {
		ingest(t, s, "t1", "dev-a", mkEvent(fmt.Sprintf("e%d", i), "g1", baseNow.Add(-time.Duration(i+1)*time.Hour), 1, 10, 1))
	}
	// Insert tombstone directly as pending and drain with a tiny batch size.
	s.db.Exec("INSERT INTO tenant_erasure_tombstones(tenant_id, erased_before_ms, status, updated_at) VALUES('t1', ?, 'pending', 0)", baseNow.UnixMilli())
	n, err := s.ProcessTenantErasures(2)
	if err != nil || n != 1 {
		t.Fatalf("process n=%d err=%v", n, err)
	}
	if c := count(t, s, "SELECT COUNT(*) FROM usage_event") + count(t, s, "SELECT COUNT(*) FROM usage_hourly"); c != 0 {
		t.Fatalf("rows left: %d", c)
	}
}

// 8. Quota NULL vs 0%, latest sample wins, async enqueue never blocks.
func TestQuotaNullVersusZero(t *testing.T) {
	s := newStore(t)
	zero, win, reset := 0.0, int64(18000), baseNow.Add(time.Hour).Unix()
	hour := baseNow.Truncate(time.Hour)
	if err := s.RecordQuotaSample(QuotaSample{AccountID: "acct-1", SampledAt: hour.Add(10 * time.Minute).Unix(), PrimaryPercent: &zero, PrimaryWindowSeconds: &win, PrimaryResetAt: &reset}); err != nil {
		t.Fatal(err)
	}
	pts, err := s.AccountQuotaHistory("acct-1", hour.Add(-time.Hour).Unix(), hour.Add(time.Hour).Unix())
	if err != nil || len(pts) != 1 {
		t.Fatalf("history: %+v err=%v", pts, err)
	}
	p := pts[0]
	if p.HourUTC != hour.Unix() || p.PrimaryPercent == nil || *p.PrimaryPercent != 0 || p.PrimaryWindowSeconds == nil || *p.PrimaryWindowSeconds != win {
		t.Fatalf("explicit 0%% lost: %+v", p)
	}
	if p.SecondaryPercent != nil || p.SecondaryWindowSeconds != nil || p.SecondaryResetAt != nil {
		t.Fatalf("missing window must be NULL: %+v", p)
	}
	raw, _ := json.Marshal(p)
	if !strings.Contains(string(raw), `"primaryPercent":0`) || !strings.Contains(string(raw), `"secondaryPercent":null`) {
		t.Fatalf("json: %s", raw)
	}

	// Newer sample in the same hour replaces; older one does not.
	fifty := 50.5
	s.RecordQuotaSample(QuotaSample{AccountID: "acct-1", SampledAt: hour.Add(30 * time.Minute).Unix(), SecondaryPercent: &fifty})
	s.RecordQuotaSample(QuotaSample{AccountID: "acct-1", SampledAt: hour.Add(20 * time.Minute).Unix(), PrimaryPercent: &fifty})
	pts, _ = s.AccountQuotaHistory("acct-1", 0, 0)
	if len(pts) != 1 || pts[0].PrimaryPercent != nil || pts[0].SecondaryPercent == nil || *pts[0].SecondaryPercent != 50.5 || pts[0].SampledAt != hour.Add(30*time.Minute).Unix() {
		t.Fatalf("latest sample: %+v", pts)
	}
	nan := 0.0
	nan = nan / nan
	if err := s.RecordQuotaSample(QuotaSample{AccountID: "acct-1", SampledAt: 1, PrimaryPercent: &nan}); err == nil {
		t.Fatal("NaN percent accepted")
	}
	if err := s.RecordQuotaSample(QuotaSample{SampledAt: 1}); err == nil {
		t.Fatal("empty account accepted")
	}
	if _, err := s.AccountQuotaHistory("", 0, 0); err == nil {
		t.Fatal("empty account history accepted")
	}
}

func TestAsyncEnqueueNeverBlocks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	s := openAt(t, path, "inst-1", "secret-1", baseNow)
	// Background not started: queues fill up, then enqueue fails fast.
	done := make(chan struct{})
	var okQuota, okAct int
	go func() {
		defer close(done)
		pct := 1.0
		for i := 0; i < quotaQueueCap+50; i++ {
			if s.EnqueueQuotaSample(QuotaSample{AccountID: fmt.Sprintf("acct-%d", i), SampledAt: baseNow.Unix(), PrimaryPercent: &pct}) {
				okQuota++
			}
		}
		for i := 0; i < activityQueueCap+50; i++ {
			if s.EnqueueGrantActivity(GrantActivityRecord{GrantID: "g", TenantID: "t1", Action: "a", AtMs: baseNow.UnixMilli()}) {
				okAct++
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("enqueue blocked")
	}
	if okQuota != quotaQueueCap || okAct != activityQueueCap {
		t.Fatalf("accepted quota=%d act=%d", okQuota, okAct)
	}
	// Close drains the queues (bounded), then enqueue after close is a no-op.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
	if s.EnqueueQuotaSample(QuotaSample{AccountID: "x", SampledAt: 1}) || s.EnqueueGrantActivity(GrantActivityRecord{GrantID: "g", Action: "a", AtMs: 1}) {
		t.Fatal("enqueue after close accepted")
	}
	s.StartBackground(context.Background()) // no-op after close
	s = openAt(t, path, "inst-1", "secret-1", baseNow)
	defer s.Close()
	if n := count(t, s, "SELECT COUNT(*) FROM account_quota_hourly"); n != quotaQueueCap {
		t.Fatalf("drained quota rows=%d", n)
	}
	if n := count(t, s, "SELECT COUNT(*) FROM grant_activity_log"); n != activityQueueCap {
		t.Fatalf("drained activity rows=%d", n)
	}
}

func TestBackgroundWriter(t *testing.T) {
	s := newStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.StartBackground(ctx)
	s.StartBackground(ctx) // idempotent
	pct := 12.5
	if !s.EnqueueQuotaSample(QuotaSample{AccountID: "acct-bg", SampledAt: baseNow.Unix(), PrimaryPercent: &pct}) {
		t.Fatal("enqueue failed")
	}
	// An invalid record must not poison the batch.
	s.EnqueueGrantActivity(GrantActivityRecord{})
	if !s.EnqueueGrantActivity(GrantActivityRecord{GrantID: "g", TenantID: "t1", Action: "activate", AtMs: baseNow.UnixMilli()}) {
		t.Fatal("enqueue failed")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		q := count(t, s, "SELECT COUNT(*) FROM account_quota_hourly")
		a := count(t, s, "SELECT COUNT(*) FROM grant_activity_log")
		if q == 1 && a == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("background writer did not flush: quota=%d activity=%d", q, a)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestSchemaHasNoForeignKeysOrPII(t *testing.T) {
	var ddl []string
	for _, line := range strings.Split(schemaSQL, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "--") {
			ddl = append(ddl, line)
		}
	}
	lower := strings.ToLower(strings.Join(ddl, "\n"))
	for _, banned := range []string{"references", "foreign key", "email", "hostname", "path", "prompt"} {
		if strings.Contains(lower, banned) {
			t.Fatalf("schema contains %q", banned)
		}
	}
}

func hourlyTotals(t *testing.T, s *Store, tenant string, hour int64) map[string]tokenSums {
	t.Helper()
	rows, err := s.db.Query(`SELECT device_id, event_count, inp, cached, cache_write, outp, reasoning
		FROM usage_hourly WHERE tenant_id = ? AND hour_utc = ?`, tenant, hour)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]tokenSums{}
	for rows.Next() {
		var dev string
		var v tokenSums
		if err := rows.Scan(&dev, &v.n, &v.inp, &v.cached, &v.cacheWrite, &v.outp, &v.reasoning); err != nil {
			t.Fatal(err)
		}
		cur := out[dev]
		cur.add(v, 1)
		out[dev] = cur
	}
	return out
}

func eventTotals(t *testing.T, s *Store, tenant string, hour int64) map[string]tokenSums {
	t.Helper()
	rows, err := s.db.Query(`SELECT CASE WHEN device_conflict = 1 THEN '_conflict' ELSE device_id END, COUNT(*),
		SUM(inp), SUM(cached), SUM(cache_write), SUM(outp), SUM(reasoning)
		FROM usage_event WHERE tenant_id = ? AND hour_utc = ? GROUP BY 1`, tenant, hour)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]tokenSums{}
	for rows.Next() {
		var dev string
		var v tokenSums
		if err := rows.Scan(&dev, &v.n, &v.inp, &v.cached, &v.cacheWrite, &v.outp, &v.reasoning); err != nil {
			t.Fatal(err)
		}
		out[dev] = v
	}
	return out
}

// P0-1: erasing at 12:30 must keep events logged at 12:31 in the same UTC hour
// (including a cross-device _conflict migration) in both usage_event and
// usage_hourly.
func TestErasureKeepsPostCutoffEventsInCutoffHour(t *testing.T) {
	s := newStore(t)
	hour := baseNow.Truncate(time.Hour) // 12:00 UTC
	at := func(m int) time.Time { return hour.Add(time.Duration(m) * time.Minute) }
	s.SetNow(fixedClock(at(25)))
	ingest(t, s, "t1", "dev-a",
		mkEvent("pre-same-hour", "g1", at(10), 1, 100, 10),
		mkEvent("pre-prev-hour", "g1", at(-30), 1, 200, 20))
	ingest(t, s, "t2", "dev-z", mkEvent("other-tenant", "g1", at(10), 1, 7, 1))

	s.SetNow(fixedClock(at(30)))
	req, err := s.RequestTenantErasure("t1")
	if err != nil || req.ErasedBeforeMs != at(30).UnixMilli() {
		t.Fatalf("request: %+v err=%v", req, err)
	}

	// 12:31 traffic in the cutoff hour, before the erasure is processed.
	s.SetNow(fixedClock(at(32)))
	post := mkEvent("post", "g1", at(31), 1, 50, 5)
	xdev := mkEvent("post-xdev", "g1", at(31), 1, 40, 4)
	late := mkEvent("late-pre", "g1", at(20), 1, 999, 9)
	resp := ingest(t, s, "t1", "dev-a", post, xdev, late)
	if len(resp.Accepted) != 2 || reasons(resp)[late.EID] != RejectTenantErased {
		t.Fatalf("post-cutoff ingest: %+v", resp)
	}
	if resp := ingest(t, s, "t1", "dev-b", xdev); len(resp.Duplicate) != 1 {
		t.Fatalf("cross-device duplicate: %+v", resp)
	}
	if dc, _, _ := eventFlags(t, s, "t1", xdev.EID); dc != 1 {
		t.Fatal("cross-device event not flagged")
	}

	if n, err := s.ProcessTenantErasures(1); err != nil || n != 1 {
		t.Fatalf("process n=%d err=%v", n, err)
	}
	// Only the post-cutoff events survive in usage_event.
	if n := count(t, s, "SELECT COUNT(*) FROM usage_event WHERE tenant_id = 't1'"); n != 2 {
		t.Fatalf("surviving events=%d", n)
	}
	if n := count(t, s, "SELECT COUNT(*) FROM usage_hourly WHERE tenant_id = 't1' AND hour_utc < ?", hour.Unix()); n != 0 {
		t.Fatalf("pre-cutoff hour buckets left: %d", n)
	}
	h := hourlyTotals(t, s, "t1", hour.Unix())
	e := eventTotals(t, s, "t1", hour.Unix())
	if fmt.Sprint(h) != fmt.Sprint(e) {
		t.Fatalf("cutoff hour not rebuilt from surviving events:\nhourly=%+v\nevents=%+v", h, e)
	}
	if h["dev-a"].n != 1 || h["dev-a"].inp != 50 || h[usage.ConflictDeviceID].n != 1 || h[usage.ConflictDeviceID].inp != 40 || len(h) != 2 {
		t.Fatalf("cutoff hour buckets: %+v", h)
	}
	sum, _ := s.TenantSummary("t1", QueryFilter{FromMs: at(-120).UnixMilli(), ToMs: at(60).UnixMilli()})
	if sum.Formal.EventCount != 2 || sum.Formal.Input != 90 || sum.ConflictEvents != 1 {
		t.Fatalf("summary after erasure: %+v", sum)
	}
	if n := count(t, s, "SELECT COUNT(*) FROM usage_event WHERE tenant_id = 't2'"); n != 1 {
		t.Fatalf("other tenant affected: %d", n)
	}
	var status string
	s.db.QueryRow("SELECT status FROM tenant_erasure_tombstones WHERE tenant_id = 't1'").Scan(&status)
	if status != tombstoneDone {
		t.Fatalf("tombstone=%q", status)
	}
	// Ingest after completion keeps accumulating on the rebuilt bucket.
	s.SetNow(fixedClock(at(41)))
	ingest(t, s, "t1", "dev-a", mkEvent("after-done", "g1", at(40), 1, 3, 1))
	h = hourlyTotals(t, s, "t1", hour.Unix())
	if fmt.Sprint(h) != fmt.Sprint(eventTotals(t, s, "t1", hour.Unix())) || h["dev-a"].n != 2 {
		t.Fatalf("post-done ingest: %+v", h)
	}
}

// P0-1 guard: a _conflict credit is only made when the debit of the original
// device's bucket succeeded, and buckets can never go negative.
func TestConflictCreditRequiresDebit(t *testing.T) {
	s := newStore(t)
	ev := mkEvent("x", "g1", baseNow.Add(-time.Hour), 1, 100, 10)
	ingest(t, s, "t1", "dev-a", ev)
	if _, err := s.db.Exec("DELETE FROM usage_hourly WHERE tenant_id = 't1'"); err != nil {
		t.Fatal(err)
	}
	if resp := ingest(t, s, "t1", "dev-b", ev); len(resp.Duplicate) != 1 {
		t.Fatalf("dup: %+v", resp)
	}
	if n := count(t, s, "SELECT COUNT(*) FROM usage_hourly"); n != 0 {
		t.Fatalf("unpaired _conflict credit created: %+v", hourlyRows(t, s, "t1"))
	}
	if _, err := s.db.Exec(`INSERT INTO usage_hourly(tenant_id, hour_utc, account_id, device_id, model, quality, event_count, inp)
		VALUES('t1', 0, 'a', 'd', 'm', 1, -1, 0)`); err == nil {
		t.Fatal("negative hourly bucket accepted")
	}
	if _, err := s.db.Exec(`INSERT INTO usage_day_archive(tenant_id, local_date, timezone, account_id, device_id, model, quality, event_count, inp)
		VALUES('t1', '2025-01-01', 'UTC', 'a', 'd', 'm', 1, 1, -5)`); err == nil {
		t.Fatal("negative archive bucket accepted")
	}
}

func TestErasureArchiveBoundaryAndAsync(t *testing.T) {
	s := newStore(t)
	// Archived days: 2026-06-09 ended before the cutoff, 2026-06-10 (Shanghai) did not.
	for _, d := range []string{"2026-06-09", "2026-06-10"} {
		if _, err := s.db.Exec(`INSERT INTO usage_day_archive(tenant_id, local_date, timezone, account_id, device_id, model, quality, event_count, inp, outp)
			VALUES('t1', ?, 'Asia/Shanghai', 'acct-1', 'dev-a', 'gpt-5', 1, 1, 1, 1)`, d); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := s.HasTenantData("t1"); err != nil || !ok {
		t.Fatalf("has data: %v %v", ok, err)
	}
	if ok, err := s.HasTenantData("nobody"); err != nil || ok {
		t.Fatalf("unknown tenant has data: %v %v", ok, err)
	}
	if _, err := s.HasTenantData(" "); !errors.Is(err, ErrTenantRequired) {
		t.Fatalf("blank tenant: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.StartBackground(ctx)
	if _, err := s.RequestTenantErasure("t1"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		var status string
		s.db.QueryRow("SELECT status FROM tenant_erasure_tombstones WHERE tenant_id = 't1'").Scan(&status)
		if status == tombstoneDone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("background erasure did not complete: %q", status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n := count(t, s, "SELECT COUNT(*) FROM usage_day_archive WHERE tenant_id = 't1' AND local_date = '2026-06-09'"); n != 0 {
		t.Fatal("ended archive day not erased")
	}
	if n := count(t, s, "SELECT COUNT(*) FROM usage_day_archive WHERE tenant_id = 't1' AND local_date = '2026-06-10'"); n != 1 {
		t.Fatal("archive day containing the cutoff was erased")
	}
	// A new request after completion moves the cutoff forward.
	s.SetNow(fixedClock(baseNow.Add(time.Hour)))
	req, err := s.RequestTenantErasure("t1")
	if err != nil || req.AlreadyPending || req.ErasedBeforeMs != baseNow.Add(time.Hour).UnixMilli() {
		t.Fatalf("re-request: %+v err=%v", req, err)
	}
	cancel()
	s.Close()
}

// P1-3: hourly + archive reads run in one transaction, so a concurrent
// archive move never double counts nor drops usage.
func TestConcurrentArchiveQueryInvariant(t *testing.T) {
	s := newStore(t)
	var events []usage.WireUsageEvent
	for i := 0; i < 60; i++ {
		events = append(events, mkEvent(fmt.Sprintf("c%d", i), "g1", baseNow.Add(-time.Duration(i*11+1)*time.Hour), 1+i%2, int64(10+i), int64(i)))
	}
	ingest(t, s, "t1", "dev-a", events...)
	rng := QueryFilter{FromMs: baseNow.Add(-40 * 24 * time.Hour).UnixMilli(), ToMs: baseNow.Add(24 * time.Hour).UnixMilli(), Granularity: GranularityDay, IncludeEstimated: true}
	want, err := s.PlatformSummary(rng)
	if err != nil {
		t.Fatal(err)
	}
	seriesTotal := func() (UsageTotals, UsageTotals) {
		pts, err := s.PlatformSeries(rng)
		if err != nil {
			t.Error(err)
		}
		var f, e UsageTotals
		for _, p := range pts {
			f.EventCount += p.Formal.EventCount
			f.Input += p.Formal.Input
			e.EventCount += p.Estimated.EventCount
			e.Input += p.Estimated.Input
		}
		return f, e
	}
	wf, we := seriesTotal()
	s.SetNow(fixedClock(baseNow.AddDate(1, 2, 0)))
	done := make(chan error, 1)
	go func() {
		for {
			n, err := s.ArchiveOldHourly(1)
			if err != nil || n == 0 {
				done <- err
				return
			}
		}
	}()
	for finished := false; !finished; {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			finished = true
		default:
		}
		got, err := s.PlatformSummary(rng)
		if err != nil {
			t.Fatal(err)
		}
		if got.Formal != want.Formal || got.Estimated != want.Estimated {
			t.Fatalf("summary drifted during archive:\nwant %+v\ngot  %+v", want, got)
		}
		if f, e := seriesTotal(); f != wf || e != we {
			t.Fatalf("series drifted during archive: %+v/%+v want %+v/%+v", f, e, wf, we)
		}
	}
	if n := count(t, s, "SELECT COUNT(*) FROM usage_hourly"); n != 0 {
		t.Fatalf("hourly rows left: %d", n)
	}
}

// P1-6: corrupt or missing key metadata in a non-empty database fails Open
// instead of silently re-initialising key v1.
func TestOpenRejectsCorruptKeyMetadata(t *testing.T) {
	for name, mutate := range map[string]string{
		"missing version":   "DELETE FROM meta WHERE k = 'dedup_key_version'",
		"bad effective":     "UPDATE meta SET v = CAST('abc' AS BLOB) WHERE k = 'key_effective_from_ms'",
		"missing effective": "DELETE FROM meta WHERE k = 'key_effective_from_ms'",
		"meta wiped":        "DELETE FROM meta",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "usage.db")
			s := openAt(t, path, "inst-1", "secret-1", baseNow)
			ingest(t, s, "t1", "dev-a", mkEvent("e", "g1", baseNow.Add(-time.Hour), 1, 10, 1))
			if _, err := s.db.Exec(mutate); err != nil {
				t.Fatal(err)
			}
			s.Close()
			if s2, err := Open(path, "inst-1", keyCheckWith("secret-1"), Config{Now: fixedClock(baseNow)}); err == nil {
				s2.Close()
				t.Fatal("corrupt key metadata accepted")
			}
		})
	}
	// An empty database whose meta was wiped is simply initialised.
	path := filepath.Join(t.TempDir(), "usage.db")
	s := openAt(t, path, "inst-1", "secret-1", baseNow)
	s.db.Exec("DELETE FROM meta")
	s.Close()
	s = openAt(t, path, "inst-1", "secret-1", baseNow)
	defer s.Close()
	if s.KeyVersion() != 1 || s.KeyEffectiveFromMs() != 0 {
		t.Fatalf("empty reinit: ver=%d eff=%d", s.KeyVersion(), s.KeyEffectiveFromMs())
	}
}

// P2-12: a synced batch records last_sync_at even before the first status
// report; an all-rejected batch never advances it.
func TestIngestLastSyncOnlyWhenSynced(t *testing.T) {
	s := newStore(t)
	syncAt := baseNow.Add(time.Minute)
	s.SetNow(fixedClock(syncAt))
	ingest(t, s, "t1", "dev-a", mkEvent("first", "g1", baseNow.Add(-time.Minute), 1, 10, 5))
	rows, _ := s.TenantDeviceStatuses("t1")
	if len(rows) != 1 || rows[0].LastSyncAt != syncAt.Unix() || rows[0].CollectionState != usage.StatePartial || rows[0].StatusReportedAt != 0 {
		t.Fatalf("first batch before status: %+v", rows)
	}
	s.SetNow(fixedClock(syncAt.Add(time.Hour)))
	bad := mkEvent("bad", "nope", baseNow, 1, 10, 5)
	if resp := ingest(t, s, "t1", "dev-a", bad); len(resp.Rejected) != 1 {
		t.Fatalf("expected rejection: %+v", resp)
	}
	ingest(t, s, "t1", "dev-new", bad)
	rows, _ = s.TenantDeviceStatuses("t1")
	if len(rows) != 1 || rows[0].LastSyncAt != syncAt.Unix() {
		t.Fatalf("all-rejected batch advanced last_sync_at: %+v", rows)
	}
	// Duplicates still count as a successful sync.
	ingest(t, s, "t1", "dev-a", mkEvent("first", "g1", baseNow.Add(-time.Minute), 1, 10, 5))
	rows, _ = s.TenantDeviceStatuses("t1")
	if rows[0].LastSyncAt != syncAt.Add(time.Hour).Unix() {
		t.Fatalf("duplicate batch did not sync: %+v", rows)
	}
}

// P2-14: takeBatch caps the combined batch even when one queue is busy.
func TestTakeBatchBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	s := openAt(t, path, "inst-1", "secret-1", baseNow)
	defer s.Close()
	pct := 1.0
	for i := 0; i < quotaQueueCap; i++ {
		s.EnqueueQuotaSample(QuotaSample{AccountID: "a", SampledAt: 1, PrimaryPercent: &pct})
	}
	for i := 0; i < 10; i++ {
		s.EnqueueGrantActivity(GrantActivityRecord{GrantID: "g", Action: "a", AtMs: 1})
	}
	q, a := s.takeBatch(nil, nil)
	if len(q) > auxBatchMax || len(a) > auxBatchMax || len(q)+len(a) > auxBatchLimit {
		t.Fatalf("batch too large: quotas=%d acts=%d", len(q), len(a))
	}
	if len(a) != 10 || len(q) != auxBatchMax {
		t.Fatalf("batch: quotas=%d acts=%d", len(q), len(a))
	}
	q, a = s.takeBatch(nil, nil)
	if len(q) != quotaQueueCap-auxBatchMax || len(a) != 0 {
		t.Fatalf("second batch: quotas=%d acts=%d", len(q), len(a))
	}
}

func TestEarlyGrantClosureBoundsUsage(t *testing.T) {
	g := GrantAuth{StartsAt: 50, ClosedAt: 100, EndsAt: 500}
	if !withinGrant(g, 220000) || withinGrant(g, 220001) {
		t.Fatal("early closure must cap event time even before scheduled expiry")
	}
}

func TestSummaryDeviceCountersRespectEstimatedFilter(t *testing.T) {
	s := newStore(t)
	a := mkEvent("estimated", "g1", baseNow.Add(-time.Hour), usage.QualityObservedEstimated, 50, 5)
	a.Source = usage.SourceLegacyTokenCount
	b := a
	b.EID = eidOf("duplicate")
	ingest(t, s, "t1", "dev-a", a, b)
	ingest(t, s, "t1", "dev-b", b)
	a.Model = "gpt-4.1"
	ingest(t, s, "t1", "dev-a", a)
	for want, include := range []bool{false, true} {
		f := wideFilter()
		f.IncludeEstimated = include
		sum, err := s.TenantSummary("t1", f)
		if err != nil || sum.Estimated.EventCount != 2 || sum.Formal.EventCount != 0 || sum.ActiveDevices != want || sum.ConflictEvents != int64(want) || sum.PayloadConflicts != int64(want) {
			t.Fatalf("includeEstimated=%t: %+v %v", include, sum, err)
		}
	}
}

func TestReportSnapshotDuringLateIngest(t *testing.T) {
	s := newStore(t)
	f := wideFilter()
	f.By = ByModel
	at := baseNow.Add(-time.Hour)
	ingest(t, s, "t", "d", mkEvent("estimate", "g1", at, usage.QualityObservedEstimated, 40, 10))
	done := make(chan error, 1)
	go func() {
		for i := range 60 {
			e := mkEvent(fmt.Sprint(i), "g1", at, usage.QualityObservedHigh, 100, 5)
			e.Model = fmt.Sprintf("m%d", i%3)
			if _, err := s.IngestBatch("t", "d", usage.UsageBatchRequest{KeyVersion: s.KeyVersion(), Events: []usage.WireUsageEvent{e}}, defaultGrants()); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	for range 60 {
		r, err := s.TenantReport("t", f)
		if err != nil {
			t.Fatal(err)
		}
		var daily, groups UsageTotals
		add := func(a *UsageTotals, b UsageTotals) {
			a.add(tokenSums{n: b.EventCount, inp: b.Input, cached: b.CachedInput, cacheWrite: b.CacheWriteInput, outp: b.Output, reasoning: b.ReasoningOutput})
		}
		for _, p := range r.Daily {
			add(&daily, p.Formal)
		}
		for _, p := range r.Breakdown {
			add(&groups, p.Formal)
		}
		if daily != groups || daily != r.Summary.Formal || daily.CacheWriteInput != daily.EventCount*10 || r.Summary.Estimated.ObservedTotal != 50 {
			t.Fatal(r)
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := s.TenantReport("", f); !errors.Is(err, ErrTenantRequired) {
		t.Fatal(err)
	}
}

func TestReportTimeIndependentOfBatch(t *testing.T) {
	s := newStore(t)
	e := mkEvent("old", "g1", baseNow.Add(-time.Hour), 1, 10, 1)
	ingest(t, s, "t", "d", e)
	get := func() DeviceStatusRow {
		rows, err := s.TenantDeviceStatuses("t")
		if err != nil || len(rows) != 1 {
			t.Fatal(rows, err)
		}
		return rows[0]
	}
	if x := get(); x.StatusReportedAt != 0 || x.CollectionState == usage.StateActive {
		t.Fatal(x)
	}
	if err := s.UpsertDeviceStatus("t", "d", usage.UsageStatusRequest{State: usage.StateActive, CoveredSeconds24h: 900}, false); err != nil {
		t.Fatal(err)
	}
	s.SetNow(fixedClock(baseNow.Add(collectorTimeout)))
	ingest(t, s, "t", "d", e)
	ingest(t, s, "t", "d", mkEvent("new", "g1", baseNow, 1, 10, 1))
	if x := get(); x.StatusReportedAt != baseNow.Unix() || x.LastSyncAt != s.Now().Unix() || x.CollectionState != usage.StatePartial || x.CoveredSeconds24h != 900 {
		t.Fatal(x)
	}
}

func TestLegacyStatusMigrationDoesNotInventSampleTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	s := openAt(t, path, "inst", "secret", baseNow)
	if err := s.UpsertDeviceStatus("t", "d", usage.UsageStatusRequest{State: usage.StateActive, CoveredSeconds24h: 123}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("ALTER TABLE usage_device_status DROP COLUMN status_reported_at"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = openAt(t, path, "inst", "secret", baseNow)
	defer s.Close()
	rows, err := s.TenantDeviceStatuses("t")
	if err != nil || len(rows) != 1 || rows[0].StatusReportedAt != 0 || rows[0].LastSyncAt != baseNow.Unix() || rows[0].CoveredSeconds24h != 123 || rows[0].CollectionState != usage.StatePartial {
		t.Fatal(rows, err)
	}
}

// Every connection sorts in memory, also one that is opened later.
func TestTemporaryDataStaysInMemory(t *testing.T) {
	s := newStore(t)
	s.db.SetMaxIdleConns(0) // each query opens a connection of its own
	for range 3 {
		var got int
		if err := s.db.QueryRow("PRAGMA temp_store").Scan(&got); err != nil || got != 2 {
			t.Fatal(got, err)
		}
	}
	if opened := s.db.Stats().MaxIdleClosed; opened < 3 {
		t.Fatal("asked the same connection", opened)
	}
}
