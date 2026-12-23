package store

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// Whoever renewed under the old rule keeps the longer term of the old card,
// and a refund still splits it the same way.
func TestUpgradeKeepsOldRenewals(t *testing.T) {
	for _, ref := range []string{directPurchaseRevision, "v0.6.0"} {
		t.Run(ref, func(t *testing.T) {
			if runtime.GOOS == "windows" || exec.Command("git", "rev-parse", "--verify", ref+"^{commit}").Run() != nil {
				t.Skip("requires bash and git history for " + ref)
			}
			dir := t.TempDir()
			seed := exec.Command("bash", "internal/store/testdata/v060.sh", dir, ref, "TestSeedRenewals")
			seed.Dir = "../.."
			if out, err := seed.CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			v, _ := vault.New(make([]byte, 32))
			s, err := Open(filepath.Join(dir, "accts.db"), v)
			exclusiveOK(t, err)
			defer s.Close()
			start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
			f := &shopFixture{poolFixture: &poolFixture{t: t, st: s, now: start.Add(14 * day)}}
			s.SetClock(func() time.Time { return f.now })

			u, _, _, _, _, err := s.LookupTenantByCredentials("renewed", "correct horse renewed")
			exclusiveOK(t, err)
			f.wallet(u, 0, 0)
			list := f.orders(u, 2)
			renewal, o := list[0], f.order(list[1].ID)
			end := start.Add(56 * day).Unix()
			if o.Status != OrderActive || o.ends != end || renewal.Status != OrderEnded || renewal.ParentID != o.ID {
				t.Fatalf("%+v\n%+v", o, renewal)
			}
			if a := loadExclusiveTest(t, s, o.CardID); a.endsUnix != end || a.TenantID != u {
				t.Fatal("the term of the card changed", a.EndsAt)
			}
			raw, err := os.ReadFile(filepath.Join(dir, "quote.json"))
			exclusiveOK(t, err)
			var before RefundQuote
			exclusiveOK(t, json.Unmarshal(raw, &before))
			after, err := s.RefundQuote(o.ID)
			exclusiveOK(t, err)
			// 42 of 56 days are left: the whole renewal and half of the order.
			if !reflect.DeepEqual(before, after) || after.Cash != 2800+12600 || after.Bonus != 1400 {
				t.Fatalf("before %+v, after %+v", before, after)
			}
			if _, err = s.RefundOrder(o.ID, "", "platform"); err != nil {
				t.Fatal(err)
			}
			f.wallet(u, 2800+12600, 1400)

			// Products for other terms are off sale, as they were. The alert says
			// which. A manual service has no term.
			products, err := s.Products(true)
			exclusiveOK(t, err)
			listed := map[string]Product{}
			for _, p := range products {
				listed[p.Name] = p
			}
			if p := listed["month"]; p.Listed || p.Days != 30 || p.Price != 31000 {
				t.Fatalf("%+v", p)
			}
			if p := listed["week"]; p.Listed || p.Days != 7 || p.Price != 900 {
				t.Fatalf("%+v", p)
			}
			if !listed["help"].Listed || !listed["exclusiveplus"].Listed || !listed["exclusive_renewplus"].Listed {
				t.Fatalf("%+v", listed)
			}
			alerts, err := s.Alerts(100)
			exclusiveOK(t, err)
			told := map[string]bool{}
			for _, a := range alerts {
				if a.Kind == "product_unlisted" && !a.Seen {
					told[a.Subject] = true
				}
			}
			if !told[listed["month"].ID] || !told[listed["week"].ID] || told[listed["help"].ID] {
				t.Fatalf("%+v", alerts)
			}

			// Of three renewals that waited for one order the first one stays.
			x, _, _, _, _, err := s.LookupTenantByCredentials("double", "correct horse double")
			exclusiveOK(t, err)
			f.wallet(x, 8000+900-2700, 0) // 27100 and 2700 were paid, 5600 came back
			waits := f.orders(x, 4)
			if waits[0].Status != OrderCancelled || waits[1].Status != OrderCancelled || !waits[2].Pending || waits[2].Bonus != 100 || waits[3].RenewalID != waits[2].ID {
				t.Fatalf("%+v", waits)
			}
			for _, o := range waits[:2] {
				events, err := s.OrderEvents(o.ID)
				exclusiveOK(t, err)
				if o.RefundedCash != 2800 || events[len(events)-1].Actor != "upgrade-0.7.0" {
					t.Fatalf("%+v %+v", o, events)
				}
			}

			if ref != directPurchaseRevision {
				return
			}
			// Paid under the old rule, not ordered yet: a renewal of the new kind.
			w, _, _, _, _, err := s.LookupTenantByCredentials("waiting", "correct horse waiting")
			exclusiveOK(t, err)
			f.wallet(w, 2800, 0)
			exclusiveOK(t, s.SettlePurchases())
			exclusiveOK(t, s.SettlePurchases())
			f.wallet(w, 0, 0)
			got := f.orders(w, 2)
			if !got[0].Pending || got[0].ParentID != got[1].ID || got[0].Days != 28 || got[0].Cash != 2800 || f.order(got[1].ID).ends != start.Add(33*day).Unix() {
				t.Fatalf("%+v", got)
			}
			// Nobody can tell what this one was meant to be.
			c, _, _, _, _, err := s.LookupTenantByCredentials("changed", "correct horse changed")
			exclusiveOK(t, err)
			f.wallet(c, 2700, 0)
			f.orders(c, 1)
			var reason string
			exclusiveOK(t, s.db.QueryRow(`SELECT reason FROM topup_purchases WHERE status='failed'`).Scan(&reason))
			if reason == "" {
				t.Fatal("no reason")
			}
		})
	}
}
