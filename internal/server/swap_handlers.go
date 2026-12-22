package server

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/scheduler"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func (s *Server) registerSwapRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/accounts/{id}/probe", s.requireAuth(true, s.handleAccountProbe))
	mux.HandleFunc("POST /api/swap-requests", s.requireAuth(false, s.handleSwapRequestCreate))
	mux.HandleFunc("GET /api/swap-requests/{id}/targets", s.requireAuth(true, s.handleSwapTargets))
	mux.HandleFunc("POST /api/swap-requests/{id}/approve", s.requireAuth(true, s.handleSwapApprove))
	mux.HandleFunc("POST /api/swap-requests/{id}/reject", s.requireAuth(true, s.handleSwapReject))
}

// tenantModeBody is embedded in the tenant create/update request bodies.
type tenantModeBody struct {
	UserKind            string   `json:"userKind"`
	ExclusiveAutoSwitch *bool    `json:"exclusiveAutoSwitch"`
	AccessMode          *string  `json:"accessMode"`
	SingleAccountID     string   `json:"singleAccountId"`
	SwapPolicy          string   `json:"swapPolicy"`
	SwapAutoTriggers    []string `json:"swapAutoTriggers"`
	SwapSilentAuto      bool     `json:"swapSilentAuto"`
	SwapDailyLimit      *int     `json:"swapDailyLimit"`
}

func (b tenantModeBody) config() *store.TenantModeConfig {
	if b.AccessMode == nil {
		return nil
	}
	limit := 3
	if b.SwapDailyLimit != nil {
		limit = *b.SwapDailyLimit
	}
	triggers := b.SwapAutoTriggers
	if triggers == nil {
		triggers = strings.Split(store.DefaultSwapTriggers, ",")
	}
	return &store.TenantModeConfig{
		AccessMode: strings.TrimSpace(*b.AccessMode), SingleAccountID: strings.TrimSpace(b.SingleAccountID),
		SwapPolicy: strings.TrimSpace(b.SwapPolicy), SwapAutoTriggers: triggers, SwapSilentAuto: b.SwapSilentAuto, SwapDailyLimit: limit,
	}
}

// poolVisibilityBody is embedded in the pool create/update request bodies.
type poolVisibilityBody struct {
	ShowActiveUsers *bool `json:"showActiveUsers"`
}

func (s *Server) applyPoolVisibility(poolID string, b poolVisibilityBody) error {
	if b.ShowActiveUsers == nil {
		return nil
	}
	return s.store.SetPoolShowActiveUsers(poolID, *b.ShowActiveUsers)
}

// syncTenantAccess re-dispatches devices after an administrator changed a
// single/managed tenant (new single account, new mode or pools).
func (s *Server) syncTenantAccess(tenantID string) {
	t, err := s.store.GetTenantAccess(tenantID)
	if err != nil || t.AccessMode == store.AccessPoolFree {
		return
	}
	s.revokeWG.Go(func() {
		defer s.errors.RecoverGo("flows")
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		s.coord.SyncTenantDevices(ctx, tenantID)
	})
}

// reconcileManagedTenants asynchronously re-dispatches managed tenants whose
// pool lapsed or gained capacity.
func (s *Server) reconcileManagedTenants() {
	s.revokeWG.Go(func() {
		defer s.errors.RecoverGo("flows")
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		s.coord.ReconcileManagedTenants(ctx)
	})
}

// Only a live managed swap may continue after confirmation.
func (s *Server) afterLeaseReturn(deviceID, grantID, returnedAccountID string) {
	session := s.hub.Current(deviceID)
	if !session.Activated || session.GrantID != "" && session.GrantID != grantID {
		return
	}
	if receipt, err := s.store.LeaseReturnReceipt(deviceID, grantID, 0); err != nil || receipt.Late {
		return
	}
	s.revokeWG.Go(func() {
		defer s.errors.RecoverGo("flows")
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		defer s.hub.Retire(deviceID, session)
		s.coord.AfterSessionReturn(ctx, deviceID, returnedAccountID, session.ID)
	})
}

// autoGrantDevice runs auto dispatch for single/managed tenants; failures
// never block the login or stream.
func (s *Server) autoGrantDevice(ctx context.Context, deviceID string) bool {
	pushed, err := s.coord.EnsureTenantDeviceAutoGrant(ctx, deviceID)
	if err != nil {
		log.Printf("auto dispatch %s: %s", deviceID, oauth.SanitizeError(err))
	}
	return pushed
}

// tenantMayAssign blocks manual grant changes for tenants whose account is
// dispatched by the platform (single / pool_managed).
func (s *Server) tenantMayAssign(w http.ResponseWriter, a authCtx) bool {
	if a.role != "tenant" {
		return true
	}
	t, err := s.store.GetTenantAccess(a.tenantID)
	if err != nil {
		writeStoreErr(w, err)
		return false
	}
	if t.UserKind == store.UserKindExclusive {
		writeErr(w, http.StatusForbidden, "个人独享用户不能操作号池授权")
		return false
	}
	if t.AccessMode != store.AccessPoolFree {
		writeErr(w, http.StatusForbidden, "当前使用模式由平台自动分配账号")
		return false
	}
	return true
}

