package scheduler

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func TestDeleteDuringServerRefresh(t *testing.T) {
	for _, test := range []struct {
		name, user string
		revoke     bool
		jobs       int
	}{
		{"matching", "synthetic-user", true, 2},
		{"mismatch", "different-user", true, 1},
		{"opt-out", "synthetic-user", false, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			c, _, _ := newTestCoordinator(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/oauth/token" {
					t.Errorf("unexpected path %s", r.URL.Path)
					w.WriteHeader(500)
					return
				}
				close(started)
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				claims, _ := json.Marshal(map[string]any{"https://api.openai.com/auth": map[string]any{
					"chatgpt_account_id": "retiring", "chatgpt_user_id": test.user,
				}})
				fake := "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".test"
				json.NewEncoder(w).Encode(map[string]any{"access_token": fake, "refresh_token": "synthetic-after", "expires_in": 3600})
			})
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}()
			id, _, _, err := c.store.UpsertAccount(store.AccountUpsertInput{
				Email: "synthetic@example.test", ChatGPTAccountID: "retiring", ChatGPTUserID: "synthetic-user",
				Bundle: vault.TokenBundle{AccessToken: "test", RefreshToken: "synthetic-before", ChatGPTAccountID: "retiring"},
			})
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, _, err := c.RefreshAccount(t.Context(), id, "test")
				done <- err
			}()
			select {
			case <-started:
			case err := <-done:
				t.Fatal("refresh ended too soon", err)
			case <-time.After(3 * time.Second):
				t.Fatal("refresh did not reach fixture")
			}
			p, err := c.store.PreviewAccountDeletion(id)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = c.store.ConfirmAccountDeletion(id, "platform", store.DeletionInput{ImpactVersion: p.ImpactVersion, RevokeUpstream: &test.revoke}); err != nil {
				t.Fatal(err)
			}
			if _, err = c.store.GetAccount(id); !errors.Is(err, store.ErrAccountDeleted) {
				t.Fatal("deletion did not take effect during I/O", err)
			}
			calls := map[string]int{}
			run := func() {
				t.Helper()
				for {
					did, err := c.store.ProcessRevocation(t.Context(), func(ctx context.Context, token, proxy string) error { calls[token]++; return nil })
					if err != nil {
						t.Fatal(err)
					}
					if !did {
						return
					}
				}
			}
			run() // the first logout can finish before the held response
			close(release)
			if err := <-done; !errors.Is(err, store.ErrGenerationConflict) {
				t.Fatal("stale response committed", err)
			}
			run()
			if len(calls) != test.jobs || (test.revoke && calls["synthetic-before"] != 1) || (test.jobs == 2 && calls["synthetic-after"] != 1) {
				t.Fatal("incorrect logout scope", len(calls))
			}
			if _, err = c.store.GetAccount(id); !errors.Is(err, store.ErrAccountDeleted) {
				t.Fatal("account returned to inventory", err)
			}
		})
	}
}

func deleteWithPreview(s *store.Store, id string) error {
	preview, err := s.PreviewAccountDeletion(id)
	if err != nil {
		return err
	}
	_, err = s.ConfirmAccountDeletion(id, "platform", store.DeletionInput{ImpactVersion: preview.ImpactVersion})
	return err
}

func TestLateQuotaResponseDoesNotReportSuccess(t *testing.T) {
	f := newHealthFixture(t)
	id := f.account("retire", "fixture", store.GrantShare, "plus")
	started, release := make(chan struct{}), make(chan struct{})
	f.set(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-release:
			usageOK("plus", 12)(w, r)
		case <-r.Context().Done():
		}
	}, nil, nil)
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	done := make(chan error, 1)
	go func() { _, err := f.coord.CheckAccountUsage(t.Context(), id); done <- err }()
	select {
	case <-started:
	case err := <-done:
		t.Fatal("early return", err)
	case <-time.After(3 * time.Second):
		t.Fatal("quota query did not reach fixture")
	}
	if err := deleteWithPreview(f.st, id); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; !errors.Is(err, store.ErrAccountDeleted) {
		t.Fatal("quota sample incorrectly reported as saved", err)
	}
}

