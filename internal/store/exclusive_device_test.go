package store

import (
	"encoding/base32"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// Each computer keeps its own card, and automatic switching moves only the
// computers whose card ran out.
func TestExclusiveDevicesChooseSeparately(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	u := exclusiveUser(t, s, "owner")
	one, two := f.device(u), f.device(u)
	a, b, c := f.assign(u, "a", "plus"), f.assign(u, "b", "plus"), f.assign(u, "c", "plus")
	for i, id := range []string{a, b, c} {
		_, err := s.db.Exec("UPDATE exclusive_accounts SET ends_at=? WHERE id=?", f.unix(time.Duration(i+1)*time.Hour), id)
		exclusiveOK(t, err)
	}
	exclusiveOK(t, s.EvaluateExclusive(u))
	want := func(first, second string) {
		t.Helper()
		for d, id := range map[string]string{one: first, two: second} {
			state, err := s.ExclusiveState(u, d)
			exclusiveOK(t, err)
			if g := f.activeGrant(d); state.ExclusiveCurrentID != id || g == nil || g.AccountID != id {
				t.Fatalf("device %s: want %s, state %s, grant %+v", d, id, state.ExclusiveCurrentID, g)
			}
		}
	}
	want(a, a)
	reason := func(device, want string) {
		t.Helper()
		for _, d := range mustSnap(t, s, "tenant", u).Devices {
			if d.ID == device && (d.ExclusiveLastSwitchReason != want || (d.ExclusiveLastSwitchAt == "") != (want == "")) {
				t.Fatalf("switch %q at %q, want %q", d.ExclusiveLastSwitchReason, d.ExclusiveLastSwitchAt, want)
			}
		}
	}
	reason(two, "") // the first card is not a switch
	exclusiveOK(t, s.SetExclusiveCurrent(u, two, b, "tenant"))
	reason(two, "手动选择")
	exclusiveOK(t, s.SetExclusiveCurrent(u, two, b, "platform_key"))
	reason(two, "手动选择") // choosing the same card again changes nothing
	want(a, b)
	// Two computers may also share a card.
	exclusiveOK(t, s.SetExclusiveCurrent(u, one, b, DeviceOwner(one)))
	want(b, b)
	exclusiveOK(t, s.SetExclusiveCurrent(u, one, a, DeviceOwner(one)))
	exclusiveOK(t, s.SetExclusiveAutoSwitch(u, true, "tenant"))
	f.sample(b, 100, 0)
	exclusiveOK(t, s.EvaluateExclusive(u))
	want(a, c)
	var detail string
	exclusiveOK(t, s.db.QueryRow(`SELECT detail FROM audit_logs WHERE action='exclusive.auto_switch'`).Scan(&detail))
	if !strings.HasPrefix(detail, "device="+two+" from="+b+" to="+c) {
		t.Fatal(detail)
	}
	_, why, _ := strings.Cut(detail, "原因=")
	reason(two, "自动切换，"+why)
	reason(one, "手动选择")

	stranger := f.device(exclusiveUser(t, s, "stranger"))
	for _, device := range []string{"", "missing", stranger} {
		if err := s.SetExclusiveCurrent(u, device, a, "tenant"); !errors.Is(err, ErrNotFound) {
			t.Fatal("selected a card for a foreign device", device, err)
		}
	}
	_, err := s.RevokeDevice(two, "", "test", "platform")
	exclusiveOK(t, err)
	if err := s.SetExclusiveCurrent(u, two, a, "tenant"); !errors.Is(err, ErrNotFound) {
		t.Fatal("selected a card for a revoked device", err)
	}
}

// 0.5.0 stored one selection for all of a user's computers.
func TestExclusiveSelectionMovesToDevices(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	u := exclusiveUser(t, s, "owner")
	d := f.device(u)
	f.assign(u, "first", "plus")
	b := f.assign(u, "second", "plus")
	exclusiveOK(t, s.SetExclusiveCurrent(u, d, b, "tenant"))
	before := f.activeGrant(d)
	_, err := s.db.Exec(`UPDATE tenants SET exclusive_current_id=? WHERE id=?`, b, u)
	exclusiveOK(t, err)
	_, err = s.db.Exec(`ALTER TABLE devices DROP COLUMN exclusive_current_id`)
	exclusiveOK(t, err)
	exclusiveOK(t, s.initialize())
	exclusiveOK(t, s.EvaluateExclusive(u))
	if g := f.activeGrant(d); f.currentID(u) != b || g == nil || g.ID != before.ID {
		t.Fatal("the upgrade interrupted a working computer", f.currentID(u), g)
	}
}

// RFC 6238 appendix B, truncated to six digits.
func TestTOTPCode(t *testing.T) {
	seed := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString([]byte("12345678901234567890"))
	for at, want := range map[int64]string{59: "287082", 1111111109: "081804", 1111111111: "050471", 1234567890: "005924", 2000000000: "279037", 20000000000: "353130"} {
		code, left, err := totpCode(seed, time.Unix(at, 0))
		if err != nil || code != want || left != (30-at%30)*1000 {
			t.Fatal(at, code, left, err)
		}
	}
}

func TestExclusiveSecretOnlyForLiveOwner(t *testing.T) {
	for _, reason := range []string{"expiry", "suspended", "relogin", "revoked"} {
		t.Run(reason, func(t *testing.T) {
			f := newPoolFixture(t)
			s := f.st
			u := exclusiveUser(t, s, "owner")
			d := f.device(u)
			id := f.assign(u, "card", "plus")
			secret, err := s.ExclusiveSecret(u, d, id, ExclusiveFieldPassword)
			exclusiveOK(t, err)
			if secret.Value != demoExclusivePassword || strings.Contains(fmt.Sprintf("%v %+v %#v", secret, secret, secret), demoExclusivePassword) {
				t.Fatal("wrong or printable password")
			}
			code, err := s.ExclusiveSecret(u, d, id, ExclusiveFieldCode)
			exclusiveOK(t, err)
			if want, _, _ := totpCode(demoExclusiveSeed, s.Now()); code.Value != want || code.ExpiresInMs < 1 || code.ExpiresInMs > 30000 {
				t.Fatal("wrong code")
			}
			var audits int
			exclusiveOK(t, s.db.QueryRow(`SELECT count(*) FROM audit_logs WHERE action='exclusive.password_view' AND instr(detail,?)=0`, demoExclusivePassword).Scan(&audits))
			if audits != 1 {
				t.Fatal("password reads audited", audits)
			}
			if _, err := s.ExclusiveSecret(u, d, id, "totpSecret"); !errors.Is(err, ErrInvalid) {
				t.Fatal(err)
			}
			other := exclusiveUser(t, s, "other")
			od := f.device(other)
			if _, err := s.ExclusiveSecret(other, od, id, ExclusiveFieldPassword); !errors.Is(err, ErrNotFound) {
				t.Fatal("another user read the card", err)
			}
			if _, err := s.ExclusiveSecret(u, od, id, ExclusiveFieldCode); !errors.Is(err, ErrForbidden) {
				t.Fatal("another user's device read the card", err)
			}
			switch reason {
			case "expiry":
				f.now = f.now.Add(8 * 24 * time.Hour)
			case "suspended":
				err = s.UpdateTenant(u, TenantInput{Name: "owner", MaxDevices: 1, Status: reason}, "platform")
			case "relogin":
				_, err = s.SaveExclusiveQuota(loadExclusiveTest(t, s, id), "plus", QuotaSnapshot{}, "失效", true)
			case "revoked":
				_, err = s.RevokeDevice(d, "", "test", "platform")
			}
			exclusiveOK(t, err)
			for _, field := range []string{ExclusiveFieldPassword, ExclusiveFieldCode} {
				if got, err := s.ExclusiveSecret(u, d, id, field); err == nil || got.Value != "" {
					t.Fatal("still readable", field)
				}
			}
			if _, err := s.ExclusiveRefreshable(u, d, id, 15); err == nil {
				t.Fatal("still refreshable")
			}
		})
	}
}

func TestExclusiveConfirmationAndCandidateValidity(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	u := exclusiveUser(t, s, "candidate")
	d := f.device(u)
	id := f.assign(u, "fresh", "plus")
	exclusiveOK(t, s.EvaluateExclusive(u))
	g := f.activeGrant(d)
	exclusiveOK(t, s.RecordGrantPush(g.ID))
	snap := func() DashboardSnapshot { return mustSnap(t, s, "tenant", u) }
	card := func() ExclusiveCard { return snap().ExclusiveAccounts[0] }
	if c := card(); !c.AutoCandidate || c.QuotaValidUntil != FormatTime(f.unix(45*time.Minute)) || c.SampleID != "" {
		t.Fatal(c)
	}
	if snap().Devices[0].ExclusiveConfirmedAt != "" {
		t.Fatal("push without ACK")
	}
	f.now = f.now.Add(10 * time.Minute)
	exclusiveOK(t, s.RecordGrantAck(g.ID, d, card().Generation))
	if got := snap().Devices[0].ExclusiveConfirmedAt; got != FormatTime(f.unix(0)) {
		t.Fatal(got)
	}
	if c := card(); !c.AutoCandidate || c.QuotaValidUntil != FormatTime(f.unix(35*time.Minute)) {
		t.Fatal(c)
	}
	f.now = f.now.Add(35 * time.Minute)
	if c := card(); c.AutoCandidate || c.QuotaValidUntil != "" {
		t.Fatal(c)
	}
	f.sample(id, 100, 0)
	if c := card(); c.AutoCandidate || c.QuotaValidUntil == "" {
		t.Fatal(c)
	}
	f.sample(id, 10, 0)
	_, err := s.db.Exec("UPDATE exclusive_accounts SET at_expires_at=? WHERE id=?", f.unix(5*time.Second), id)
	exclusiveOK(t, err)
	if c := card(); !c.AutoCandidate || c.QuotaValidUntil != FormatTime(f.unix(5*time.Second)) {
		t.Fatal(c)
	}
	f.now = f.now.Add(5 * time.Second)
	if c := card(); c.AutoCandidate || c.QuotaValidUntil != "" || c.Status != "assigned" {
		t.Fatal(c)
	}
	for _, change := range []string{"quota_updated_at=quota_updated_at+30", "sample_id=''"} {
		_, err = s.db.Exec("UPDATE exclusive_accounts SET at_expires_at=?, "+change+" WHERE id=?", f.unix(time.Hour), id)
		exclusiveOK(t, err)
		if c := card(); c.AutoCandidate || c.QuotaValidUntil != "" {
			t.Fatal(c)
		}
	}
}

func TestPortalLegacyColumnsUpgrade(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	u := exclusiveUser(t, s, "legacy")
	d := f.device(u)
	f.assign(u, "legacy", "plus")
	exclusiveOK(t, s.EvaluateExclusive(u))
	exclusiveOK(t, s.RecordGrantPush(f.activeGrant(d).ID))
	for _, stmt := range []string{
		"UPDATE grants SET last_ack_generation=1",
		"ALTER TABLE grants DROP COLUMN last_ack_at",
		"INSERT INTO budget_rules(id,tenant_id,scope,target_id,state,version,policy,start_ms,end_at,cap,uncertain) VALUES('old','" + u + "','account','a','observe',1,'{}',1,0,1,1)",
		"ALTER TABLE budget_rules DROP COLUMN uncertain_reason",
	} {
		_, err := s.db.Exec(stmt)
		exclusiveOK(t, err)
	}
	for range 2 {
		exclusiveOK(t, s.initialize())
		device := mustSnap(t, s, "tenant", u).Devices[0]
		if device.ExclusiveDeliveryState != "confirmed" || device.ExclusiveConfirmedAt != "" {
			t.Fatal(device)
		}
		rows, err := s.Budgets(u)
		if err != nil || len(rows) != 1 || rows[0].ReviewReason != "unknown" {
			t.Fatal(rows, err)
		}
	}
}
