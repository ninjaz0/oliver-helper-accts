package store

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func TestImportReceiptsLifecycleAndActorIsolation(t *testing.T) {
	s := openTestStore(t)
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }

	items, existed, err := s.ReserveImportBatch("admin:alice", "batch-1", 2)
	if err != nil || existed || len(items) != 2 {
		t.Fatalf("reserve failed: items=%v existed=%v err=%v", items, existed, err)
	}
	if err := s.MarkImportItem("admin:alice", "batch-1", 0, ImportReceiptCommitted, "acc_1", "ok"); err != nil {
		t.Fatalf("mark committed: %v", err)
	}
	if err := s.MarkImportItem("admin:alice", "batch-1", 1, ImportReceiptFailed, "", "invalid_grant"); err != nil {
		t.Fatalf("mark failed: %v", err)
	}

	// Same actor & count returns existing receipts idempotently.
	again, existed, err := s.ReserveImportBatch("admin:alice", "batch-1", 2)
	if err != nil || !existed || again[0].Status != ImportReceiptCommitted || again[1].Status != ImportReceiptFailed {
		t.Fatalf("idempotent reserve mismatch: again=%v existed=%v err=%v", again, existed, err)
	}
	// Different count conflicts.
	if _, _, err := s.ReserveImportBatch("admin:alice", "batch-1", 3); !errors.Is(err, ErrConflict) || DenialCode(err) != "import_batch_conflict" {
		t.Fatalf("expected conflict on mismatched count, got %v", err)
	}
	// Different actor cannot read alice's batch.
	if _, err := s.GetImportBatch("admin:bob", "batch-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected actor isolation ErrNotFound, got %v", err)
	}

	// Pending batch is not pruned; finalized batch older than 7 days is pruned.
	if _, _, err := s.ReserveImportBatch("admin:bob", "batch-pending", 1); err != nil {
		t.Fatalf("reserve pending: %v", err)
	}
	s.now = func() time.Time { return now.Add(8 * 24 * time.Hour) }
	pruned, err := s.PruneImportReceipts(7 * 86400)
	if err != nil || pruned != 2 {
		t.Fatalf("expected 2 pruned rows, got %d err=%v", pruned, err)
	}
	if _, err := s.GetImportBatch("admin:alice", "batch-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected pruned batch gone, got %v", err)
	}
	if got, err := s.GetImportBatch("admin:bob", "batch-pending"); err != nil || len(got) != 1 {
		t.Fatalf("expected pending batch retained, got %v err=%v", got, err)
	}
}