func TestForcedImportRechecksSourceRevocationAndQueuesManagedRotation(t *testing.T) {
	t.Run("reauth_queues_rotated_token_on_delete", func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		c, _, _ := newTestCoordinator(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/oauth/token" {
				t.Errorf("unexpected path %s", r.URL.Path)
				w.WriteHeader(500)
				return
			}
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			claims, _ := json.Marshal(map[string]any{"https://api.openai.com/auth": map[string]any{
				"chatgpt_account_id": "retiring-imp", "chatgpt_user_id": "imp-user",
			}})
			fake := "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".test"
			json.NewEncoder(w).Encode(map[string]any{"access_token": fake, "refresh_token": "imp-after", "expires_in": 3600})
		})
		defer func() {
			select {
			case <-release:
			default:
				close(release)
			}
		}()
		id, _, _, err := c.store.UpsertAccount(store.AccountUpsertInput{
			Email: "imp@example.test", ChatGPTAccountID: "retiring-imp", ChatGPTUserID: "imp-user",
			Bundle: vault.TokenBundle{AccessToken: "test", RefreshToken: "imp-before", ChatGPTAccountID: "retiring-imp"},
		})
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, _, _, err := c.UpsertReauthAccount(store.AccountUpsertInput{
				ReauthAccountID: id, SourceKind: "import", ForceRefresh: true, Actor: "platform",
				Email: "imp@example.test", ChatGPTAccountID: "retiring-imp", ChatGPTUserID: "imp-user",
				Bundle: vault.TokenBundle{AccessToken: "test", RefreshToken: "imp-before", ChatGPTAccountID: "retiring-imp"},
			})
			done <- err
		}()
		select {
		case <-started:
		case err := <-done:
			t.Fatal("import ended early", err)
		case <-time.After(3 * time.Second):
			t.Fatal("import did not reach fixture")
		}
		p, err := c.store.PreviewAccountDeletion(id)
		if err != nil {
			t.Fatal(err)
		}
		revoke := true
		if _, err := c.store.ConfirmAccountDeletion(id, "platform", store.DeletionInput{ImpactVersion: p.ImpactVersion, RevokeUpstream: &revoke}); err != nil {
			t.Fatal(err)
		}
		close(release)
		if err := <-done; err == nil {
			t.Fatal("forced reauth succeeded on deleted account")
		}
		revoked := map[string]int{}
		for {
			did, err := c.store.ProcessRevocation(t.Context(), func(ctx context.Context, token, proxy string) error {
				revoked[token]++
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if !did {
				break
			}
		}
		if revoked["imp-before"] != 1 || revoked["imp-after"] != 1 {
			t.Fatalf("expected both original and rotated tokens revoked, got %+v", revoked)
		}
	})

	t.Run("reauth_preserves_rotation_on_concurrent_label_edit_with_guard", func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		c, _, _ := newTestCoordinator(t, func(w http.ResponseWriter, r *http.Request) {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			claims, _ := json.Marshal(map[string]any{"https://api.openai.com/auth": map[string]any{
				"chatgpt_account_id": "keep-imp", "chatgpt_user_id": "keep-user",
			}})
			fake := "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".test"
			json.NewEncoder(w).Encode(map[string]any{"access_token": fake, "refresh_token": "keep-rt-after", "expires_in": 3600})
		})
		defer func() {
			select {
			case <-release:
			default:
				close(release)
			}
		}()
		if err := c.store.CreateSession("adm-1", "platform", "", time.Hour); err != nil {
			t.Fatal(err)
		}
		id, _, _, err := c.store.UpsertAccount(store.AccountUpsertInput{
			Label: "orig-label", Email: "keep@example.test", ChatGPTAccountID: "keep-imp", ChatGPTUserID: "keep-user",
			Bundle: vault.TokenBundle{AccessToken: "test", RefreshToken: "keep-rt-before", ChatGPTAccountID: "keep-imp"},
		})
		if err != nil {
			t.Fatal(err)
		}
		origAcc, err := c.store.GetAccount(id)
		if err != nil {
			t.Fatal(err)
		}
		guard := store.NewLoginGuard("adm-1", origAcc)
		done := make(chan error, 1)
		go func() {
			_, _, _, err := c.UpsertReauthAccount(store.AccountUpsertInput{
				Login: &guard, ReauthAccountID: id, Label: "stale-label", SourceKind: "import", ForceRefresh: true, Actor: "platform",
				Email: "keep@example.test", ChatGPTAccountID: "keep-imp", ChatGPTUserID: "keep-user",
				Bundle: vault.TokenBundle{AccessToken: "test", RefreshToken: "keep-rt-before", ChatGPTAccountID: "keep-imp"},
			})
			done <- err
		}()
		select {
		case <-started:
		case err := <-done:
			t.Fatal("import ended early", err)
		case <-time.After(3 * time.Second):
			t.Fatal("import did not reach fixture")
		}
		// Concurrent metadata edit while refresh is in flight.
		if err := c.store.UpdateAccountMeta(id, "concurrent-label", "", 5, nil, "platform"); err != nil {
			t.Fatal(err)
		}
		close(release)
		if err := <-done; !errors.Is(err, store.ErrConflict) {
			t.Fatalf("expected LoginGuard ErrConflict, got %v", err)
		}
		after, b, err := c.store.GetAccountTokens(id)
		if err != nil {
			t.Fatal(err)
		}
		if after.Label != "concurrent-label" {
			t.Fatalf("concurrent label overwritten: %q", after.Label)
		}
		if b.RefreshToken != "keep-rt-after" {
			t.Fatalf("rotated RT lost after guard conflict: got %q", b.RefreshToken)
		}
		if after.Generation != origAcc.Generation+1 || after.RefreshOwner != store.RefreshOwnerServer || after.Mode != origAcc.Mode {
			t.Fatalf("generation=%d owner=%q mode=%q", after.Generation, after.RefreshOwner, after.Mode)
		}
	})

	t.Run("reauth_queues_rotated_token_even_when_session_expires_and_deleted", func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		c, _, _ := newTestCoordinator(t, func(w http.ResponseWriter, r *http.Request) {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			claims, _ := json.Marshal(map[string]any{"https://api.openai.com/auth": map[string]any{
				"chatgpt_account_id": "gone-imp", "chatgpt_user_id": "gone-user",
			}})
			fake := "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".test"
			json.NewEncoder(w).Encode(map[string]any{"access_token": fake, "refresh_token": "gone-rt-after", "expires_in": 3600})
		})
		defer func() {
			select {
			case <-release:
			default:
				close(release)
			}
		}()
		if err := c.store.CreateSession("adm-2", "platform", "", time.Hour); err != nil {
			t.Fatal(err)
		}
		id, _, _, err := c.store.UpsertAccount(store.AccountUpsertInput{
			Email: "gone@example.test", ChatGPTAccountID: "gone-imp", ChatGPTUserID: "gone-user",
			Bundle: vault.TokenBundle{AccessToken: "test", RefreshToken: "gone-rt-before", ChatGPTAccountID: "gone-imp"},
		})
		if err != nil {
			t.Fatal(err)
		}
		origAcc, err := c.store.GetAccount(id)
		if err != nil {
			t.Fatal(err)
		}
		guard := store.NewLoginGuard("adm-2", origAcc)
		done := make(chan error, 1)
		go func() {
			_, _, _, err := c.UpsertReauthAccount(store.AccountUpsertInput{
				Login: &guard, ReauthAccountID: id, SourceKind: "import", ForceRefresh: true, Actor: "platform",
				Email: "gone@example.test", ChatGPTAccountID: "gone-imp", ChatGPTUserID: "gone-user",
				Bundle: vault.TokenBundle{AccessToken: "test", RefreshToken: "gone-rt-before", ChatGPTAccountID: "gone-imp"},
			})
			done <- err
		}()
		select {
		case <-started:
		case err := <-done:
			t.Fatal("import ended early", err)
		case <-time.After(3 * time.Second):
			t.Fatal("import did not reach fixture")
		}
		// Both delete account with revocation AND invalidate admin session -> UpsertAccount returns ErrForbidden.
		p, err := c.store.PreviewAccountDeletion(id)
		if err != nil {
			t.Fatal(err)
		}
		revoke := true
		if _, err := c.store.ConfirmAccountDeletion(id, "platform", store.DeletionInput{ImpactVersion: p.ImpactVersion, RevokeUpstream: &revoke}); err != nil {
			t.Fatal(err)
		}
		if err := c.store.DeleteSession("adm-2"); err != nil {
			t.Fatal(err)
		}
		close(release)
		if err := <-done; !errors.Is(err, store.ErrForbidden) {
			t.Fatalf("expected ErrForbidden from expired session, got %v", err)
		}
		revoked := map[string]int{}
		for {
			did, err := c.store.ProcessRevocation(t.Context(), func(ctx context.Context, token, proxy string) error {
				revoked[token]++
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if !did {
				break
			}
		}
		if revoked["gone-rt-before"] != 1 || revoked["gone-rt-after"] != 1 {
			t.Fatalf("expected both original and rotated tokens revoked despite session logout, got %+v", revoked)
		}
	})

	t.Run("source_rt_fingerprint_blocks_upsert_after_rotation", func(t *testing.T) {
		c, _, _ := newTestCoordinator(t, nil)
		id, _, _, err := c.store.UpsertAccount(store.AccountUpsertInput{
			Email: "rev@example.test", ChatGPTAccountID: "acc-rev", ChatGPTUserID: "usr-rev",
			Bundle: vault.TokenBundle{AccessToken: "at", RefreshToken: "rt-orig", ChatGPTAccountID: "acc-rev"},
		})
		if err != nil {
			t.Fatal(err)
		}
		// Simulate preflight captured R0 before deletion, then deletion queued R0.
		pf, err := c.store.PreflightAccountImport(store.AccountUpsertInput{
			ReauthAccountID: id,
			Email:           "rev@example.test", ChatGPTAccountID: "acc-rev", ChatGPTUserID: "usr-rev",
			Bundle: vault.TokenBundle{AccessToken: "at", RefreshToken: "rt-orig", ChatGPTAccountID: "acc-rev"},
		})
		if err != nil || pf.SourceFingerprint == "" {
			t.Fatal("preflight failed", pf, err)
		}
		p, err := c.store.PreviewAccountDeletion(id)
		if err != nil {
			t.Fatal(err)
		}
		revoke := true
		if _, err := c.store.ConfirmAccountDeletion(id, "platform", store.DeletionInput{ImpactVersion: p.ImpactVersion, RevokeUpstream: &revoke}); err != nil {
			t.Fatal(err)
		}
		// New-account upsert carrying rotated R1 must still be rejected by SourceRTFingerprint of R0.
		_, _, _, err = c.store.UpsertAccount(store.AccountUpsertInput{
			Email: "rev@example.test", ChatGPTAccountID: "acc-rev", ChatGPTUserID: "usr-rev",
			SourceRTFingerprint: pf.SourceFingerprint,
			Bundle:              vault.TokenBundle{AccessToken: "at2", RefreshToken: "rt-rotated", ChatGPTAccountID: "acc-rev"},
		})
		if !errors.Is(err, store.ErrConflict) {
			t.Fatalf("expected revoked source fingerprint conflict, got %v", err)
		}
	})
}

