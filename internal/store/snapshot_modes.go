package store

import (
	"database/sql"
)

// TenantModeSnapshot is the access-mode section of a TenantSnapshot.
type TenantModeSnapshot struct {
	AccessMode          string   `json:"accessMode"`
	SingleAccountID     string   `json:"singleAccountId"`
	SingleAccountLabel  string   `json:"singleAccountLabel"`
	CurrentAccountID    string   `json:"currentAccountId"`
	CurrentAccountLabel string   `json:"currentAccountLabel"`
	SwapPolicy          string   `json:"swapPolicy"`
	SwapAutoTriggers    []string `json:"swapAutoTriggers"`
	SwapSilentAuto      bool     `json:"swapSilentAuto"`
	SwapDailyLimit      int      `json:"swapDailyLimit"`
}

// AccountHealthSnapshot is the health/visibility section of an AccountSnapshot.
type AccountHealthSnapshot struct {
	ShowActiveUsers  bool   `json:"showActiveUsers"`
	HealthStatus     string `json:"healthStatus"`
	HealthCode       string `json:"healthCode"`
	HealthReason     string `json:"healthReason"`
	HealthProbeLevel string `json:"healthProbeLevel"`
	HealthCheckedAt  string `json:"healthCheckedAt"`
	RateLimitResetAt string `json:"rateLimitResetAt"`
}

// decorateSnapshotTx adds access modes, health, the active-user visibility
// switch and swap requests, then applies tenant-side visibility rules.
func (s *Store) decorateSnapshotTx(tx *sql.Tx, snap *DashboardSnapshot, tenantID string) error {
	labels := map[string]string{}
	for _, a := range snap.Accounts {
		labels[a.ID] = a.Label
	}
	label := func(id string) string {
		if id == "" {
			return ""
		}
		if l, ok := labels[id]; ok {
			return l
		}
		var l, email string
		_ = tx.QueryRow(`SELECT label, email FROM accounts WHERE id=? AND deleted_at=0`, id).Scan(&l, &email)
		if tenantID != "" {
			return TenantAccountName(email)
		}
		return l
	}

	now := s.now().Unix()
	var access *TenantAccess
	for i := range snap.Tenants {
		t, err := scanTenantAccess(tx.QueryRow(`SELECT `+tenantAccessCols+` FROM tenants WHERE id=?`, snap.Tenants[i].ID))
		if err != nil {
			return err
		}
		curID := t.CurrentAccountID
		if curID != "" && t.AccessMode == AccessPoolManaged {
			if ok, _, err := effectivePoolExpiryTx(tx, t.TenantID, curID, now); err == nil && !ok {
				curID = ""
				t.CurrentAccountID = ""
			}
		}
		snap.Tenants[i].TenantModeSnapshot = TenantModeSnapshot{
			AccessMode: t.AccessMode, SingleAccountID: t.SingleAccountID, SingleAccountLabel: label(t.SingleAccountID),
			CurrentAccountID: curID, CurrentAccountLabel: label(curID),
			SwapPolicy: t.SwapPolicy, SwapAutoTriggers: t.SwapAutoTriggers, SwapSilentAuto: t.SwapSilentAuto, SwapDailyLimit: t.SwapDailyLimit,
		}
		if tenantID != "" && t.TenantID == tenantID {
			access = &t
		}
	}

	showPool := map[string]bool{}
	rows, err := tx.Query(`SELECT id, show_active_users FROM pools`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id string
		var show int
		if err := rows.Scan(&id, &show); err != nil {
			rows.Close()
			return err
		}
		showPool[id] = show != 0
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range snap.Pools {
		snap.Pools[i].ShowActiveUsers = showPool[snap.Pools[i].ID]
	}

	for i := range snap.Accounts {
		a := &snap.Accounts[i]
		h, err := getAccountHealth(tx, a.ID)
		if err != nil {
			return err
		}
		if tenantID == "" {
			a.AccountHealthSnapshot = AccountHealthSnapshot{
				ShowActiveUsers: true, HealthStatus: h.Status, HealthCode: h.Code, HealthReason: s.sanitizeText(h.Reason),
				HealthProbeLevel: h.ProbeLevel, HealthCheckedAt: FormatTime(h.CheckedAt), RateLimitResetAt: FormatTime(h.RateLimitResetAt),
			}
			continue
		}
		status, reason := tenantHealthText(h.Status)
		a.AccountHealthSnapshot = AccountHealthSnapshot{HealthStatus: status, HealthReason: reason, HealthCheckedAt: FormatTime(h.CheckedAt)}
		if status == HealthRateLimited {
			a.RateLimitResetAt = FormatTime(h.RateLimitResetAt)
		}
		if access != nil && access.AccessMode != AccessSingle {
			for _, pid := range a.PoolIDs {
				if showPool[pid] {
					a.ShowActiveUsers = true
				}
			}
		}
		if !a.ShowActiveUsers {
			a.ActiveUsers = 0 // never leak the concurrency count through the API
		}
	}

	if access != nil && access.AccessMode != AccessPoolFree {
		// Single and managed tenants only ever see their one bound account.
		target := access.TargetAccountID()
		kept := []AccountSnapshot{}
		for _, a := range snap.Accounts {
			if a.ID == target {
				kept = append(kept, a)
			}
		}
		snap.Accounts = kept
		snap.Pools = []PoolSnapshot{}
		snap.Summary.TotalAccounts, snap.Summary.IdleAccounts, snap.Summary.SharedAccounts = 0, 0, 0
		snap.Summary.LeasedAccounts, snap.Summary.AlertAccounts = 0, 0
		for _, a := range kept {
			snap.Summary.TotalAccounts++
			switch a.Mode {
			case ModeIdle:
				snap.Summary.IdleAccounts++
			case ModeShared:
				snap.Summary.SharedAccounts++
			case ModeLeased:
				snap.Summary.LeasedAccounts++
			case ModeNeedsRelogin, ModeLeaseLost:
				snap.Summary.AlertAccounts++
			}
		}
		for i := range snap.Tenants {
			if snap.Tenants[i].ID == tenantID {
				if access.AccessMode == AccessSingle {
					snap.Tenants[i].PoolIDs = []string{}
					snap.Tenants[i].Pools = []TenantPoolSnapshot{}
				}
			}
		}
	}

	swaps, pending, err := s.listSwapRequestsTx(tx, tenantID)
	if err != nil {
		return err
	}
	snap.SwapRequests = swaps
	snap.Summary.PendingSwapRequests = pending
	return nil
}
