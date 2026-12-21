package store

import (
	"sync"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func TestExclusiveDeliveryIsolation(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	u := exclusiveUser(t, s, "isolated")
	id := f.assign(u, "card", "plus")
	d := f.device(u)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if err := s.EnsureExclusiveDeviceGrant(u, d); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	grants, err := s.ListOpenGrantsForDevice(d)
	exclusiveOK(t, err)
	if len(grants) != 1 || grants[0].AccountID != id || grants[0].EndsAt != loadExclusiveTest(t, s, id).EndsAt {
		t.Fatal(grants)
	}
	var deliveries int
	exclusiveOK(t, s.db.QueryRow("SELECT count(*) FROM audit_logs WHERE action='exclusive.deliver'").Scan(&deliveries))
	if deliveries != 1 {
		t.Fatal(deliveries)
	}
	snap := mustSnap(t, s, "platform", "")
	if len(snap.Accounts) != 0 || len(snap.Grants) != 0 || snap.Tenants[0].ActiveShared != 0 {
		t.Fatal("carrier visible")
	}
	for _, fn := range []func(int64) ([]Account, error){s.ListQuotaCandidates, s.ListRefreshCandidates} {
		rows, err := fn(86400)
		if err != nil || len(rows) != 0 {
			t.Fatal("carrier candidate", err)
		}
	}
	reject := func(err error) {
		t.Helper()
		if err == nil {
			t.Fatal("legacy operation accepted carrier")
		}
	}
	_, _, err = s.GetAccountTokens(id)
	reject(err)
	_, err = s.CreatePool("pool", "", []string{id}, "platform")
	reject(err)
	reject(s.UpdateAccountMetaWithMode(id, "renamed", "", "lease", 1, nil, "platform"))
	reject(s.DeleteAccount(id, "platform"))
	_, err = s.CreateTenant(TenantInput{Name: "old", Mode: &TenantModeConfig{AccessMode: AccessSingle, SingleAccountID: id}}, "platform")
	reject(err)
	poolDevice := f.device(f.tenant("regular"))
	_, _, err = s.CreateShareGrant(id, poolDevice, "", 30, "platform")
	reject(err)
	_, _, err = s.CreateLeaseGrant(id, poolDevice, "", 30, 1, vault.TokenBundle{AccessToken: "at", RefreshToken: "rt"}, f.unix(time.Hour), "platform")
	reject(err)
	_, _, _, err = s.UpsertAccount(AccountUpsertInput{ReauthAccountID: id, Email: "other@example.test", Bundle: vault.TokenBundle{AccessToken: "at", RefreshToken: "rt"}})
	reject(err)
	_, err = s.CommitServerRefresh(id, 1, vault.TokenBundle{AccessToken: "at", RefreshToken: "rt"}, "", "", "", f.unix(time.Hour), "test")
	reject(err)
	names, err := s.LookupUsageDisplayNames(nil, []string{id}, nil)
	exclusiveOK(t, err)
	if names.Accounts[id].Label != "card@example.test" {
		t.Fatal("usage not mapped")
	}
	exclusiveOK(t, s.StopDispatch(d))
	state, err := s.DispatchState(d)
	exclusiveOK(t, err)
	exclusiveOK(t, s.UseProtocolV2(d))
	exclusiveOK(t, s.SelectGrant(d, grants[0].ID, state.Seq))
	g, valid, err := s.CheckActiveGrantValid(d)
	if err != nil || !valid || g == nil || g.ID != grants[0].ID {
		t.Fatal("resume did not retain selected grant", err)
	}
	exclusiveOK(t, s.PreparePush(d, g.ID, g.DeviceSeq, 1))
	exclusiveOK(t, s.initialize())
}

func TestExclusiveDeliveryClosed(t *testing.T) {
	for _, reason := range []string{"expiry", "suspended", "relogin", "pool", "revoked"} {
		t.Run(reason, func(t *testing.T) {
			f := newPoolFixture(t)
			s := f.st
			u := exclusiveUser(t, s, "owner")
			d := f.device(u)
			id := f.assign(u, "card", "plus")
			g, valid, err := s.CheckActiveGrantValid(d)
			if err != nil || !valid || g == nil {
				t.Fatal("not assigned", err)
			}
			switch reason {
			case "expiry":
				f.now = f.now.Add(8 * 24 * time.Hour)
				_, _, _, err = s.ExpireGrants(0)
			case "pool":
				f.now = f.now.Add(8 * 24 * time.Hour)
				err = s.UpdateTenant(u, TenantInput{Name: "owner", MaxDevices: 1, UserKind: UserKindPool}, "platform")
			case "suspended":
				err = s.UpdateTenant(u, TenantInput{Name: "owner", MaxDevices: 1, Status: reason}, "platform")
			case "relogin":
				_, err = s.SaveExclusiveQuota(loadExclusiveTest(t, s, id), "plus", QuotaSnapshot{}, "失效", true)
			case "revoked":
				_, err = s.RevokeDevice(d, "", "test", "platform")
			}
			exclusiveOK(t, err)
			status, _, _, _ := f.grantRow(g.ID)
			if status != "revoked" && status != "expired" {
				t.Fatal(status)
			}
			if err := s.PreparePush(d, g.ID, g.DeviceSeq, 1); err == nil {
				t.Fatal("delivered after close")
			}
		})
	}
}