func TestExclusiveConfirmExpiresAtAndConflictCodes(t *testing.T) {
	s := openTestStore(t)
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }

	exclID, err := s.CreateExclusive(ExclusiveInput{
		Email:      "excl@example.com",
		Password:   "pw-secret",
		TOTPSecret: "JBSWY3DPEHPK3PXP",
		ValidDays:  30,
	}, "admin:alice")
	if err != nil {
		t.Fatalf("CreateExclusive: %v", err)
	}
	// Save login whose AT expires 45s from now (earlier than 60s sample TTL).
	if err := s.SaveExclusiveLogin(exclID, 0, AccountUpsertInput{
		Email:            "excl@example.com",
		ChatGPTAccountID: "cgpt-1",
		ChatGPTUserID:    "usr-1",
		PlanType:         "plus",
		ATExpiresAt:      now.Add(45 * time.Second).Unix(),
		Bundle:           vault.TokenBundle{AccessToken: "at", RefreshToken: "rt-excl-1", ChatGPTAccountID: "cgpt-1"},
	}); err != nil {
		t.Fatalf("SaveExclusiveLogin: %v", err)
	}
	card, err := s.Exclusive(exclID)
	if err != nil {
		t.Fatalf("Exclusive: %v", err)
	}
	ok, err := s.SaveExclusiveQuota(card, "plus", QuotaSnapshot{
		HasPrimaryWindow:       true,
		PrimaryWindowSeconds:   18000,
		PrimaryUsedPercent:     10,
		PrimaryResetAt:         FormatTime(now.Add(2 * time.Hour).Unix()),
		HasSecondaryWindow:     true,
		SecondaryWindowSeconds: 604800,
		SecondaryUsedPercent:   5,
		SecondaryResetAt:       FormatTime(now.Add(24 * time.Hour).Unix()),
	}, "", false)
	if err != nil || !ok {
		t.Fatalf("SaveExclusiveQuota: ok=%v err=%v", ok, err)
	}
	ready, err := s.Exclusive(exclID)
	if err != nil || !ready.CanAssign {
		t.Fatalf("expected ready card, got %+v err=%v", ready, err)
	}
	wantDeadline := FormatTime(now.Add(45 * time.Second).Unix())
	if ready.ConfirmExpiresAt != wantDeadline {
		t.Fatalf("ConfirmExpiresAt = %q, want %q", ready.ConfirmExpiresAt, wantDeadline)
	}
	// Non-eligible tenant yields structured tenant_ineligible code.
	err = s.AssignExclusive(exclID, "tnt_missing", ready.SampleID, "admin:alice")
	if !errors.Is(err, ErrConflict) || DenialCode(err) != "tenant_ineligible" {
		t.Fatalf("expected tenant_ineligible, got %v (code=%q)", err, DenialCode(err))
	}
	// Eligible exclusive tenant with wrong sampleID yields sample_changed.
	tntID, err := s.CreateTenant(TenantInput{
		Name:     "Excl User",
		Username: "exclu",
		Password: "secret-password-123",
		UserKind: UserKindExclusive,
	}, "admin:alice")
	if err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}
	err = s.AssignExclusive(exclID, tntID, "wrong-sample", "admin:alice")
	if !errors.Is(err, ErrConflict) || DenialCode(err) != "sample_changed" {
		t.Fatalf("expected sample_changed, got %v (code=%q)", err, DenialCode(err))
	}
	if err := s.AssignExclusive(exclID, tntID, ready.SampleID, "admin:alice"); err != nil {
		t.Fatalf("AssignExclusive: %v", err)
	}
	// Tenant snapshot must omit ConfirmExpiresAt and show selected (not confirmed) for never-acked device.
	dev := registerTestDevice(t, s, tntID)
	snap, err := s.BuildSnapshot("tenant", tntID, "", func(string) bool { return false })
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(snap.ExclusiveAccounts) != 1 || snap.ExclusiveAccounts[0].ConfirmExpiresAt != "" {
		t.Fatalf("tenant snapshot leaked confirmExpiresAt: %+v", snap.ExclusiveAccounts)
	}
	if len(snap.Devices) != 1 || snap.Devices[0].ID != dev.ID || snap.Devices[0].ExclusiveDeliveryState != "selected" {
		t.Fatalf("expected exclusiveDeliveryState=selected for unconfirmed device, got %+v", snap.Devices)
	}
}

func TestImportReceiptsSettleAfterRestart(t *testing.T) {
	s := newPoolFixture(t).st
	for _, batch := range []string{"middle", "first"} {
		if _, _, err := s.ReserveImportBatch("admin", batch, 4); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.MarkImportItem("admin", "middle", 1, ImportReceiptCommitted, "acc", ""); err != nil {
		t.Fatal(err)
	}
	for range 2 { // a second start changes nothing
		if err := s.initialize(); err != nil {
			t.Fatal(err)
		}
	}
	for batch, want := range map[string]string{
		// Item 0 lost its record although item 1 completed after it.
		"middle": "interrupted committed interrupted unknown",
		"first":  "interrupted unknown unknown unknown",
	} {
		items, err := s.GetImportBatch("admin", batch)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, it := range items {
			got = append(got, it.Status)
		}
		if strings.Join(got, " ") != want {
			t.Fatalf("%s: %v, want %s", batch, got, want)
		}
	}
}

// Development databases have the table without the interrupted status.
func TestImportReceiptsReplaceDevelopmentTable(t *testing.T) {
	s := newPoolFixture(t).st
	var ddl string
	if err := s.db.QueryRow(`SELECT sql FROM sqlite_master WHERE name='import_receipts'`).Scan(&ddl); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`DROP TABLE import_receipts;` + strings.Replace(ddl, ",'interrupted'", "", 1)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ReserveImportBatch("admin", "old", 2); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.initialize(); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := s.ReserveImportBatch("admin", "new", 1); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkImportItem("admin", "new", 0, ImportReceiptInterrupted, "", ""); err != nil {
		t.Fatal(err)
	}
}