func (s *Server) handleAccountProbe(w http.ResponseWriter, r *http.Request, _ authCtx) {
	var body struct {
		Deep bool `json:"deep"`
	}
	if r.ContentLength != 0 && !decodeJSON(w, r, &body, 1024) {
		return
	}
	res, err := s.coord.ProbeAccount(r.Context(), r.PathValue("id"), body.Deep, true)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeStoreErr(w, err)
			return
		}
		writeErr(w, http.StatusBadGateway, oauth.SanitizeError(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res})
}

func swapStatusCode(err error) (int, string) {
	if errors.Is(err, scheduler.ErrSwapUnsupported) {
		return http.StatusForbidden, cleanErrMsg(err)
	}
	return storeErrorResponse(err)
}

func (s *Server) handleSwapRequestCreate(w http.ResponseWriter, r *http.Request, a authCtx) {
	var body struct {
		TenantID string `json:"tenantId"`
		Reason   string `json:"reason"`
	}
	if !decodeJSON(w, r, &body, 4096) {
		return
	}
	tenantID := a.tenantID
	if a.role == "platform" {
		tenantID = strings.TrimSpace(body.TenantID)
	}
	if tenantID == "" {
		writeErr(w, http.StatusBadRequest, "请指定租户")
		return
	}
	out, err := s.coord.RequestSwap(r.Context(), tenantID, "", store.SwapSourcePortal, body.Reason)
	if err != nil {
		status, msg := swapStatusCode(err)
		writeErr(w, status, msg)
		return
	}
	writeJSON(w, http.StatusOK, tenantSwapView(out, a.role == "tenant"))
}

// tenantSwapView strips internal probe diagnostics from tenant-facing results.
func tenantSwapView(out scheduler.SwapOutcome, tenant bool) map[string]any {
	resp := map[string]any{
		"ok": true, "status": out.Status, "autoSwapped": out.AutoSwapped, "duplicate": out.Duplicate,
		"requestId": out.RequestID, "newAccountId": out.NewAccountID, "newAccountLabel": out.NewAccountLabel, "message": out.Message,
	}
	if out.Probe != nil {
		if tenant {
			resp["healthStatus"], _ = store.TenantHealthView(out.Probe.Status)
		} else {
			resp["probe"] = out.Probe
		}
	}
	return resp
}

func (s *Server) handleSwapApprove(w http.ResponseWriter, r *http.Request, a authCtx) {
	var body struct {
		TargetAccountID string `json:"targetAccountId"`
		Note            string `json:"note"`
	}
	if r.ContentLength != 0 && !decodeJSON(w, r, &body, 4096) {
		return
	}
	out, err := s.coord.ApproveSwap(r.Context(), r.PathValue("id"), body.TargetAccountID, body.Note, a.actor())
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, tenantSwapView(out, false))
}

func (s *Server) handleSwapReject(w http.ResponseWriter, r *http.Request, a authCtx) {
	var body struct {
		Note string `json:"note"`
	}
	if r.ContentLength != 0 && !decodeJSON(w, r, &body, 4096) {
		return
	}
	if err := s.coord.RejectSwap(r.PathValue("id"), body.Note, a.actor()); err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": store.SwapRejected})
}

// addAgentSwapState adds tenant profile and access-mode fields to GET /agent/v1/state.
func (s *Server) addAgentSwapState(resp map[string]any, dev store.Device) {
	resp["tenantAccessMode"] = store.AccessPoolFree
	resp["canRequestSwap"] = false
	resp["pendingSwap"] = false
	t, err := s.store.GetTenantAccess(dev.TenantID)
	if err != nil {
		return
	}
	if t.Name != "" {
		resp["tenantName"] = t.Name
	}
	if t.Username != "" {
		resp["username"] = t.Username
	}
	resp["tenantAccessMode"] = t.AccessMode
	if t.AccessMode != store.AccessPoolManaged {
		return
	}
	hasValid := false
	if t.CurrentAccountID != "" {
		hasValid, _ = s.store.HasValidPoolForAccount(t.TenantID, t.CurrentAccountID)
	}
	resp["canRequestSwap"] = hasValid
	if p, err := s.store.FindPendingSwapRequest(t.TenantID); err == nil && p != nil {
		resp["pendingSwap"] = true
	}
}

func (s *Server) handleAgentSwapRequest(w http.ResponseWriter, r *http.Request) {
	dev, _, ok := s.requireDevice(w, r)
	if !ok {
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if !decodeJSON(w, r, &body, 4096) {
		return
	}
	out, err := s.coord.RequestSwap(r.Context(), dev.TenantID, dev.ID, store.SwapSourceClient, body.Reason)
	if err != nil {
		status, msg := swapStatusCode(err)
		writeErr(w, status, msg)
		return
	}
	writeJSON(w, http.StatusOK, tenantSwapView(out, true))
}

func (s *Server) handleSwapTargets(w http.ResponseWriter, r *http.Request, _ authCtx) {
	targets, err := s.store.SwapTargets(r.PathValue("id"))
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"targets": targets})
}
