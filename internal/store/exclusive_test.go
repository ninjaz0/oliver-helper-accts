package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

const demoExclusivePassword = "  fake-%$! Special @#?-  "
const demoExclusiveSeed = "JBSWY3DPEHPK3PXP"

func newExclusiveTest(t *testing.T, s *Store, email string) (ExclusiveCard, AccountUpsertInput) {
	t.Helper()
	id, err := s.CreateExclusive(ExclusiveInput{Line: email + "----" + demoExclusivePassword + "----" + demoExclusiveSeed, ValidDays: 7}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	card, err := s.Exclusive(id)
	if err != nil || card.Status != "pending" || card.CanAssign {
		t.Fatal(card.Status, err)
	}
	return card, AccountUpsertInput{
		Email: email, ChatGPTAccountID: "ws-" + id, ChatGPTUserID: "user-" + id, PlanType: "plus",
		Bundle:      vault.TokenBundle{ChatGPTAccountID: "ws-" + id, AccessToken: "demo-access-" + id, RefreshToken: "demo-refresh-" + id},
		ATExpiresAt: s.Now().Add(time.Hour).Unix(), SourceKind: "login", Actor: "platform",
	}
}

func loadExclusiveTest(t *testing.T, s *Store, id string) ExclusiveCard {
	t.Helper()
	a, err := s.Exclusive(id)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func exclusiveUser(t *testing.T, s *Store, name string) string {
	t.Helper()
	id, err := s.CreateTenant(TenantInput{UserKind: UserKindExclusive, Username: name, Name: name, Password: "example-pass-123"}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestExclusiveIntakeValidationAndIsolation(t *testing.T) {
	s := openTestStore(t)
	in := ExclusiveInput{Line: "demo@example.test----" + demoExclusivePassword + "----" + strings.ToLower(demoExclusiveSeed), ValidDays: 7}
	if strings.Contains(fmt.Sprintf("%v %+v %#v", in, in, in), demoExclusivePassword) {
		t.Fatal("input leaked via formatting")
	}
	parsed := in
	if err := parsed.validate(s.Now().Unix()); err != nil || parsed.Password != demoExclusivePassword || parsed.TOTPSecret != demoExclusiveSeed {
		t.Fatal("lossy parsing", err)
	}
	pasted := in
	pasted.Line += "\r\n"
	if err := pasted.validate(s.Now().Unix()); err != nil || pasted.Password != demoExclusivePassword {
		t.Fatal("spreadsheet row with a trailing line ending rejected", err)
	}
	for _, days := range []int64{-2, 1 << 62} {
		invalid := in
		invalid.ValidDays = days
		if _, err := s.CreateExclusive(invalid, "platform"); !errors.Is(err, ErrInvalid) {
			t.Fatalf("days=%d %v", days, err)
		}
	}
	for _, line := range []string{"", in.Line + "----extra", "invalid----password----" + demoExclusiveSeed, "demo@example.test----password----432100", "demo@example.test--------" + demoExclusiveSeed, in.Line + "\n" + in.Line} {
		if _, err := s.CreateExclusive(ExclusiveInput{Line: line, ValidDays: 3}, "platform"); !errors.Is(err, ErrInvalid) || strings.Contains(err.Error(), demoExclusivePassword) {
			t.Errorf("unsafe parse error %v", err)
		}
	}
	id, err := s.CreateExclusive(in, "platform")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.CreateExclusive(ExclusiveInput{Email: "DEMO@example.test", Password: "x----y", TOTPSecret: demoExclusiveSeed, ValidDays: 1}, "platform"); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate %v", err)
	}
	var sealed []byte
	if err = s.db.QueryRow("SELECT enc_profile FROM exclusive_accounts WHERE id=?", id).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	snap, err := s.BuildSnapshot("platform", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(snap)
	for _, secret := range []string{demoExclusivePassword, demoExclusiveSeed, strings.ToLower(demoExclusiveSeed)} {
		if strings.Contains(string(raw)+string(sealed), secret) {
			t.Fatal("unsafe profile in snapshot, audit or database")
		}
	}
	if len(snap.ExclusiveAccounts) != 1 || len(snap.Accounts) != 0 {
		t.Fatal("wrong table")
	}
	if _, _, _, err = s.UpsertAccount(AccountUpsertInput{Email: "DEMO@example.test"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("legacy flow bypass %v", err)
	}
	if err = s.DiscardExclusiveDraft(id, "platform"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err = s.UpsertAccount(AccountUpsertInput{Email: "DEMO@example.test"}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.CreateExclusive(in, "platform"); !errors.Is(err, ErrConflict) {
		t.Fatalf("accepted legacy account %v", err)
	}
	if _, err = s.CreateExclusive(ExclusiveInput{Email: "other@example.test", Password: "x----y", TOTPSecret: demoExclusiveSeed, ValidDays: 1}, "platform"); err != nil {
		t.Fatal(err)
	}
}

func TestExclusiveProfileOnlyMasterKeyRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "exclusive.db")
	key := make([]byte, 32)
	v, _ := vault.New(key)
	s, err := Open(path, v)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := newExclusiveTest(t, s, "only@example.test")
	if _, err = s.db.Exec("DELETE FROM meta WHERE key='vault_key_check'"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	key[0]++
	wrong, _ := vault.New(key)
	if bad, err := Open(path, wrong); !errors.Is(err, vault.ErrMasterKeyMismatch) {
		if bad != nil {
			bad.Close()
		}
		t.Fatalf("wrong key accepted after losing metadata: %v", err)
	}
	s, err = Open(path, v)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if loadExclusiveTest(t, s, a.ID).Status != "pending" {
		t.Fatal("lost draft")
	}
}

func TestExclusiveQuotaRules(t *testing.T) {
	now := time.Now().Unix()
	plus := QuotaSnapshot{HasPrimaryWindow: true, PrimaryWindowSeconds: 604800, PrimaryUsedPercent: 100,
		HasSecondaryWindow: true, SecondaryWindowSeconds: 18000, SecondaryUsedPercent: 0}
	q, reason := exclusiveWindows("plus", plus, now)
	if reason != "" || len(q) != 2 || q[0].Remaining != 100 || q[1].Remaining != 0 {
		t.Fatal(q, reason)
	}
	for _, p := range []string{"pro", "Pro_100", "Pro 200", "pro500", "prolite", "promax"} {
		w, msg := exclusiveWindows(ExclusivePlan(p), plus, now)
		if msg != "" || len(w) != 1 || w[0].Seconds != 604800 || w[0].Remaining != 0 {
			t.Fatal(p, w, msg)
		}
	}
	for _, change := range []func(*QuotaSnapshot){
		func(q *QuotaSnapshot) { q.HasPrimaryWindow = false }, func(q *QuotaSnapshot) { q.HasSecondaryWindow = false },
		func(q *QuotaSnapshot) { q.PrimaryUsedPercent = -1 }, func(q *QuotaSnapshot) { q.SecondaryUsedPercent = 100.01 },
		func(q *QuotaSnapshot) { q.PrimaryWindowSeconds = 18000 }, func(q *QuotaSnapshot) { q.SecondaryWindowSeconds = 300 },
		func(q *QuotaSnapshot) { q.SecondaryResetAt = FormatTime(now) }, func(q *QuotaSnapshot) { q.PrimaryResetAt = "invalid" },
	} {
		x := plus
		change(&x)
		if _, reason = exclusiveWindows("plus", x, now); reason == "" {
			t.Fatal("invalid window passed")
		}
	}
}

func TestExclusiveAllocationFreshnessScopeAndExpiry(t *testing.T) {
	s := openTestStore(t)
	now := time.Date(2026, 3, 28, 15, 0, 0, 750_000_000, time.UTC)
	s.SetClock(func() time.Time { return now })
	u, v := exclusiveUser(t, s, "alice"), exclusiveUser(t, s, "bob")
	a, in := newExclusiveTest(t, s, "alice@example.test")
	if err := s.AssignExclusive(a.ID, u, "x", "platform"); !errors.Is(err, ErrConflict) {
		t.Fatal("assigned draft")
	}
	bad := in
	bad.Email = "wrong@example.test"
	if err := s.SaveExclusiveLogin(a.ID, 0, bad); !errors.Is(err, ErrConflict) {
		t.Fatal("wrong identity", err)
	}
	bad = in
	bad.Bundle.RefreshToken = vault.PlaceholderRefreshToken
	if err := s.SaveExclusiveLogin(a.ID, 0, bad); !errors.Is(err, ErrInvalid) {
		t.Fatal("accepted AT-only", err)
	}
	if err := s.SaveExclusiveLogin(a.ID, 0, in); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveExclusiveLogin(a.ID, 0, in); !errors.Is(err, ErrConflict) {
		t.Fatal("replayed completion", err)
	}
	if err := s.DiscardExclusiveDraft(a.ID, "platform"); !errors.Is(err, ErrConflict) {
		t.Fatal("deleted authorized record", err)
	}
	if err := s.CheckAccountImport(AccountUpsertInput{Bundle: vault.TokenBundle{RefreshToken: in.Bundle.RefreshToken}}); !errors.Is(err, ErrConflict) {
		t.Fatal("forced import could rotate another account", err)
	}
	if _, _, _, err := s.UpsertAccount(AccountUpsertInput{Bundle: vault.TokenBundle{RefreshToken: in.Bundle.RefreshToken}}); !errors.Is(err, ErrConflict) {
		t.Fatal("direct legacy import", err)
	}
	partial := AccountUpsertInput{Bundle: vault.TokenBundle{ChatGPTAccountID: in.ChatGPTAccountID}}
	if err := s.CheckAccountImport(partial); !errors.Is(err, ErrConflict) {
		t.Fatal("legacy import lacked a confirmed distinct user", err)
	}
	if _, _, _, err := s.UpsertAccount(partial); !errors.Is(err, ErrConflict) {
		t.Fatal("direct legacy import of partial identity", err)
	}
	a = loadExclusiveTest(t, s, a.ID)
	probe := func(q QuotaSnapshot) ExclusiveCard {
		t.Helper()
		if _, err := s.SaveExclusiveQuota(a, "plus", q, "", false); err != nil {
			t.Fatal(err)
		}
		return loadExclusiveTest(t, s, a.ID)
	}
	if a.Status != "ready" || a.EndsAt != "" || a.ServiceDays != 7 {
		t.Fatal("a saved login did not put the card in stock", a.Status, a.EndsAt)
	}
	if !probe(QuotaSnapshot{Allowed: true}).CanAssign {
		t.Fatal("a missing reading blocked the card")
	}
	complete := QuotaSnapshot{HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, PrimaryUsedPercent: 100, HasSecondaryWindow: true, SecondaryWindowSeconds: 604800}
	first := probe(complete)
	if !first.CanAssign || first.Quota[0].Remaining != 0 {
		t.Fatal("exhausted should be assignable")
	}
	// An access token that lapsed has to be renewed first.
	now = now.Add(2 * time.Hour)
	if err := s.AssignExclusive(a.ID, u, "", "platform"); !errors.Is(err, ErrConflict) || loadExclusiveTest(t, s, a.ID).Status != "renewing" {
		t.Fatal("assigned a lapsed login")
	}
	now = now.Add(-2 * time.Hour)
	complete.PrimaryResetAt = FormatTime(now.Add(time.Second).Unix())
	next := probe(complete)
	now = now.Add(time.Second)
	if after := loadExclusiveTest(t, s, a.ID); !after.CanAssign || len(after.Quota) != 1 || after.Quota[0].Seconds != 604800 {
		t.Fatal("only the reset window should be hidden")
	}
	complete.PrimaryResetAt = ""
	next = probe(complete)
	var success atomic.Int32
	var wg sync.WaitGroup
	for _, tenant := range []string{u, v} {
		wg.Go(func() {
			err := s.AssignExclusive(a.ID, tenant, next.SampleID, "platform")
			if err == nil {
				success.Add(1)
			} else if !errors.Is(err, ErrConflict) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if success.Load() != 1 {
		t.Fatal("allocation race", success.Load())
	}
	owner := loadExclusiveTest(t, s, a.ID).TenantID
	if owner == v {
		u, v = v, u
	}
	if err := s.AssignExclusive(a.ID, u, next.SampleID, "platform"); err != nil {
		t.Fatal("idempotent retry", err)
	}
	count := func(user string, expected int) {
		t.Helper()
		snap, err := s.BuildSnapshot("tenant", user, "", nil)
		if err != nil || len(snap.ExclusiveAccounts) != expected || len(snap.Accounts) != 0 {
			t.Fatalf("scope %s expected %d got %d, %v", user, expected, len(snap.ExclusiveAccounts), err)
		}
		if asOf, err := time.Parse(time.RFC3339Nano, snap.ServerTime); err != nil || asOf.UnixMilli() != now.UnixMilli() {
			t.Fatalf("snapshot clock lost precision: got %q, want %v", snap.ServerTime, now)
		}
		data, _ := json.Marshal(snap)
		for _, value := range []string{in.Bundle.RefreshToken, in.Bundle.AccessToken, in.ChatGPTUserID, demoExclusivePassword, demoExclusiveSeed, next.SampleID} {
			if strings.Contains(string(data), value) {
				t.Fatal("credential or proof leaked")
			}
		}
		if expected == 0 && strings.Contains(string(data), in.Email) {
			t.Fatal("inactive card still displayed")
		}
	}
	count(u, 1)
	count(v, 0)
	pool, err := s.CreatePool("legacy", "", nil, "platform")
	if err != nil {
		t.Fatal(err)
	}
	update := TenantInput{Name: "renamed", MaxDevices: 3, MaxSharedGrants: 1, PoolIDs: []string{pool}}
	if err := s.UpdateTenant(u, update, "platform"); !errors.Is(err, ErrConflict) {
		t.Fatal("pool added to exclusive user", err)
	}
	update.PoolIDs = nil
	admin := true
	update.IsAdmin = &admin
	if err := s.UpdateTenant(u, update, "platform"); !errors.Is(err, ErrConflict) {
		t.Fatal("exclusive owner promoted to admin", err)
	}
	update.IsAdmin = nil
	if err := s.UpdateTenant(u, update, "platform"); err != nil {
		t.Fatal("unrelated user update failed or pool update was not rolled back", err)
	}
	direct := GrantTerm{ForceDirect: true, Minutes: 30}
	if _, _, err := resolveGrantTermTx(s.db, u, "legacy", "", direct, now.Unix()); !errors.Is(err, ErrConflict) {
		t.Fatal("legacy force-direct grant accepted", err)
	}
	if _, err := s.SaveExclusiveQuota(a, "", QuotaSnapshot{}, "暂不能读取", false); err != nil {
		t.Fatal(err)
	}
	count(u, 1)
	second, other := newExclusiveTest(t, s, "next@example.test")
	if err := s.SaveExclusiveLogin(second.ID, 0, other); err != nil {
		t.Fatal(err)
	}
	second = loadExclusiveTest(t, s, second.ID)
	if _, err := s.SaveExclusiveQuota(second, "plus", complete, "", false); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if err := s.AssignExclusive(second.ID, u, loadExclusiveTest(t, s, second.ID).SampleID, "platform"); err != nil {
		t.Fatal(err)
	}
	count(u, 2)
	ends, _ := time.Parse(time.RFC3339, loadExclusiveTest(t, s, a.ID).EndsAt)
	if ends.Sub(now.Add(-time.Minute).Truncate(time.Second)) != 7*24*time.Hour {
		t.Fatal("service did not start at delivery", ends)
	}
	now = ends
	count(u, 1)
	if loadExclusiveTest(t, s, a.ID).Status != "expired" {
		t.Fatal("exact cutoff missed")
	}
	if _, err := s.ExclusiveTokens(a); !errors.Is(err, ErrConflict) {
		t.Fatal("expired login accessible", err)
	}
	if _, err := s.SaveExclusiveQuota(a, "plus", complete, "", false); !errors.Is(err, ErrGenerationConflict) {
		t.Fatal("late response revived expired card", err)
	}
	now = now.Add(2 * time.Minute)
	if _, _, err := resolveGrantTermTx(s.db, u, "legacy", "", direct, now.Unix()); !errors.Is(err, ErrConflict) {
		t.Fatal("expiry must not enable legacy grants", err)
	}
	update.UserKind = UserKindPool
	update.IsAdmin = &admin
	if err := s.UpdateTenant(u, update, "platform"); err != nil {
		t.Fatal("expired assignments blocked user promotion", err)
	}
}

func TestExclusiveAssignedResetAndNextProbe(t *testing.T) {
	s := openTestStore(t)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	s.SetClock(func() time.Time { return now })
	u := exclusiveUser(t, s, "single-owner")
	a, in := newExclusiveTest(t, s, "assigned@example.test")
	if err := s.SaveExclusiveLogin(a.ID, 0, in); err != nil {
		t.Fatal(err)
	}
	a = loadExclusiveTest(t, s, a.ID)
	q := QuotaSnapshot{HasPrimaryWindow: true, PrimaryUsedPercent: 100, PrimaryWindowSeconds: 18000, PrimaryResetAt: FormatTime(now.Add(30 * time.Second).Unix()), HasSecondaryWindow: true, SecondaryWindowSeconds: 604800, SecondaryUsedPercent: 35}
	if _, err := s.SaveExclusiveQuota(a, "plus", q, "", false); err != nil {
		t.Fatal(err)
	}
	a = loadExclusiveTest(t, s, a.ID)
	if err := s.AssignExclusive(a.ID, u, a.SampleID, "platform"); err != nil {
		t.Fatal(err)
	}
	due := func(want int) {
		t.Helper()
		ids, err := s.ExclusiveDue(60, 600)
		if err != nil || len(ids) != want {
			t.Fatalf("want %d probes, got %d (%v)", want, len(ids), err)
		}
	}
	due(0)
	now = now.Add(30 * time.Second)
	due(1)
	after := loadExclusiveTest(t, s, a.ID)
	if after.Status != "assigned" || after.CanAssign || after.QuotaError == "" || len(after.Quota) != 1 || after.Quota[0].Seconds != 604800 {
		t.Fatal("a reset must affect only the reset window")
	}
	if _, err := s.SaveExclusiveQuota(after, "plus", QuotaSnapshot{}, "读取暂不可用", false); err != nil {
		t.Fatal(err)
	}
	due(0)
	after = loadExclusiveTest(t, s, a.ID)
	if after.Status != "assigned" || after.QuotaUpdatedAt != a.QuotaUpdatedAt || len(after.Quota) != 1 || after.Quota[0].Remaining != 65 {
		t.Fatal("transient failure changed assignment or discarded a still valid window")
	}
	now = now.Add(120 * time.Second)
	due(1)
}
