package scheduler

import (
	"context"
	"errors"
	"log"

	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// RunBudgetSwapPass handles every pool_managed tenant with an enforced
// personal pool budget: a current account that is confirmed banned, has
// really exhausted a usage window, or whose personal account budget is used
// up is replaced inside the same pool; tenants waiting for an account resume
// once the pool can serve them again. A used-up pool budget always stops
// first, and tenants without an enforced pool budget are never touched.
//
// It is safe to call after every accounting update or inspection. Before
// cleaning up grants of a used-up single account, call it first so devices
// rotate atomically to the replacement.
func (c *Coordinator) RunBudgetSwapPass(ctx context.Context) {
	defer c.lockKey("budget-swap")()
	if err := c.store.CancelStaleBudgetWaits(); err != nil {
		log.Printf("budget swap waits: %s", oauth.SanitizeError(err))
	}
	tenants, err := c.store.ListBudgetSwapTenants()
	if err != nil {
		log.Printf("budget swap list: %s", oauth.SanitizeError(err))
		return
	}
	for _, t := range tenants {
		if ctx.Err() != nil {
			return
		}
		switch {
		case t.Stop || t.Deferred:
		case t.CurrentAccountID != "" && t.Trigger != "":
			c.budgetSwapTenant(ctx, t.TenantID, t.CurrentAccountID)
		case t.CurrentAccountID == "" && t.Waiting:
			c.budgetResumeTenant(ctx, t.TenantID)
		}
	}
}

func (c *Coordinator) budgetSwapTenant(ctx context.Context, tenantID, old string) {
	defer c.lockTenant(tenantID)()
	if _, err := c.budgetSwapLocked(ctx, tenantID, old); err != nil && !errors.Is(err, store.ErrBudgetSwapLocked) && !errors.Is(err, store.ErrForbidden) {
		log.Printf("budget swap %s: %s", tenantID, oauth.SanitizeError(err))
	}
}

// budgetSwapLocked requires the tenant lock.
func (c *Coordinator) budgetSwapLocked(ctx context.Context, tenantID, old string) (store.BudgetSwapResult, error) {
	res, err := c.store.CommitBudgetSwapTx(tenantID, old)
	if err != nil {
		return res, err
	}
	c.afterBudgetResultLocked(ctx, tenantID, res)
	return res, nil
}

func (c *Coordinator) budgetResumeTenant(ctx context.Context, tenantID string) {
	defer c.lockTenant(tenantID)()
	res, err := c.store.ResumeBudgetWaitTx(tenantID)
	if err != nil {
		if !errors.Is(err, store.ErrForbidden) {
			log.Printf("budget resume %s: %s", tenantID, oauth.SanitizeError(err))
		}
		return
	}
	c.afterBudgetResultLocked(ctx, tenantID, res)
}

func (c *Coordinator) afterBudgetResultLocked(ctx context.Context, tenantID string, res store.BudgetSwapResult) {
	switch {
	case res.Swapped:
		// Every device of the tenant follows the same new account.
		c.syncTenantDevicesLocked(ctx, tenantID, "")
		c.notifyTenantDevices(tenantID)
	case res.Waiting, res.Stopped:
		c.notifyTenantDevices(tenantID)
	}
}

// budgetLegacySkip reports whether the legacy silent swap must leave this
// state to the budget pass: banned and exhausted accounts of enforced
// tenants never consume the automatic swap allowance, and a plain 429 only
// asks for another review.
func budgetLegacySkip(pool, state string) bool {
	return pool != "" && (state == store.HealthBanned || state == store.HealthRateLimited)
}
