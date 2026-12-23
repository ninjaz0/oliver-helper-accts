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

			if ref != directPurchaseRevision {
				return
			}
			// Paid under the old rule, not ordered yet: the money is there and
			// nothing has happened to the order.
			w, _, _, _, _, err := s.LookupTenantByCredentials("waiting", "correct horse waiting")
			exclusiveOK(t, err)
			f.wallet(w, 2800, 0)
			if got := f.order(f.orders(w, 1)[0].ID); got.ends != start.Add(33*day).Unix() {
				t.Fatal(got.EndsAt)
			}
		})
	}
}