// A rejected form leaves nothing behind but the rotation it caused. In
// particular its ID token must not replace the one the account has.
func TestRejectedReauthKeepsTheStoredIDToken(t *testing.T) {
	for _, tc := range []struct{ name, form, answer, want string }{
		{"form without", "", "", "stored-id"},
		{"form with another", "form-id", "", "stored-id"},
		{"new one from upstream", "form-id", "new", "new"},
	} {
		for _, reject := range []string{"edited", "signed out"} {
			t.Run(tc.name+"/"+reject, func(t *testing.T) {
				var id string
				var c *Coordinator
				claims, _ := json.Marshal(map[string]any{"https://api.openai.com/auth": map[string]any{
					"chatgpt_account_id": "acc", "chatgpt_user_id": "user",
				}})
				fake := "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".test"
				c, _, _ = newTestCoordinator(t, func(w http.ResponseWriter, r *http.Request) {
					var err error
					if reject == "edited" {
						err = c.store.UpdateAccountMeta(id, "edited", "", 5, nil, "platform")
					} else {
						err = c.store.DeleteSession("admin")
					}
					if err != nil {
						t.Error(err)
					}
					out := map[string]any{"access_token": fake, "refresh_token": "after", "expires_in": 3600}
					if tc.answer != "" {
						out["id_token"] = fake
					}
					json.NewEncoder(w).Encode(out)
				})
				if err := c.store.CreateSession("admin", "platform", "", time.Hour); err != nil {
					t.Fatal(err)
				}
				var err error
				id, _, _, err = c.store.UpsertAccount(store.AccountUpsertInput{
					Email: "a@example.test", ChatGPTAccountID: "acc", ChatGPTUserID: "user",
					Bundle: vault.TokenBundle{AccessToken: "at", RefreshToken: "before", IDToken: "stored-id", ChatGPTAccountID: "acc"},
				})
				if err != nil {
					t.Fatal(err)
				}
				before, err := c.store.GetAccount(id)
				if err != nil {
					t.Fatal(err)
				}
				guard := store.NewLoginGuard("admin", before)
				_, _, _, err = c.UpsertReauthAccount(store.AccountUpsertInput{
					Login: &guard, ReauthAccountID: id, SourceKind: "import", ForceRefresh: true, Actor: "platform",
					ChatGPTAccountID: "acc", ChatGPTUserID: "user",
					Bundle: vault.TokenBundle{RefreshToken: "before", IDToken: tc.form, ChatGPTAccountID: "acc"},
				})
				if want := map[string]error{"edited": store.ErrConflict, "signed out": store.ErrForbidden}[reject]; !errors.Is(err, want) {
					t.Fatal(err)
				}
				after, b, err := c.store.GetAccountTokens(id)
				if err != nil {
					t.Fatal(err)
				}
				want := tc.want
				if tc.answer != "" {
					want = fake
				}
				if b.IDToken != want || b.RefreshToken != "after" || b.AccessToken != fake || after.Generation != before.Generation+1 {
					t.Fatalf("id=%q rt=%q generation=%d", b.IDToken, b.RefreshToken, after.Generation)
				}
			})
		}
	}
}

func TestDeepHealthProbePropagatesAccountDeleted(t *testing.T) {
	f := newHealthFixture(t)
	id := f.account("deep-del", "fixture", store.GrantShare, "plus")
	// Delete strictly AFTER L2 succeeds and commits, right before the second GetAccountTokens lookup.
	f.set(usageOK("plus", 10), nil, nil)
	deletedAfterL2 := false
	f.coord.afterL2Probe = func() {
		deletedAfterL2 = true
		if err := deleteWithPreview(f.st, id); err != nil {
			t.Errorf("delete between L2 and L3: %v", err)
		}
	}
	if _, err := f.coord.ProbeAccount(t.Context(), id, true, false); !errors.Is(err, store.ErrAccountDeleted) {
		t.Fatalf("expected ErrAccountDeleted from second lookup in deep probe, got %v", err)
	}
	if !deletedAfterL2 {
		t.Fatal("afterL2Probe hook was not reached")
	}
}
