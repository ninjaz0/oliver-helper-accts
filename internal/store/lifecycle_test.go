package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestContactAndExpiryOrder(t *testing.T) {
	for _, seconds := range []int{7199, 7200, 7201} {
		for _, scanFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/scanFirst=%t", seconds, scanFirst), func(t *testing.T) {
				st := openTestStore(t)
				now := time.Now()
				st.SetClock(func() time.Time { return now })
				g, a, _ := makeLease(t, st)
				if _, err := st.db.Exec("UPDATE grants SET ends_at=0 WHERE id=?", g.ID); err != nil {
					t.Fatal(err)
				}
				if err := st.RecordGrantPush(g.ID); err != nil {
					t.Fatal(err)
				}
				now = now.Add(time.Duration(seconds) * time.Second)
				scan := func() {
					if _, _, _, err := st.ExpireGrants(7200); err != nil {
						t.Fatal(err)
					}
				}
				if scanFirst {
					scan()
				}
				v, err := st.CheckContact(g.DeviceID, Contact{Type: "heartbeat", GrantID: g.ID, AccountID: a.ID, Seq: g.DeviceSeq})
				if err != nil {
					t.Fatal(err)
				}
				scan()
				d, err := st.DispatchState(g.DeviceID)
				if err != nil {
					t.Fatal(err)
				}
				acc, err := st.GetAccount(a.ID)
				if err != nil {
					t.Fatal(err)
				}
				if seconds > 7200 {
					if v.Decision != "returning" || d.Seq != g.DeviceSeq+1 || acc.Mode != ModeLeaseLost || acc.RefreshOwner != RefreshOwnerNone {
						t.Fatalf("lost %+v %+v %s", v, d, acc.Mode)
					}
				} else if v.Decision != "active" || d.Seq != g.DeviceSeq || acc.Mode != ModeLeased {
					t.Fatalf("active %+v %+v %s", v, d, acc.Mode)
				}
			})
		}
	}
}

func TestTimedOutContactCannotResurrectLease(t *testing.T) {
	for _, operation := range []string{"upload", "sync", "confirm", "push", "verify", "activate", "heartbeat"} {
		t.Run(operation, func(t *testing.T) {
			st := openTestStore(t)
			now := time.Now()
			st.SetClock(func() time.Time { return now })
			g, a, b := makeLease(t, st)
			if err := st.RecordGrantPush(g.ID); err != nil {
				t.Fatal(err)
			}
			now = now.Add(time.Second)
			if err := st.RecordGrantPush(g.ID); err != nil {
				t.Fatal(err)
			}
			if gr, err := st.GetActiveGrantForDevice(g.DeviceID); err != nil || gr.LastPushAt != g.StartsAt || gr.LastAckGeneration != 0 {
				t.Fatal("first push not retained")
			}
			if operation == "confirm" {
				if _, err := st.StageLeaseReturnUpload(g.ID, a.ID, g.DeviceID, a.Generation, b, a.ChatGPTAccountID, "user", 0); err != nil {
					t.Fatal(err)
				}
			}
			now = now.Add(7201 * time.Second)
			var err error
			switch operation {
			case "upload":
				_, err = st.StageLeaseReturnUpload(g.ID, a.ID, g.DeviceID, a.Generation, b, a.ChatGPTAccountID, "user", 0)
			case "sync":
				_, err = st.AcceptLeaseTokenUpload(g.ID, a.ID, g.DeviceID, a.Generation+1, b, a.ChatGPTAccountID, "user", 0)
			case "confirm":
				err = st.ConfirmLeaseReturnWipe(g.ID, a.ID, g.DeviceID, a.Generation, true)
			case "push":
				err = st.RecordGrantPush(g.ID)
			default:
				v, e := st.CheckContact(g.DeviceID, Contact{Type: operation, Intent: "resume", GrantID: g.ID, Mode: g.Kind, Generation: a.Generation, Seq: g.DeviceSeq})
				if e != nil || v.Decision != "returning" {
					t.Fatalf("decision %+v %v", v, e)
				}
			}
			if wantErr := operation == "sync" || operation == "push"; (err != nil) != wantErr {
				t.Fatalf("late operation %s: %v", operation, err)
			}
			got, err := st.GetAccount(a.ID)
			if err != nil || got.Mode != ModeLeaseLost || got.RefreshOwner != RefreshOwnerNone || got.Generation != a.Generation {
				t.Fatalf("lost lease was reactivated: %s %s %d, %v", got.Mode, got.RefreshOwner, got.Generation, err)
			}
			r, err := st.LeaseReturnReceipt(g.DeviceID, g.ID, 0)
			want, gen := "returning", int64(0)
			if operation == "confirm" {
				want, gen = "returned", a.Generation
			}
			if err != nil || !r.Late || r.Status != want || r.ClosedAt == "" || r.FinalGeneration != gen {
				t.Fatalf("receipt %+v %v", r, err)
			}
			if other, _ := st.LeaseReturnReceipt("other", g.ID, 0); other.Status != "unknown" {
				t.Fatal(other)
			}
		})
	}
}

