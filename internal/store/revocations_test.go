package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func checkDeletionFiles(t *testing.T, path string, absent ...[]byte) {
	t.Helper()
	for _, suffix := range []string{"", "-wal"} {
		raw, err := os.ReadFile(path + suffix)
		if suffix == "-wal" && os.IsNotExist(err) {
			continue
		}
		deletionOK(t, err)
		for i, b := range absent {
			if len(b) == 0 || bytes.Contains(raw, b) {
				t.Fatalf("sensitive marker %d still present in database%s", i, suffix)
			}
		}
	}
}

func TestRevocationDurableRetryAndErasure(t *testing.T) {
	v, err := vault.New(bytes.Repeat([]byte{8}, 32))
	deletionOK(t, err)
	path := filepath.Join(t.TempDir(), "deletion.db")
	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	reopen := func() *Store {
		s, err := Open(path, v)
		deletionOK(t, err)
		t.Cleanup(func() { s.Close() })
		s.SetClock(func() time.Time { return now })
		return s
	}
	s := reopen()
	const proxy = "http://proxy-user:fixture-proxy-pass@proxy.invalid:8080"
	in := AccountUpsertInput{
		Email: "retired@example.test", ChatGPTAccountID: "workspace-one", ChatGPTUserID: "identity", ProxyURL: proxy,
		Bundle: vault.TokenBundle{AccessToken: "simulated-access-token", RefreshToken: "simulated-refresh-token", ChatGPTAccountID: "workspace-one"},
	}
	id, _, _, err := s.UpsertAccount(in)
	deletionOK(t, err)
	var bundle, sealed []byte
	deletionOK(t, s.db.QueryRow("SELECT enc_tokens FROM accounts WHERE id=?", id).Scan(&bundle))
	r := deleteForTest(t, s, id)
	if r.RevokeStatus != "pending" {
		t.Fatal(r.RevokeStatus)
	}
	deletionOK(t, s.db.QueryRow("SELECT enc_payload FROM token_revocations").Scan(&sealed))
	if _, err := v.Decrypt(id, sealed); err == nil {
		t.Fatal("logout payload was usable as an account")
	}
	if _, _, err := v.OpenRevocation("wrong-job", sealed); err == nil {
		t.Fatal("payload not tied to job")
	}
	checkDeletionFiles(t, path, bundle, []byte(proxy), []byte(in.Bundle.RefreshToken))
	if !errors.Is(s.CheckAccountImport(in), errRevokedLogin) {
		t.Fatal("accepted a login while retiring it")
	}
	calls := 0
	attempt := func(ctx context.Context, token, p string) error {
		calls++
		if token != in.Bundle.RefreshToken || p != proxy {
			t.Fatal("wrong token or proxy")
		}
		// This store has one SQLite connection. The worker may not hold it during network I/O.
		var n int
		deletionOK(t, s.db.QueryRowContext(ctx, "SELECT count(*) FROM account_deletions").Scan(&n))
		if n != 1 {
			t.Fatal("job ran before commit")
		}
		if calls == 1 {
			return errors.New("simulated-upstream-secret")
		}
		return nil
	}
	run := func(want bool) {
		t.Helper()
		did, err := s.ProcessRevocation(t.Context(), attempt)
		deletionOK(t, err)
		if did != want {
			t.Fatalf("worker progress %t, want %t", did, want)
		}
	}
	run(true)
	run(false)
	page, err := s.ListAccountDeletions(0, 10, false)
	deletionOK(t, err)
	raw, err := json.Marshal(page)
	deletionOK(t, err)
	if page.Attention != 1 || page.Records[0].RevokeStatus != "retry" || bytes.Contains(raw, []byte("simulated-")) || bytes.Contains(raw, []byte("proxy.invalid")) {
		t.Fatal("incorrect history or sensitive data exposed")
	}
	deletionOK(t, s.Close())
	s = reopen()
	now = now.Add(29 * time.Second)
	run(false)
	now = now.Add(time.Second)
	run(true)
	run(false)
	if calls != 2 {
		t.Fatal("unexpected retry count", calls)
	}
	deletionCount(t, s, 1, "SELECT count(*) FROM token_revocations WHERE enc_payload IS NULL AND state='accepted' AND attempts=2")
	checkDeletionFiles(t, path, sealed, bundle, []byte(proxy), []byte(in.Bundle.RefreshToken), []byte("simulated-upstream-secret"))
	if !errors.Is(s.CheckAccountImport(in), errRevokedLogin) {
		t.Fatal("accepted retired login after logout")
	}
	if _, _, _, err = s.UpsertAccount(in); !errors.Is(err, errRevokedLogin) {
		t.Fatal("write guard", err)
	}
	deletionOK(t, s.Close())
	s = reopen()
	run(false)
	page, err = s.ListAccountDeletions(0, 1, false)
	deletionOK(t, err)
	if page.Attention != 0 || page.Records[0].RevokeStatus != "accepted" || page.Records[0].ID != id {
		t.Fatal(page)
	}
}

