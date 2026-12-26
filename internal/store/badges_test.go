package store

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/badges"
)

func TestBadgeBatchResume(t *testing.T) {
	f := newShop(t)
	s := f.st
	ctx := t.Context()
	exclusiveOK(t, s.SetBadgeMode("all", "admin"))
	for id := 'a'; id <= 'r'; id++ {
		_, err := s.db.Exec("INSERT INTO tenants(id,name,created_at) VALUES(?1,?1,?2)", string(id), f.now.Unix())
		exclusiveOK(t, err)
	}
	batch := func(after string) []string {
		t.Helper()
		ids, err := s.BadgeBatch(ctx, after)
		exclusiveOK(t, err)
		return ids
	}
	first := batch("")
	if len(first) != 16 || !slices.Equal(batch(first[15]), []string{"q", "r"}) {
		t.Fatal(first)
	}
	for _, id := range first[:3] {
		exclusiveOK(t, s.SaveBadges(ctx, id, badges.Result{}))
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.SaveBadges(cancelled, "d", badges.Result{}); err == nil {
		t.Fatal("cancelled task completed")
	}
	if ids := batch(""); len(ids) != 15 || ids[0] != "d" {
		t.Fatal(ids)
	}
	f.now = f.now.Add(time.Minute)
	if ids := batch(""); !slices.Equal(ids, first) {
		t.Fatal(ids)
	}
}

func TestBadgeIdleSkipsWritesButNotAnniversaryOrMidnight(t *testing.T) {
	f := newShop(t)
	s := f.st
	id := f.user("tester", "")
	f.now = time.Date(2026, 12, 26, 23, 59, 59, 0, badges.Beijing)
	created := f.now
	_, err := s.db.Exec("UPDATE tenants SET created_at=? WHERE id=?", created.Unix(), id)
	exclusiveOK(t, err)
	exclusiveOK(t, s.SetBadgeMode("all", "admin"))
	r := badges.Usage([]badges.Day{{Date: "2026-12-26", Tokens: 12}})
	save := func() BadgeAlbum {
		t.Helper()
		exclusiveOK(t, s.SaveBadges(t.Context(), id, r))
		a, err := s.Badges(id)
		exclusiveOK(t, err)
		return a
	}
	changes := func() int {
		var n int
		exclusiveOK(t, s.db.QueryRow("SELECT total_changes()").Scan(&n))
		return n
	}
	save()
	before := changes()
	f.now = created.Add(time.Minute)
	if a := save(); a.Streak != 1 || a.Remaining != 28 {
		t.Fatal(a)
	}
	f.now = created.AddDate(0, 0, 28).Add(-time.Second)
	if a := save(); a.Streak != 0 || len(a.Awards) != 2 || changes() != before {
		t.Fatal("unchanged input rewrote progress or awarded too early", a)
	}
	f.now = f.now.Add(time.Second)
	if a := save(); !slices.Contains(a.Awards, badges.Award{ID: "rabbit", Date: "2027-01-23"}) {
		t.Fatal(a)
	}
	before = changes()
	f.now = f.now.Add(time.Minute)
	save()
	if changes() != before {
		t.Fatal("already awarded anniversary wrote again")
	}
	// Equal totals need not mean equal achievements.
	r = badges.Usage([]badges.Day{{Date: "2026-12-26", Tokens: 12, Morning: true}})
	if a := save(); !slices.Contains(a.Awards, badges.Award{ID: "dawn", Date: "2026-12-26"}) {
		t.Fatal(a)
	}
}

func TestBadgeAck(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	id := exclusiveUser(t, s, "owner")
	device := f.device(id)
	f.assign(id, "one", "plus")
	exclusiveOK(t, s.EvaluateExclusive(id))
	g := f.activeGrant(device)
	exclusiveOK(t, s.RecordGrantPush(g.ID))
	exclusiveOK(t, s.SetBadgeMode("all", "admin"))
	sail := func() bool {
		t.Helper()
		exclusiveOK(t, s.SaveBadges(t.Context(), id, badges.Result{}))
		a, err := s.Badges(id)
		exclusiveOK(t, err)
		return slices.Contains(a.Awards, badges.Award{ID: "sail"})
	}
	if sail() {
		t.Fatal("push without acknowledgement")
	}
	card := mustSnap(t, s, "tenant", id).ExclusiveAccounts[0]
	exclusiveOK(t, s.RecordGrantAck(g.ID, device, card.Generation))
	if !sail() {
		t.Fatal("missing acknowledgement")
	}
}

func TestBadgeProgress(t *testing.T) {
	f := newShop(t)
	s := f.st
	id := f.user("tester", "")
	ctx := t.Context()
	f.now = time.Date(2026, 12, 26, 10, 0, 0, 0, badges.Beijing)
	album := func() BadgeAlbum { a, err := s.Badges(id); exclusiveOK(t, err); return a }
	if album().Enabled {
		t.Fatal("default on")
	}
	exclusiveOK(t, s.SetBadgeMode("test", "admin"))
	if album().Enabled {
		t.Fatal("not an insider")
	}
	markInsider(t, s, id, true)
	if a := album(); !a.Enabled || a.Ready {
		t.Fatal(a)
	}
	_, err := s.db.Exec("UPDATE tenants SET created_at=? WHERE id=?", f.now.AddDate(0, 0, -3).Unix(), id)
	exclusiveOK(t, err)
	r := badges.Usage([]badges.Day{{Date: "2026-12-25", Tokens: 100_000_000}})
	exclusiveOK(t, s.SaveBadges(ctx, id, r))
	if a := album(); !a.Ready || a.Pending || a.Remaining != 25 || len(a.Awards) != 2 || a.Streak != 1 {
		t.Fatal(a)
	}
	if ids, err := s.BadgeBatch(ctx, ""); err != nil || slices.Contains(ids, id) {
		t.Fatal(ids, err)
	}
	f.now = f.now.Add(14 * time.Hour)
	r = badges.Usage([]badges.Day{{Date: "2026-12-24", Tokens: 100_000_000, Morning: true, Night: true}})
	exclusiveOK(t, s.SaveBadges(ctx, id, r))
	if a := album(); a.Pending || a.Streak != 0 {
		t.Fatal(a)
	}
	if ids, err := s.UpdateBadgeNotifications(id, nil); err != nil || len(ids) != 0 {
		t.Fatal(ids, err)
	}
	f.now = f.now.Add(10 * time.Hour)
	if !album().Pending {
		t.Fatal("missing morning batch")
	}
	var wg sync.WaitGroup
	ch := make(chan int, 8)
	for range cap(ch) {
		wg.Go(func() {
			ids, err := s.UpdateBadgeNotifications(id, nil)
			if err != nil {
				t.Error(err)
			}
			ch <- len(ids)
		})
	}
	wg.Wait()
	close(ch)
	got := 0
	for n := range ch {
		if n != 0 && n != 2 {
			t.Fatal(n)
		}
		got += n
	}
	if got != 2 {
		t.Fatal(got)
	}
	off := false
	_, err = s.UpdateBadgeNotifications(id, &off)
	exclusiveOK(t, err)
	f.now = f.now.AddDate(0, 0, 28)
	exclusiveOK(t, s.SaveBadges(ctx, id, badges.Result{}))
	a := album()
	if len(a.Awards) != 5 || a.Pending || a.Notify || !slices.Contains(a.Awards, badges.Award{ID: "summit", Date: "2026-12-25"}) {
		t.Fatal(a)
	}
	if _, err = s.db.Exec("DELETE FROM tenants WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	var n int
	exclusiveOK(t, s.db.QueryRow("SELECT (SELECT COUNT(*) FROM badge_progress)+(SELECT COUNT(*) FROM badge_awards)").Scan(&n))
	if n != 0 {
		t.Fatal(n)
	}
}

func TestBadgeRenewal(t *testing.T) {
	f, id, _, order, renewal := renewed(t)
	exclusiveOK(t, f.st.SetBadgeMode("all", "admin"))
	check := func(earned bool) {
		t.Helper()
		exclusiveOK(t, f.st.SaveBadges(t.Context(), id, badges.Result{}))
		a, err := f.st.Badges(id)
		exclusiveOK(t, err)
		if slices.ContainsFunc(a.Awards, func(w badges.Award) bool { return w.ID == "book" }) != earned {
			t.Fatal(a)
		}
	}
	check(false)
	if a, err := f.st.Badges(id); err != nil || !a.Renewable {
		t.Fatal("pending renewal must remain visible", a, err)
	}
	exclusiveOK(t, f.st.CancelOrder(renewal.ID, id, "tenant:"+id, ""))
	check(false)
	f.buy(id, f.renewal(900), order.ID)
	f.now = time.Unix(order.ends, 0).Add(-lead)
	f.readyCard("two", "plus")
	f.dispatch()
	check(false)
	if a, err := f.st.Badges(id); err != nil || !a.Renewable {
		t.Fatal("early handover must remain visible", a, err)
	}
	f.now = time.Unix(order.ends, 0)
	check(true)
}
