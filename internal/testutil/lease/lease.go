// Package lease hands accounts over to a computer together with their refresh
// token, as servers before 0.7 did. Tests use it to cover how such leases,
// which are still out there, are kept, returned and lost.
package lease

import (
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/scheduler"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func Issue(t testing.TB, st *store.Store, c *scheduler.Coordinator, account, device string, minutes int) store.Grant {
	t.Helper()
	if _, _, err := c.RefreshAccount(t.Context(), account, "test"); err != nil {
		t.Fatal(err)
	}
	acc, bundle, err := st.GetAccountTokens(account)
	if err != nil {
		t.Fatal(err)
	}
	g, _, err := st.CreateLeaseGrant(account, device, "", minutes, acc.Generation, bundle, acc.ATExpiresAt, "platform")
	if err != nil {
		t.Fatal(err)
	}
	c.PushCurrentStateToDevice(device)
	return g
}
