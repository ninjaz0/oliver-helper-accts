package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/budget"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/usagestore"
)

func (s *Server) signalBudget() {
	select {
	case s.budgetWake <- struct{}{}:
	default:
	}
}

// Wakeups coalesce. A periodic pass covers a process exit after event commit,
// calendar boundaries, pool replenishment and changes in device health.
func (s *Server) RunBudgets(ctx context.Context) {
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	prune := time.NewTimer(0)
	defer prune.Stop()
	for ctx.Err() == nil {
		if err := s.reconcileBudgets(ctx); err != nil {
			log.Printf("额度核对失败: %s", oauth.SanitizeError(err))
		}
		select {
		case <-ctx.Done():
			return
		case <-s.budgetWake:
		case <-tick.C:
		case <-prune.C:
			if err := s.store.PruneBudgetHistory(); err != nil {
				log.Printf("额度历史清理失败: %s", oauth.SanitizeError(err))
			}
			prune.Reset(24 * time.Hour)
		}
	}
}

func (s *Server) notifyBudgetStop(tasks []store.BudgetCleanup) {
	if s.hub == nil {
		return
	}
	for _, t := range tasks {
		s.hub.Send(t.DeviceID, hub.ServerMessage{Type: "wipe", ReqID: t.RuleID, GrantID: t.GrantID, AccountID: t.AccountID, DeviceSeq: t.DeviceSeq, Reason: t.Reason})
	}
}

func (s *Server) syncBudgets() (bool, error) {
	s.budgetMu.Lock()
	defer s.budgetMu.Unlock()
	list, err := s.store.BudgetWindows()
	if err != nil || len(list) == 0 {
		return false, err
	}
	if !s.usageOn || s.usageStore == nil {
		return true, store.ErrBudgetData
	}
	windows := make([]budget.Window, len(list))
	for i, b := range list {
		windows[i] = b.Window()
	}
	at := s.store.Now().Unix()
	totals, err := s.usageStore.BudgetTotals(windows)
	if err != nil {
		return true, err
	}
	// This read is serialized with changes to the rules. An older live
	// ledger requires individual review, unlike a delayed caller's result.
	gen := s.usageStore.BudgetGeneration()
	for i, b := range list {
		totals[i].LedgerMismatch = b.Generation != "" && (b.Generation != gen || totals[i].Revision < b.Revision)
	}
	return true, s.store.ApplyBudgetTotals(list, totals, gen, at, s.notifyBudgetStop)
}

func (s *Server) reconcileBudgets(ctx context.Context) error {
	active, syncErr := s.syncBudgets()
	if !active && syncErr == nil {
		return nil
	}
	// Never hold either DB connection or the reconciliation lock over a swap.
	if syncErr == nil && s.coord != nil && s.hub != nil {
		s.coord.RunBudgetSwapPass(ctx)
	}
	tasks, err := s.store.StopBudgetGrants()
	if err == nil {
		s.notifyBudgetStop(tasks)
	}
	return errors.Join(syncErr, err)
}

func (s *Server) visibleBudgets(tenant string, admin bool) ([]store.Budget, error) {
	return s.budgetList(tenant, admin, nil)
}

// remember is only supplied by the Web projection. Device callers never
// receive an account reference, including through nested budget responses.
func (s *Server) budgetList(tenant string, admin bool, remember func(store.Budget)) ([]store.Budget, error) {
	if !admin && tenant == "" {
		return nil, store.ErrForbidden
	}
	if !admin {
		// Pool budgets never apply to exclusive cards; hide retired rules.
		kind, err := s.store.TenantUserKind(tenant)
		if err != nil {
			return nil, err
		}
		if kind == store.UserKindExclusive {
			return []store.Budget{}, nil
		}
	}
	all, err := s.store.Budgets(tenant)
	if err != nil {
		return nil, err
	}
	out := all[:0]
	for _, b := range all {
		if admin {
			if err := s.store.BudgetDiagnostics(&b); err != nil {
				return nil, err
			}
		} else {
			if b.State == "off" {
				continue
			}
			// No hidden upstream account IDs, labels, calibration data or
			// other users' spending on customer and device endpoints.
			if b.Scope == "account" {
				b.Name = "个人账号额度"
			}

		}
		if b.Managed && b.Status == "ok" {
			waiting, err := s.store.BudgetWaitState(b.TenantID)
			if err != nil {
				return nil, err
			}
			if waiting != nil && waiting.PoolID == b.TargetID {
				b.WaitMessage = waiting.Message
				b.NextCheckAt = waiting.NextCheckAt
				b.Status = "waiting"
			}
		}
		if !admin {
			if remember != nil {
				remember(b)
			}
			b.TargetID = ""
		}
		out = append(out, b)
	}
	return out, nil
}

