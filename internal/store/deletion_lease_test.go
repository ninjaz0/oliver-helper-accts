package store

import (
	"errors"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func TestClosedLeaseCanOnlyAcknowledgeCleanup(t *testing.T) {
	for _, cause := range []string{"delete", "force", "timeout", "lost", "reauth"} {
		t.Run(cause, func(t *testing.T) {
			f := newPoolFixture(t)
			s := f.st
			g, a, b := makeLease(t, s)
			deletionOK(t, s.UseProtocolV2(g.DeviceID))
			deletionOK(t, s.RecordGrantPush(g.ID))
			other := registerTestDevice(t, s, g.TenantID)
			outcome := "lease_lost"
			switch cause {
			case "delete":
				outcome = "account_deleted"
				deleteForTest(t, s, a.ID)
			case "force":
				outcome = "revoked"
				_, _, err := s.ReleaseGrant(g.ID, "", true, "platform")
				deletionOK(t, err)
			case "timeout":
				f.now = f.now.Add(7210 * time.Second)
				_, _, lost, err := s.ExpireGrants(7200)
				if err != nil || len(lost) != 1 {
					t.Fatal("not lost", lost, err)
				}
			case "lost":
				_, err := s.MarkAccountLeaseLost(a.ID, "test", "platform")
				deletionOK(t, err)
			case "reauth":
				outcome = "revoked"
				fresh := b
				fresh.RefreshToken = "new-login"
				_, _, _, err := s.UpsertAccount(AccountUpsertInput{ReauthAccountID: a.ID, ChatGPTUserID: a.ChatGPTUserID, Bundle: fresh})
				deletionOK(t, err)
			}
			var closedAt int64
			deletionOK(t, s.db.QueryRow("SELECT closed_at FROM grants WHERE id=?", g.ID).Scan(&closedAt))
			f.now = f.now.Add(45 * 24 * time.Hour)
			r, err := s.LeaseReturnReceipt(g.DeviceID, g.ID, 0)
			if err != nil || !r.Late || r.Status != "returning" {
				t.Fatal(r, err)
			}
			v, err := s.CheckContact(g.DeviceID, Contact{Type: "verify", Intent: "resume", Mode: GrantLease, GrantID: g.ID, AccountID: a.ID, Generation: a.Generation})
			if err != nil || v.Decision != "returning" {
				t.Fatal(v, err)
			}
			if got, err := s.GetActiveGrantForDevice(g.DeviceID); err != nil || got != nil {
				t.Fatal("terminal lease occupies a slot")
			}
			if err = s.ConfirmLeaseReturnWipe(g.ID, a.ID, other.ID, 3, true); !errors.Is(err, ErrForbidden) {
				t.Fatal("other device", err)
			}
			if err = s.ConfirmLeaseReturnWipe(g.ID, "wrong", g.DeviceID, 3, true); !errors.Is(err, ErrForbidden) {
				t.Fatal("other account", err)
			}
			if err = s.ConfirmLeaseReturnWipe(g.ID, a.ID, g.DeviceID, 3, false); !errors.Is(err, ErrConflict) {
				t.Fatal("missing cleanup", err)
			}
			if err = s.ConfirmLeaseReturnWipe(g.ID, a.ID, g.DeviceID, 0, true); err == nil {
				t.Fatal("zero generation")
			}
			if _, err = s.AcceptLeaseTokenUpload(g.ID, a.ID, g.DeviceID, 3, b, "", "", 0); err == nil {
				t.Fatal("ordinary data write accepted")
			}
			if _, err = s.StageLeaseReturnUpload(g.ID, a.ID, other.ID, 3, b, "", "", 0); !errors.Is(err, ErrForbidden) {
				t.Fatal("other device upload", err)
			}
			// A late return is only a handshake. It must never persist or
			// attempt revocation of a device-provided credential.
			discarded := vault.TokenBundle{AccessToken: "arbitrary-local-file", RefreshToken: "private-local-sentinel"}
			for range 2 {
				got, err := s.StageLeaseReturnUpload(g.ID, a.ID, g.DeviceID, 4, discarded, "", "", 0)
				if err != nil || got != 4 {
					t.Fatal(got, err)
				}
			}
			for range 2 {
				deletionOK(t, s.ConfirmLeaseReturnWipe(g.ID, a.ID, g.DeviceID, 3, true))
			}
			r, err = s.LeaseReturnReceipt(g.DeviceID, g.ID, 3)
			if err != nil || r.Status != "returned" || r.FinalGeneration != 3 || r.ClosedAt != FormatTime(closedAt) {
				t.Fatal(r, err)
			}
			deletionCount(t, s, 1, "SELECT count(*) FROM grants WHERE id=? AND return_outcome=? AND late_returned_at=? AND closed_at=?", g.ID, outcome, f.unix(0), closedAt)
			deletionCount(t, s, 1, "SELECT count(*) FROM audit_logs WHERE target_id=? AND action='补办租约归还'", g.ID)
			deletionCount(t, s, 0, "SELECT count(*) FROM token_revocations WHERE fingerprint=?", s.rtFingerprint(discarded))
			v, err = s.CheckContact(g.DeviceID, Contact{Type: "verify", Intent: "resume", GrantID: g.ID, AccountID: a.ID, Mode: GrantLease})
			if err != nil || v.Decision != "revoked" {
				t.Fatal(v, err)
			}
			switch cause {
			case "delete":
				page, err := s.ListAccountDeletions(0, 10, false)
				if err != nil || len(page.Records) != 1 || page.Records[0].Users[0].Devices[0].Cleanup != "returned" {
					t.Fatal(page, err)
				}
				deletionCount(t, s, 1, "SELECT count(*) FROM accounts WHERE id=? AND length(enc_tokens)=0", a.ID)
			case "reauth":
				_, fresh, err := s.GetAccountTokens(a.ID)
				if err != nil || fresh.RefreshToken != "new-login" {
					t.Fatal("new login changed")
				}
			default:
				got, err := s.GetAccount(a.ID)
				if err != nil || got.Mode != ModeLeaseLost || got.RefreshOwner != RefreshOwnerNone || got.Generation != a.Generation {
					t.Fatal("lease was restored", err)
				}
			}
		})
	}
}

func TestAccountDeletionAcrossLeasePhases(t *testing.T) {
	for _, phase := range []string{"unused", "attempted", "uploaded", "rotated", "closed", "revoked-device"} {
		t.Run(phase, func(t *testing.T) {
			f := newPoolFixture(t)
			s := f.st
			g, a, b := makeLease(t, s)
			if phase != "unused" {
				deletionOK(t, s.RecordGrantPush(g.ID))
			}
			if phase == "uploaded" || phase == "rotated" {
				b.RefreshToken = "staged"
				gen, err := s.StageLeaseReturnUpload(g.ID, a.ID, g.DeviceID, 3, b, a.ChatGPTAccountID, a.ChatGPTUserID, 0)
				if err != nil || gen != 3 {
					t.Fatal(gen, err)
				}
				if phase == "rotated" {
					b.RefreshToken = "later"
					_, err := s.AcceptLeaseTokenUpload(g.ID, a.ID, g.DeviceID, 4, b, a.ChatGPTAccountID, a.ChatGPTUserID, 0)
					deletionOK(t, err)
				}
			}
			if phase == "closed" {
				_, err := s.MarkAccountLeaseLost(a.ID, "test", "platform")
				deletionOK(t, err)
			}
			deleteForTest(t, s, a.ID)
			if _, _, _, err := s.ExpireGrants(7200); err != nil {
				t.Fatal(err)
			}
			if phase == "revoked-device" {
				_, err := s.RevokeDevice(g.DeviceID, "", "test", "admin")
				deletionOK(t, err)
			}
			err := s.ConfirmLeaseReturnWipe(g.ID, a.ID, g.DeviceID, 3, true)
			want := "returned"
			switch phase {
			case "unused":
				want = "not_sent"
			case "revoked-device":
				want = "revoked"
			}
			if (err == nil) != (want == "returned") {
				t.Fatalf("wrong receipt result %s: %v", phase, err)
			}
			page, e := s.ListAccountDeletions(0, 20, false)
			deletionOK(t, e)
			if got := page.Records[0].Users[0].Devices[0].Cleanup; got != want {
				t.Fatalf("cleanup=%s want %s", got, want)
			}
		})
	}
}

func TestLateStopDoesNotAffectAnotherGrant(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	g, a, b := makeLease(t, s)
	deletionOK(t, s.RecordGrantPush(g.ID))
	_, _, err := s.ReleaseGrant(g.ID, "", true, "admin")
	deletionOK(t, err)
	y := f.account("other", GrantShare)
	newGrant, _, err := s.CreateShareGrant(y, g.DeviceID, "", 30, "admin")
	deletionOK(t, err)
	_, err = s.StageLeaseReturnUpload(g.ID, a.ID, g.DeviceID, a.Generation, b, "", "", 0, "stop")
	deletionOK(t, err)
	deletionOK(t, s.ConfirmLeaseReturnWipe(g.ID, a.ID, g.DeviceID, a.Generation, true, "stop"))
	d, err := s.DispatchState(g.DeviceID)
	if err != nil || !d.Enabled || d.Seq != newGrant.DeviceSeq {
		t.Fatal("unrelated grant changed", d, err)
	}
}