func TestRevocationOptOutUnavailableAndExpiry(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	id := f.account("skip", GrantShare)
	p, err := s.PreviewAccountDeletion(id)
	deletionOK(t, err)
	no := false
	r, err := s.ConfirmAccountDeletion(id, "platform", DeletionInput{ImpactVersion: p.ImpactVersion, RevokeUpstream: &no})
	deletionOK(t, err)
	if r.RevokeStatus != "skipped" {
		t.Fatal(r)
	}
	again, err := s.ConfirmAccountDeletion(id, "platform", DeletionInput{ImpactVersion: p.ImpactVersion})
	deletionOK(t, err)
	if !again.Replayed || again.RevokeStatus != "skipped" {
		t.Fatal("replay changed consent")
	}
	queued, err := s.QueueDeletedRotation(id, 1, "cg-skip", "u-skip", "synthetic-rotated", "")
	if err != nil || queued {
		t.Fatal("queued despite opt-out", err)
	}
	id = f.account("unavailable", GrantShare)
	_, err = s.db.Exec("UPDATE accounts SET has_refresh_token=0,rt_fingerprint='' WHERE id=?", id)
	deletionOK(t, err)
	if deleteForTest(t, s, id).RevokeStatus != "unavailable" {
		t.Fatal("missing login reported pending")
	}
	id = f.account("damaged", GrantShare)
	_, err = s.db.Exec("UPDATE accounts SET enc_tokens=x'0000' WHERE id=?", id)
	deletionOK(t, err)
	if deleteForTest(t, s, id).RevokeStatus != "failed" {
		t.Fatal("corrupt login did not report failure")
	}
	deletionCount(t, s, 0, "SELECT count(*) FROM token_revocations")
	id = f.account("expire", GrantShare)
	deleteForTest(t, s, id)
	calls := 0
	fail := func(context.Context, string, string) error { calls++; return errors.New("timeout") }
	did, err := s.ProcessRevocation(t.Context(), fail)
	if err != nil || !did {
		t.Fatal(err)
	}
	f.now = f.now.Add(24 * time.Hour)
	did, err = s.ProcessRevocation(t.Context(), fail)
	if err != nil || !did || calls != 1 {
		t.Fatal("called upstream outside retention window", err, calls)
	}
	deletionCount(t, s, 1, "SELECT count(*) FROM token_revocations WHERE enc_payload IS NULL AND state='failed'")
	page, err := s.ListAccountDeletions(0, 2, false)
	if err != nil || page.Attention != 2 || page.Total != 4 || len(page.Records) != 2 {
		t.Fatal(page, err)
	}
	attention, err := s.ListAccountDeletions(0, 25, true)
	if err != nil || attention.Total != 2 || len(attention.Records) != 2 || attention.Records[0].RevokeStatus != "failed" || attention.Records[1].RevokeStatus != "failed" {
		t.Fatal("failed jobs missing from attention filter", err)
	}
	if mustSnap(t, s, "platform", "").Summary.DeletionAttention != 2 {
		t.Fatal("failed jobs missing from admin summary")
	}
	if mustSnap(t, s, "tenant", f.tenant("private")).Summary.DeletionAttention != 0 {
		t.Fatal("platform deletion totals leaked into tenant summary")
	}
	queued, err = s.QueueDeletedRotation(id, 1, "cg-expire", "u-expire", "late", "")
	if err != nil || queued {
		t.Fatal("extended retention window")
	}
}

func TestRevocationOnlyForMatchingServerRotation(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	id := f.account("old", GrantShare)
	f.account("live", GrantShare)
	deleteForTest(t, s, id)
	try := func(gen int64, workspace, user, token string, want bool) {
		t.Helper()
		queued, err := s.QueueDeletedRotation(id, gen, workspace, user, token, "")
		if err != nil || queued != want {
			t.Fatalf("queue=%v, expected %v (%v)", queued, want, err)
		}
	}
	try(1, "cg-other", "u-old", "different", false)
	try(1, "cg-old", "u-other", "different", false)
	try(1, "cg-old", "u-old", "rt-live", false)
	try(1, "cg-old", "u-old", "rt-old", false)
	try(2, "cg-old", "u-old", "different", false)
	try(1, "cg-old", "u-old", "rotated", true)
	try(1, "cg-old", "u-old", "rotated", false)
	for _, want := range []string{"pending", "accepted"} {
		did, err := s.ProcessRevocation(t.Context(), func(context.Context, string, string) error { return nil })
		if !did || err != nil {
			t.Fatal(err)
		}
		page, err := s.ListAccountDeletions(0, 10, false)
		if err != nil || page.Records[0].RevokeStatus != want {
			t.Fatal(page, err)
		}
	}
	deletionCount(t, s, 2, "SELECT count(*) FROM token_revocations WHERE enc_payload IS NULL")
}