func TestMismatchAndStopDoNotRenew(t *testing.T) {
	st := openTestStore(t)
	now := time.Now()
	st.SetClock(func() time.Time { return now })
	g, a, _ := makeLease(t, st)
	now = now.Add(time.Minute)
	for _, c := range []Contact{{Type: "heartbeat", GrantID: "wrong", Seq: g.DeviceSeq}, {Type: "heartbeat", GrantID: g.ID, AccountID: "wrong", Seq: g.DeviceSeq}, {Type: "heartbeat", GrantID: g.ID, Seq: g.DeviceSeq + 1}, {Type: "heartbeat"}} {
		if _, err := st.CheckContact(g.DeviceID, c); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.CheckContact(g.DeviceID, Contact{Type: "activate", GrantID: g.ID, Mode: g.Kind, Seq: g.DeviceSeq, Generation: a.Generation + 1}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := st.StopDispatch(g.DeviceID); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.EnableDispatch(g.DeviceID, g.DeviceSeq); err == nil {
		t.Fatal("stale enable")
	}
	var seen, seq int64
	if err := st.db.QueryRow("SELECT last_seen_at,device_seq FROM devices WHERE id=?", g.DeviceID).Scan(&seen, &seq); err != nil || seen != g.StartsAt || seq != g.DeviceSeq+1 {
		t.Fatalf("seen=%d seq=%d %v", seen, seq, err)
	}
}

func TestLifecycleReopen(t *testing.T) {
	st := openTestStore(t)
	g, _, _ := makeLease(t, st)
	if err := st.StopDispatch(g.DeviceID); err != nil {
		t.Fatal(err)
	}
	if err := st.initialize(); err != nil {
		t.Fatal(err)
	}
	d, err := st.DispatchState(g.DeviceID)
	if err != nil || d.Enabled || d.Seq != g.DeviceSeq+1 {
		t.Fatalf("reinitialization %+v %v", d, err)
	}
}

func TestUndeliveredExpiryReceipt(t *testing.T) {
	st := openTestStore(t)
	g, _, _ := makeLease(t, st)
	st.SetClock(func() time.Time { return time.Unix(g.EndsAt, 0) })
	if _, _, _, err := st.ExpireGrants(7200); err != nil {
		t.Fatal(err)
	}
	r, err := st.LeaseReturnReceipt(g.DeviceID, g.ID, 0)
	if err != nil || r.Status != "expired" || r.ClosedAt != FormatTime(g.EndsAt) {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestGrantListReadsClockWithDatabaseHeld(t *testing.T) {
	st := openTestStore(t)
	held := false
	st.SetClock(func() time.Time {
		held = st.db.Stats().InUse == 1
		return time.Now()
	})
	if _, err := st.ListOpenGrantsForDevice("unknown"); err != nil {
		t.Fatal(err)
	}
	if !held {
		t.Fatal("list timestamp predates the database snapshot")
	}
}

// A used-up budget is an answer. A budget that cannot be read is none, and must
// not look like the end of a grant.
func TestContactTellsRefusalsFromFailures(t *testing.T) {
	for _, no := range []error{ErrNotFound, ErrConflict, ErrForbidden, ErrInvalid, ErrGenerationConflict, ErrPoolBudget, ErrAccountBudget, ErrBudgetData, ErrBudgetDevice, ErrIPPaused} {
		if !IsRefusal(fmt.Errorf("while checking: %w", no)) {
			t.Error("a failure:", no)
		}
	}
	for _, failure := range []error{nil, sql.ErrNoRows, sql.ErrConnDone, context.Canceled, errors.New("disk I/O error")} {
		if IsRefusal(failure) {
			t.Error("a refusal:", failure)
		}
	}

	f := newPoolFixture(t)
	account := f.account("budget", "share")
	pool := f.pool("budget", account)
	tenant := f.tenant("budget", TenantPoolInput{PoolID: pool})
	device := f.device(tenant)
	g, _, err := f.st.CreateShareGrantTerm(account, device, "", GrantTerm{Minutes: 60}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	beat := func() (Verdict, error) {
		return f.st.CheckContact(device, Contact{Type: "heartbeat", GrantID: g.ID, AccountID: account, Seq: g.DeviceSeq})
	}
	if v, err := beat(); err != nil || v.Decision != "active" {
		t.Fatal(v, err)
	}
	insertBudgetRule(t, f.st, tenant, "account", account, 1, 1)
	if v, err := beat(); err != nil || v.Decision != "none" {
		t.Fatal("a used-up budget", v, err)
	}
	if _, err := f.st.db.Exec(`ALTER TABLE budget_rules RENAME TO budget_rules_gone`); err != nil {
		t.Fatal(err)
	}
	if v, err := beat(); err == nil || IsRefusal(err) {
		t.Fatal("a budget that cannot be read", v, err)
	}
}
