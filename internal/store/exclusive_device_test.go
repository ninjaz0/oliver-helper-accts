package store

import (
	"encoding/base32"
	"errors"
	"fmt"
	"slices"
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

// Pages go on showing the last reading, marked as old. What decides about
// switching does not change with that.
func TestLastReadingOutlivesItsWindows(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	u := exclusiveUser(t, s, "last")
	id := f.assign(u, "last", "plus")
	f.sample(id, 30, 59)
	card := func() ExclusiveCard { return mustSnap(t, s, "tenant", u).ExclusiveAccounts[0] }
	read := card()
	if len(read.Quota) != 2 || !slices.Equal(read.LastQuota, read.Quota) || read.QuotaFailed || !read.AutoCandidate {
		t.Fatal(read)
	}
	_, err := s.db.Exec(`UPDATE exclusive_accounts SET ends_at=?,quota_json=json_set(quota_json,'$[0].resetAt',?,'$[1].resetAt',?) WHERE id=?`,
		f.unix(500*time.Hour), FormatTime(f.unix(5*time.Hour)), FormatTime(f.unix(100*time.Hour)), id)
	exclusiveOK(t, err)
	// One window after the other is reset, and nobody reads.
	for i, wait := range []time.Duration{5 * time.Hour, 95 * time.Hour} {
		f.now = f.now.Add(wait)
		c := card()
		if len(c.LastQuota) != 2 || c.LastQuota[0].Remaining != 70 || c.LastQuota[1].Remaining != 41 || c.QuotaUpdatedAt != read.QuotaUpdatedAt {
			t.Fatal("the last reading is gone", c)
		}
		if len(c.Quota) != 1-i || c.AutoCandidate || c.QuotaValidUntil != "" {
			t.Fatal("an old reading counts", c)
		}
		if c.QuotaError == "" || c.QuotaFailed {
			t.Fatal("a reset is no failure", c)
		}
	}
	_, err = s.db.Exec(`UPDATE exclusive_accounts SET quota_error='no answer',sample_id='' WHERE id=?`, id)
	exclusiveOK(t, err)
	lost := loadExclusiveTest(t, s, id)
	s.noteFailure(&lost, failedServer, true)
	if c := card(); !c.QuotaFailed || len(c.LastQuota) != 2 {
		t.Fatal(c)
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

// The history hears of every complete reading once it is stored, whoever made
// it, and nothing that happens there reaches the reading.
func TestReadingsAreTold(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	var told []QuotaReading
	s.SetOnQuotaRead(func(r QuotaReading) { told = append(told, r); panic("the history is broken") })
	one := func(id, tenant string, five float64) {
		t.Helper()
		if len(told) != 1 || told[0].CardID != id || told[0].TenantID != tenant || told[0].At != f.unix(0) || len(told[0].Windows) != 2 || told[0].Windows[0].Remaining != five {
			t.Fatalf("told %+v", told)
		}
		if c := loadExclusiveTest(t, s, id); c.Quota[0].Remaining != five {
			t.Fatal("not stored", c.Quota)
		}
		told = nil
	}
	f.signsIn(ClientLoginOn)
	u := exclusiveUser(t, s, "owner")
	d := f.laptop(u)
	stock := f.readyCard("stock", "plus")
	one(stock.ID, "", 100)
	id := f.unseen("own", "plus")
	exclusiveOK(t, s.AssignExclusive(id, u, "platform"))
	f.signIn(u, d, id, "own")
	told = nil
	q := func(five float64) QuotaSnapshot {
		return QuotaSnapshot{HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, PrimaryUsedPercent: five, HasSecondaryWindow: true, SecondaryWindowSeconds: 604800, SecondaryUsedPercent: 5}
	}
	_, err := s.SaveDeviceQuota(u, d, id, "plus", q(10), "")
	exclusiveOK(t, err)
	one(id, u, 90)
	f.now = f.now.Add(time.Minute)
	own, err := s.OwnLogins(id)
	exclusiveOK(t, err)
	exclusiveOK(t, s.SaveOwnQuota(own[0], q(20), ""))
	one(id, u, 80)

	// Neither a failure nor an answer that has been overtaken is a reading.
	late := q(1)
	late.ReadAt = f.now.Add(-time.Second).UnixMilli()
	_, err = s.SaveDeviceQuota(u, d, id, "plus", late, "")
	exclusiveOK(t, err)
	exclusiveOK(t, s.SaveOwnQuota(own[0], late, ""))
	f.now = f.now.Add(time.Minute)
	_, err = s.SaveDeviceQuota(u, d, id, "plus", QuotaSnapshot{}, "no answer")
	exclusiveOK(t, err)
	exclusiveOK(t, s.SaveOwnQuota(own[0], QuotaSnapshot{}, "no answer"))
	if len(told) != 0 {
		t.Fatalf("told %+v", told)
	}
	s.SetOnQuotaRead(nil)
	f.sample(stock.ID, 3, 4)

	gone, err := s.MissingAccounts(t.Context(), []string{id, "exc_unknown", stock.ID})
	if err != nil || !slices.Equal(gone, []string{"exc_unknown"}) {
		t.Fatal(gone, err)
	}
}

func TestDeviceQuotaHistoryUsesCommittedTime(t *testing.T) {
	f := newPoolFixture(t)
	f.signsIn(ClientLoginOn)
	u := exclusiveUser(t, f.st, "owner")
	d := f.laptop(u)
	id := f.unseen("own", "plus")
	exclusiveOK(t, f.st.AssignExclusive(id, u, "platform"))
	f.signIn(u, d, id, "own")
	f.st.SetClock(func() time.Time {
		f.now = f.now.Add(time.Second)
		return f.now
	})
	var told QuotaReading
	f.st.SetOnQuotaRead(func(r QuotaReading) { told = r })
	q := QuotaSnapshot{HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, HasSecondaryWindow: true, SecondaryWindowSeconds: 604800, ReadAt: f.now.Add(time.Hour).UnixMilli()}
	_, err := f.st.SaveDeviceQuota(u, d, id, "plus", q, "")
	exclusiveOK(t, err)
	var stored int64
	exclusiveOK(t, f.st.db.QueryRow("SELECT quota_updated_at FROM exclusive_accounts WHERE id=?", id).Scan(&stored))
	if told.At != stored {
		t.Fatalf("history time %d differs from stored time %d", told.At, stored)
	}
}

// A card is only called unreadable while somebody tries to read it and goes on
// failing. The last check of a computer that was switched off proves nothing.
func TestSwitchedOffComputerIsNoFailure(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	f.signsIn(ClientLoginOn)
	u := exclusiveUser(t, s, "owner")
	d := f.laptop(u)
	id := f.unseen("own", "plus")
	exclusiveOK(t, s.AssignExclusive(id, u, "platform"))
	_, err := s.db.Exec("UPDATE exclusive_accounts SET ends_at=? WHERE id=?", f.unix(1000*time.Hour), id)
	exclusiveOK(t, err)
	f.signIn(u, d, id, "own")
	q := QuotaSnapshot{HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, PrimaryUsedPercent: 30, HasSecondaryWindow: true, SecondaryWindowSeconds: 604800, SecondaryUsedPercent: 5}
	read := func(problem string) {
		t.Helper()
		_, err := s.SaveDeviceQuota(u, d, id, "plus", q, problem)
		exclusiveOK(t, err)
	}
	// The console and the owner's page say the same, and both keep the numbers.
	failed := func(want bool, why string) {
		t.Helper()
		for _, snap := range []DashboardSnapshot{mustSnap(t, s, "platform", ""), mustSnap(t, s, "tenant", u)} {
			c := snap.ExclusiveAccounts[0]
			if c.QuotaFailed != want || len(c.LastQuota) != 2 || c.LastQuota[0].Remaining != 70 {
				t.Fatalf("%s: failed %v, last %v", why, c.QuotaFailed, c.LastQuota)
			}
		}
	}
	keepFailing := func(d time.Duration) {
		t.Helper()
		for end := f.now.Add(d); f.now.Before(end); f.now = f.now.Add(2 * time.Minute) {
			read("no answer")
		}
	}
	read("")
	f.now = f.now.Add(10 * time.Minute)
	read("no answer")
	failed(false, "one failure")
	for range 3 { // off for the night
		f.now = f.now.Add(4 * time.Hour)
		failed(false, "switched off right after a failure")
	}
	// In the morning the first checks fail until the network is there.
	keepFailing(6 * time.Minute)
	failed(false, "just switched on")
	keepFailing(50 * time.Minute)
	failed(false, "not yet an hour")
	keepFailing(10 * time.Minute)
	failed(true, "on, and nothing but failures for an hour")
	f.now = f.now.Add(11 * time.Minute)
	failed(false, "switched off again")
	keepFailing(70 * time.Minute)
	failed(true, "on and failing again")
	read("")
	failed(false, "it works")

	// After a restart nothing is known, and it takes another hour.
	keepFailing(70 * time.Minute)
	s.failed = nil
	failed(false, "restarted")
	keepFailing(70 * time.Minute)
	failed(true, "an hour after the restart")
}

// The server is always on, so its failures count as before. That has nothing to
// do with the computers of the owner.
func TestServerFailuresCountAtOnce(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	u := exclusiveUser(t, s, "owner")
	id := f.assign(u, "served", "plus")
	fail := func() {
		t.Helper()
		_, err := s.SaveExclusiveQuota(loadExclusiveTest(t, s, id), "plus", QuotaSnapshot{}, "no answer", false)
		exclusiveOK(t, err)
	}
	failed := func() bool { return mustSnap(t, s, "platform", "").ExclusiveAccounts[0].QuotaFailed }
	if failed() {
		t.Fatal("nothing has failed")
	}
	f.now = f.now.Add(10 * time.Minute)
	fail()
	if !failed() {
		t.Fatal("not told")
	}
	f.now = f.now.Add(15 * time.Minute) // its longest wait
	if !failed() {
		t.Fatal("forgotten between two checks")
	}
	fail()
	f.sample(id, 1, 2)
	if failed() {
		t.Fatal("it works again")
	}
}

// ownReader is a card that its owner's computer reads.
type ownReader struct {
	*poolFixture
	user, device, card string
}

func newOwnReader(t *testing.T) *ownReader {
	t.Helper()
	f := newPoolFixture(t)
	f.signsIn(ClientLoginOn)
	r := &ownReader{poolFixture: f, user: exclusiveUser(t, f.st, "owner")}
	r.device, r.card = f.laptop(r.user), f.unseen("own", "plus")
	exclusiveOK(t, f.st.AssignExclusive(r.card, r.user, "platform"))
	_, err := f.st.db.Exec("UPDATE exclusive_accounts SET ends_at=? WHERE id=?", f.unix(1000*time.Hour), r.card)
	exclusiveOK(t, err)
	f.signIn(r.user, r.device, r.card, "own")
	return r
}

// both returns the card as the console and as its owner see it.
func (r *ownReader) both() (cards [2]ExclusiveCard) {
	r.t.Helper()
	cards[0] = mustSnap(r.t, r.st, "platform", "").ExclusiveAccounts[0]
	cards[1] = mustSnap(r.t, r.st, "tenant", r.user).ExclusiveAccounts[0]
	return cards
}

func (r *ownReader) failed(want bool, why string) {
	r.t.Helper()
	for _, c := range r.both() {
		if c.QuotaFailed != want {
			r.t.Fatal(why, c.QuotaFailed)
		}
	}
}

func (r *ownReader) read(q QuotaSnapshot, problem string, every, total time.Duration) {
	r.t.Helper()
	for end := r.now.Add(total); r.now.Before(end); r.now = r.now.Add(every) {
		_, err := r.st.SaveDeviceQuota(r.user, r.device, r.card, "plus", q, problem)
		exclusiveOK(r.t, err)
	}
}

// OpenAI answers, but a limit is missing. The computer takes that for a success
// and asks again as usual, which is not often.
func TestIncompleteAnswersAreFailures(t *testing.T) {
	half := QuotaSnapshot{HasSecondaryWindow: true, SecondaryWindowSeconds: 604800, SecondaryUsedPercent: 5}
	for _, every := range []time.Duration{10*time.Minute + 20*time.Second, 31 * time.Minute} {
		r := newOwnReader(t)
		r.read(half, "", every, 30*time.Minute)
		r.failed(false, "not yet an hour")
		r.read(half, "", every, time.Hour)
		r.failed(true, "an hour of them")
		r.now = r.now.Add(time.Hour)
		r.failed(false, "switched off")
	}
}

// The order of checks in memory is that of the database.
func TestOwnQuotaWaitsForOtherChecks(t *testing.T) {
	r := newOwnReader(t)
	own, err := r.st.OwnLogins(r.card)
	exclusiveOK(t, err)
	r.st.exclusiveMu.Lock()
	done := make(chan error, 1)
	go func() { done <- r.st.SaveOwnQuota(own[0], QuotaSnapshot{}, "no answer") }()
	select {
	case <-done:
		r.st.exclusiveMu.Unlock()
		t.Fatal("did not wait")
	case <-time.After(100 * time.Millisecond):
	}
	r.st.exclusiveMu.Unlock()
	exclusiveOK(t, <-done)
}

func TestFailuresBelongToOneOwnerAndSignIn(t *testing.T) {
	r := newOwnReader(t)
	r.read(QuotaSnapshot{}, "no answer", 2*time.Minute, 70*time.Minute)
	r.failed(true, "failing")
	r.signIn(r.user, r.device, r.card, "again")
	r.read(QuotaSnapshot{}, "no answer", 2*time.Minute, 6*time.Minute)
	r.failed(false, "just signed in again")
	r.read(QuotaSnapshot{}, "no answer", 2*time.Minute, 70*time.Minute)
	r.failed(true, "failing with the new sign-in")
	// Delivered anew, to the same user even.
	_, err := r.st.db.Exec("UPDATE exclusive_accounts SET service_started_at=? WHERE id=?", r.unix(0), r.card)
	exclusiveOK(t, err)
	r.failed(false, "of the delivery before")
	r.read(QuotaSnapshot{}, "no answer", 2*time.Minute, 6*time.Minute)
	r.failed(false, "just delivered")
}

func TestFailuresAndTheClock(t *testing.T) {
	r := newOwnReader(t)
	r.read(QuotaSnapshot{}, "no answer", 2*time.Minute, 70*time.Minute)
	r.failed(true, "failing")
	r.now = r.now.Add(-3 * time.Hour) // it was wrong
	r.failed(false, "before the first failure")
	card := loadExclusiveTest(t, r.st, r.card)
	for i := range 36 {
		if got := r.st.unreadable(&card, r.unix(0)); got != (i >= 30) {
			t.Fatal("by the right clock", i, got)
		}
		r.st.noteFailure(&card, failedKnown, false)
		r.now = r.now.Add(2 * time.Minute)
	}

	// Nothing is kept of cards that nobody reads any more.
	for i := range 50 {
		r.st.noteFailure(&ExclusiveCard{ID: fmt.Sprint("gone", i)}, failedKnown, false)
	}
	r.now = r.now.Add(time.Hour)
	r.st.noteFailure(&ExclusiveCard{ID: "next"}, failedKnown, false)
	if n := len(r.st.failed); n != 1 {
		t.Fatal("kept", n)
	}
}

// OpenAI ends the only sign-in. The computer stops reading, so that is what has
// to be said, and not only until its last failure is forgotten.
func TestLostSignInIsTold(t *testing.T) {
	r := newOwnReader(t)
	s := r.st
	lost := func(want bool, why string) {
		t.Helper()
		for _, c := range r.both() {
			if c.SigninLost != want || c.Status != "assigned" {
				t.Fatal(why, c.SigninLost, c.Status)
			}
		}
	}
	lost(false, "signed in")
	exclusiveOK(t, s.LoseDeviceLogin(r.user, r.device, r.card, 1))
	lost(true, "refused")
	r.now = r.now.Add(48 * time.Hour)
	lost(true, "two days later")

	other := r.laptop(r.user)
	lost(true, "another computer that has never signed in")
	r.signIn(r.user, other, r.card, "other")
	lost(false, "another computer goes on")
	exclusiveOK(t, s.LoseDeviceLogin(r.user, other, r.card, 1))
	lost(true, "both are refused")
	r.signIn(r.user, r.device, r.card, "again")
	lost(false, "signed in again")

	// Whoever leaves on purpose knows it.
	_, err := s.db.Exec("UPDATE exclusive_logins SET state='ended',enc_tokens=NULL WHERE card_id=?", r.card)
	exclusiveOK(t, err)
	lost(false, "signed out")
	never := r.unseen("never", "plus")
	exclusiveOK(t, s.AssignExclusive(never, r.user, "platform"))
	for _, c := range mustSnap(t, s, "platform", "").ExclusiveAccounts {
		if c.SigninLost {
			t.Fatal("never signed in to", c.ID)
		}
	}
}

// The same for the server's own login. Its owner could sign in on a computer,
// so the card stays delivered, and nobody reads it any more.
func TestLostServerLoginIsTold(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	f.signsIn(ClientLoginOn)
	u := exclusiveUser(t, s, "owner")
	d := f.laptop(u)
	id := f.assign(u, "served", "plus")
	_, err := s.db.Exec("UPDATE exclusive_accounts SET ends_at=? WHERE id=?", f.unix(1000*time.Hour), id)
	exclusiveOK(t, err)
	lost := func(want bool, why string) {
		t.Helper()
		for _, c := range []ExclusiveCard{mustSnap(t, s, "platform", "").ExclusiveAccounts[0], mustSnap(t, s, "tenant", u).ExclusiveAccounts[0]} {
			if c.SigninLost != want || c.Status != "assigned" {
				t.Fatal(why, c.SigninLost, c.Status)
			}
		}
	}
	lost(false, "the server reads it")
	_, err = s.SaveExclusiveQuota(loadExclusiveTest(t, s, id), "plus", QuotaSnapshot{}, "refused", true)
	exclusiveOK(t, err)
	lost(true, "refused")
	s.failed = nil // a restart
	f.now = f.now.Add(61 * time.Minute)
	lost(true, "an hour later")
	// The page of the owner has to name the card: the computer has lost it.
	if c := mustSnap(t, s, "tenant", u).Devices[0]; c.ExclusiveCurrentID != "" || !slices.Contains(c.ExclusiveNeedsLogin, id) {
		t.Fatal(c.ExclusiveCurrentID, c.ExclusiveNeedsLogin)
	}
	f.signIn(u, d, id, "own")
	lost(false, "its owner has signed in, the server's login does not matter")
	_, err = s.db.Exec("UPDATE exclusive_logins SET state='ended',enc_tokens=NULL WHERE card_id=?", id)
	exclusiveOK(t, err)
	lost(false, "and has signed out")
}