func (s *Server) handleBudgets(w http.ResponseWriter, r *http.Request, a authCtx) {
	id := strings.TrimSpace(r.URL.Query().Get("tenantId"))
	admin := a.role == "platform" && r.URL.Query().Get("view") != "customer"
	if a.role != "platform" {
		if id != "" && id != a.tenantID {
			writeStoreErr(w, store.ErrForbidden)
			return
		}
		id = a.tenantID
	}
	if !admin && id == "" {
		writeErr(w, 400, "客户视图必须指定租户")
		return
	}
	targets := map[string]string{}
	list, err := s.budgetList(id, admin, func(b store.Budget) {
		if b.Scope == "account" {
			targets[b.ID] = b.TargetID
		}
	})
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	type webBudget struct {
		store.Budget
		Estimated        bool                        `json:"estimated,omitempty"`
		Unmetered        []usagestore.UnmeteredUsage `json:"unmetered,omitempty"`
		UnknownReason    string                      `json:"unknownReason"`
		VisibleAccountID string                      `json:"visibleAccountId,omitempty"`
	}
	var visible map[string]store.UsageAccountDisplay
	if len(targets) > 0 {
		visible, err = s.customerAccounts(id)
		if err != nil {
			writeStoreErr(w, err)
			return
		}
	}
	rows := make([]webBudget, 0, len(list))
	for _, b := range list {
		row := webBudget{Budget: b, UnknownReason: b.ReviewReason, Estimated: admin && b.EstimatedRate()}
		if admin && b.ID == r.URL.Query().Get("reviewId") && b.Status == "pending" && b.Calibration != nil && s.usageOn && s.usageStore != nil {
			if c := b.Calibration; c.Radar != nil {
				c.Prices, err = s.store.BudgetPrices(c.PriceVersion)
				if err != nil {
					writeStoreErr(w, err)
					return
				}
			}
			total, missing, err := s.usageStore.BudgetReview(b.Window())
			if err != nil {
				writeUsageErr(w, err)
				return
			}
			if total.Unknown && b.Generation == s.usageStore.BudgetGeneration() && b.Revision == total.Revision {
				row.UnknownReason, row.Unmetered = total.UnknownReason, missing
			}
		}
		if account := targets[b.ID]; account != "" {
			if _, ok := visible[account]; ok {
				row.VisibleAccountID = account
			}
		}
		rows = append(rows, row)
	}
	resp := map[string]any{"budgets": rows, "enabled": s.usageOn && s.usageStore != nil, "available": s.usageAvailable()}
	if admin {
		cal, ids, err := s.store.PublishedBudget()
		if err != nil {
			writeStoreErr(w, err)
			return
		}
		radar, err := s.store.BudgetRadar()
		if err != nil {
			writeStoreErr(w, err)
			return
		}
		resp["planSources"] = budget.Decisions(cal, radar, s.store.Now().Unix())
		failures, err := s.store.FailedBudgetStarts(id)
		if err != nil {
			writeStoreErr(w, err)
			return
		}
		if len(failures) != 0 {
			resp["failedStarts"] = failures
		}
		if cal != nil {
			resp["calibration"] = cal
			resp["accountIds"] = ids
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleBudgetEligibility(w http.ResponseWriter, r *http.Request, a authCtx) {
	tenantID := strings.TrimSpace(r.URL.Query().Get("tenantId"))
	if a.role != "platform" {
		if tenantID != "" && tenantID != a.tenantID {
			writeStoreErr(w, store.ErrForbidden)
			return
		}
		tenantID = a.tenantID
	}
	if tenantID == "" {
		writeErr(w, http.StatusBadRequest, "必须指定租户")
		return
	}
	ids, err := s.store.ListTenantVisibleAccountIDs(tenantID)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	eligibility, err := s.store.EvaluateAccountEligibility(tenantID, ids)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"tenantId": tenantID, "eligibility": eligibility})
}

func (s *Server) handleRetryBudgetStartup(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		DeviceID string `json:"deviceId"`
		FirstAt  int64  `json:"firstAt"`
	}
	if !decodeJSON(w, r, &in, 2048) {
		return
	}
	if err := s.store.RetryBudgetStartup(in.DeviceID, in.FirstAt, a.actor()); err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// The store checks scheduled plan changes inside its write transaction.
// Fresh enforcement also requires a usable source before the first period.
func (s *Server) changeBudget(in store.BudgetInput, actor string) (store.BudgetChange, error) {
	s.budgetMu.Lock()
	defer s.budgetMu.Unlock()
	if in.Mode == "plan" && in.State == "enforce" && budget.PlanFactor(in.Plan) != 0 {
		cal, _, err := s.store.PublishedBudget()
		if err != nil {
			return store.BudgetChange{}, err
		}
		radar, err := s.store.BudgetRadar()
		if err != nil {
			return store.BudgetChange{}, err
		}
		if selected, _ := budget.Select(in.Plan, cal, radar, s.store.Now().Unix()); selected == nil {
			if in.Version != 0 {
				// An unchanged running policy can keep its pinned source.
				current, err := s.store.Budgets(in.TenantID)
				if err != nil {
					return store.BudgetChange{}, err
				}
				for _, b := range current {
					if b.TargetID == in.TargetID && b.Scope == in.Scope && (b.Version != in.Version || (b.Enforced && b.Calibration != nil && b.Plan == in.Plan && !b.Frozen)) {
						return s.store.ChangeBudget(in, actor)
					}
				}
			}
			return store.BudgetChange{}, &store.CodedError{Code: "missing_baseline", Err: fmt.Errorf("%w: 套餐没有可用基准，请先刷新基准", store.ErrConflict)}
		}
	}
	return s.store.ChangeBudget(in, actor)
}

func (s *Server) handleBudgetChange(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in store.BudgetInput
	if !decodeJSON(w, r, &in, 16384) {
		return
	}
	if in.State == "enforce" && (!s.usageOn || s.usageStore == nil) {
		writeErr(w, 503, "用量采集未启用，暂时不能执行额度限制")
		return
	}
	// Reconcile on demand before previewing a reduction. The mutation checks
	// version/period again under the store's immediate write transaction.
	if _, err := s.syncBudgets(); err != nil && in.State == "enforce" {
		writeErr(w, 503, "用量暂时无法核对，请稍后重试")
		return
	}
	change, err := s.changeBudget(in, a.actor())
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if in.Preview {
		if err := s.store.BudgetDiagnostics(&change.Budget); err != nil {
			writeStoreErr(w, err)
			return
		}
	} else {
		if _, err = s.syncBudgets(); err != nil {
			change.Message += " 规则已保存，正在等待用量核对。"
		}
		s.signalBudget()
		if s.coord != nil && s.hub != nil {
			s.coord.NotifyTenantDevices(in.TenantID)
		}
		if rows, e := s.visibleBudgets(in.TenantID, true); e == nil {
			for _, b := range rows {
				if b.ID == change.Budget.ID {
					change.Budget = b
					break
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, change)
}

func (s *Server) handleCalibration(w http.ResponseWriter, r *http.Request, a authCtx) {
	var body struct {
		AccountIDs []string `json:"accountIds"`
		Publish    bool     `json:"publish"`
		Version    string   `json:"version"`
	}
	if !decodeJSON(w, r, &body, 32768) {
		return
	}
	if !s.usageOn || s.usageStore == nil {
		writeErr(w, 503, "用量采集未启用")
		return
	}
	if len(body.AccountIDs) == 0 || len(body.AccountIDs) > 128 {
		writeErr(w, 400, "请选择 1 到 128 个独立观测的 Plus 账号")
		return
	}
	seen := map[string]bool{}
	for _, id := range body.AccountIDs {
		acc, err := s.store.GetAccount(id)
		if err != nil || !strings.EqualFold(strings.TrimSpace(acc.PlanType), "plus") || seen[id] {
			writeErr(w, 400, "标定只接受已确认的 Plus 账号，不能重复")
			return
		}
		seen[id] = true
	}
	s.budgetMu.Lock()
	defer s.budgetMu.Unlock()
	radar, err := s.store.BudgetRadar()
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	var priceVersion int
	for _, q := range radar.Quotes {
		priceVersion = max(priceVersion, q.PriceVersion)
	}
	var prices *budget.PriceBook
	if priceVersion > 0 {
		prices, err = s.store.BudgetPrices(priceVersion)
		if err != nil {
			writeStoreErr(w, err)
			return
		}
	}
	c, contributions, err := s.usageStore.CalibratePlusDetails(body.AccountIDs, prices)
	if err != nil {
		writeUsageErr(w, err)
		return
	}
	if body.Publish {
		if !c.Ready || body.Version == "" || body.Version != c.Version {
			writeErr(w, 409, "标定结果尚未通过验证或已变化，请重新试算")
			return
		}
		if err = s.store.PublishBudget(c, body.AccountIDs, a.actor()); err != nil {
			writeStoreErr(w, err)
			return
		}
		s.signalBudget()
	}
	writeJSON(w, http.StatusOK, map[string]any{"calibration": c, "contributions": contributions, "planSources": budget.Decisions(&c, radar, s.store.Now().Unix())})
}

func (s *Server) addAgentBudgets(resp map[string]any, dev store.Device) error {
	list, err := s.visibleBudgets(dev.TenantID, false)
	if err != nil {
		return err
	}
	tasks, err := s.store.BudgetCleanups(dev.ID)
	if err != nil {
		return err
	}
	resp["budgets"] = list
	resp["budgetCleanup"] = tasks
	for _, b := range list {
		if b.Managed && b.Scope == "pool" && b.Status == "ok" && s.store.CanResumeBudget(dev.TenantID, dev.ID, b.ID) {
			resp["budgetResumeId"] = b.ID
			break
		}
	}
	return nil
}

func (s *Server) handleBudgetCleanup(w http.ResponseWriter, r *http.Request) {
	dev, ok := s.requireDevice(w, r)
	if !ok {
		return
	}
	var req struct {
		store.BudgetCleanup
		Status string `json:"status"`
	}
	if !decodeJSON(w, r, &req, 4096) {
		return
	}
	if err := s.store.AckBudgetCleanup(dev.ID, req.BudgetCleanup, req.Status); err != nil {
		writeStoreErr(w, fmt.Errorf("清理确认失败 %w", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
