package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/scheduler"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/web"
)

const sessionCookieName = "accts_session"

// Config configures the Control Plane HTTP server and Agent gateway.
type Config struct {
	AdminKey              string
	AgentEndpoint         string
	AllowInsecureLoopback bool // allow local loopback agent testing via fingerprint header
}

// Server ties together Store, OAuth Client, Coordinator, Hub, and embedded Web UI.
type Server struct {
	store                 *store.Store
	oauth                 *oauth.Client
	coord                 *scheduler.Coordinator
	hub                   *hub.Hub
	adminKeyHash          string
	agentEndpoint         string
	allowInsecureLoopback bool
	flows                 *flowManager
}

func New(st *store.Store, oa *oauth.Client, coord *scheduler.Coordinator, h *hub.Hub, cfg Config) *Server {
	return &Server{
		store:                 st,
		oauth:                 oa,
		coord:                 coord,
		hub:                   h,
		adminKeyHash:          store.HashSHA256(strings.TrimSpace(cfg.AdminKey)),
		agentEndpoint:         strings.TrimSpace(cfg.AgentEndpoint),
		allowInsecureLoopback: cfg.AllowInsecureLoopback,
		flows:                 newFlowManager(),
	}
}

func (s *Server) sessionHash(rawToken string) string {
	return store.HashSHA256(s.adminKeyHash + ":" + rawToken)
}

type authCtx struct {
	role       string // "platform" | "tenant"
	tenantID   string
	tenantName string
}

func (a authCtx) actor() string {
	if a.role == "platform" {
		return "platform"
	}
	return "tenant:" + a.tenantID
}

// Handler returns the main Control Plane HTTP handler (Admin Console + Customer Portal + REST API).
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if s.store.Ping() != nil {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ok\n")
	})

	// Auth endpoints
	mux.HandleFunc("POST /api/auth/login", s.handleLogin)
	mux.HandleFunc("POST /api/auth/logout", s.handleLogout)
	mux.HandleFunc("GET /api/auth/me", s.requireAuth(false, s.handleMe))

	// Snapshot
	mux.HandleFunc("GET /api/state", s.requireAuth(false, s.handleState))

	// Accounts onboarding & lifecycle (platform only)
	mux.HandleFunc("POST /api/accounts/login/device/start", s.requireAuth(true, s.handleDeviceLoginStart))
	mux.HandleFunc("GET /api/accounts/login/device/{flowId}", s.requireAuth(true, s.handleDeviceLoginPoll))
	mux.HandleFunc("POST /api/accounts/login/device/{flowId}/cancel", s.requireAuth(true, s.handleDeviceLoginCancel))
	mux.HandleFunc("POST /api/accounts/login/pkce/start", s.requireAuth(true, s.handlePKCEStart))
	mux.HandleFunc("POST /api/accounts/login/pkce/complete", s.requireAuth(true, s.handlePKCEComplete))
	mux.HandleFunc("POST /api/accounts/import", s.requireAuth(true, s.handleAccountImport))
	mux.HandleFunc("PATCH /api/accounts/{id}", s.requireAuth(true, s.handleAccountPatch))
	mux.HandleFunc("POST /api/accounts/{id}/refresh", s.requireAuth(true, s.handleAccountRefresh))
	mux.HandleFunc("POST /api/accounts/{id}/check-usage", s.requireAuth(true, s.handleAccountCheckUsage))
	mux.HandleFunc("POST /api/accounts/{id}/mark-lost", s.requireAuth(true, s.handleAccountMarkLost))
	mux.HandleFunc("DELETE /api/accounts/{id}", s.requireAuth(true, s.handleAccountDelete))

	// Tenants & Pools (platform only)
	mux.HandleFunc("POST /api/tenants", s.requireAuth(true, s.handleTenantCreate))
	mux.HandleFunc("PATCH /api/tenants/{id}", s.requireAuth(true, s.handleTenantUpdate))
	mux.HandleFunc("POST /api/tenants/{id}/rotate-key", s.requireAuth(true, s.handleTenantRotateKey))
	mux.HandleFunc("POST /api/pools", s.requireAuth(true, s.handlePoolCreate))
	mux.HandleFunc("PATCH /api/pools/{id}", s.requireAuth(true, s.handlePoolUpdate))
	mux.HandleFunc("DELETE /api/pools/{id}", s.requireAuth(true, s.handlePoolDelete))

	// Devices & enrollment codes (platform + tenant)
	mux.HandleFunc("POST /api/codes", s.requireAuth(false, s.handleCodeCreate))
	mux.HandleFunc("POST /api/devices/{id}/revoke", s.requireAuth(false, s.handleDeviceRevoke))

	// Grants & leases (platform + tenant)
	mux.HandleFunc("POST /api/grants", s.requireAuth(false, s.handleGrantCreate))
	mux.HandleFunc("POST /api/grants/{id}/release", s.requireAuth(false, s.handleGrantRelease))
	mux.HandleFunc("POST /api/grants/{id}/rotate", s.requireAuth(false, s.handleGrantRotate))

	// Static embedded frontend
	staticFS, err := fs.Sub(web.Assets, ".")
	if err != nil {
		log.Fatalf("embed web assets failed: %v", err)
	}
	mux.Handle("/", http.FileServerFS(staticFS))

	protected := http.NewCrossOriginProtection().Handler(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		protected.ServeHTTP(w, r)
	})
}

func (s *Server) requireAuth(platformOnly bool, next func(http.ResponseWriter, *http.Request, authCtx)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(sessionCookieName)
		if err != nil || strings.TrimSpace(c.Value) == "" {
			writeErr(w, http.StatusUnauthorized, "请先登录")
			return
		}
		role, tenantID, tenantName, err := s.store.LookupSession(s.sessionHash(c.Value))
		if err != nil {
			writeErr(w, http.StatusUnauthorized, "登录会话无效或已过期，请重新登录")
			return
		}
		if platformOnly && role != "platform" {
			writeErr(w, http.StatusForbidden, "仅平台管理员可执行此操作")
			return
		}
		next(w, r, authCtx{role: role, tenantID: tenantID, tenantName: tenantName})
	}
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Key string `json:"key"`
	}
	if !decodeJSON(w, r, &body, 8192) {
		return
	}
	keyHash := store.HashSHA256(strings.TrimSpace(body.Key))
	var role, tenantID, tenantName string
	if subtle.ConstantTimeCompare([]byte(keyHash), []byte(s.adminKeyHash)) == 1 {
		role = "platform"
	} else {
		tid, tname, tstatus, err := s.store.LookupTenantByKeyHash(keyHash)
		if err != nil {
			writeErr(w, http.StatusUnauthorized, "管理密钥无效")
			return
		}
		if tstatus != "active" {
			writeErr(w, http.StatusForbidden, "该租户已被暂停，请联系平台管理员")
			return
		}
		role = "tenant"
		tenantID = tid
		tenantName = tname
	}

	if old, err := r.Cookie(sessionCookieName); err == nil && old.Value != "" {
		_ = s.store.DeleteSession(s.sessionHash(old.Value))
	}
	rawTok := store.NewSecret()
	if err := s.store.CreateSession(s.sessionHash(rawTok), role, tenantID, 12*time.Hour); err != nil {
		writeStoreErr(w, err)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    rawTok,
		Path:     "/",
		MaxAge:   12 * 3600,
		HttpOnly: true,
		Secure:   r.TLS != nil,
		SameSite: http.SameSiteStrictMode,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"role":       role,
		"tenantId":   tenantID,
		"tenantName": tenantName,
	})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		_ = s.store.DeleteSession(s.sessionHash(c.Value))
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   r.TLS != nil,
		SameSite: http.SameSiteStrictMode,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request, a authCtx) {
	writeJSON(w, http.StatusOK, map[string]any{
		"role":       a.role,
		"tenantId":   a.tenantID,
		"tenantName": a.tenantName,
	})
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request, a authCtx) {
	snap, err := s.store.BuildSnapshot(a.role, a.tenantID, s.agentEndpoint, s.hub.IsOnline)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

// --- Account Onboarding ---

func (s *Server) handleDeviceLoginStart(w http.ResponseWriter, r *http.Request, _ authCtx) {
	var body struct {
		Label           string `json:"label"`
		ProxyURL        string `json:"proxyUrl"`
		MaxShared       int    `json:"maxShared"`
		ReauthAccountID string `json:"reauthAccountId"`
	}
	if !decodeJSON(w, r, &body, 8192) {
		return
	}
	f, err := s.startDeviceFlow(r.Context(), body.Label, body.ProxyURL, body.MaxShared, body.ReauthAccountID)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"flowId":          f.ID,
		"userCode":        f.UserCode,
		"verificationUrl": f.VerificationURL,
		"intervalSec":     f.IntervalSec,
		"expiresAt":       f.ExpiresAt.UTC().Format(time.RFC3339),
	})
}

func (s *Server) handleDeviceLoginPoll(w http.ResponseWriter, r *http.Request, _ authCtx) {
	flowID := r.PathValue("flowId")
	s.flows.mu.Lock()
	f, ok := s.flows.devices[flowID]
	if !ok {
		s.flows.mu.Unlock()
		writeErr(w, http.StatusNotFound, "登录流程不存在或已过期")
		return
	}
	resp := map[string]any{
		"flowId":          f.ID,
		"status":          f.Status,
		"userCode":        f.UserCode,
		"verificationUrl": f.VerificationURL,
		"accountId":       f.AccountID,
		"email":           f.Email,
		"planType":        f.PlanType,
		"error":           f.Error,
	}
	s.flows.mu.Unlock()
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDeviceLoginCancel(w http.ResponseWriter, r *http.Request, _ authCtx) {
	flowID := r.PathValue("flowId")
	s.flows.mu.Lock()
	if f, ok := s.flows.devices[flowID]; ok {
		if f.Status == "pending" {
			f.Status = "cancelled"
		}
		if f.cancel != nil {
			f.cancel()
		}
	}
	s.flows.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handlePKCEStart(w http.ResponseWriter, r *http.Request, _ authCtx) {
	var body struct {
		Label           string `json:"label"`
		ProxyURL        string `json:"proxyUrl"`
		MaxShared       int    `json:"maxShared"`
		ReauthAccountID string `json:"reauthAccountId"`
	}
	if !decodeJSON(w, r, &body, 8192) {
		return
	}
	pf, ch, err := s.startPKCEFlow(body.Label, body.ProxyURL, body.MaxShared, body.ReauthAccountID)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"flowId":       pf.ID,
		"authorizeUrl": ch.AuthorizeURL,
		"redirectUri":  ch.RedirectURI,
		"expiresAt":    ch.ExpiresAt.UTC().Format(time.RFC3339),
	})
}

func (s *Server) handlePKCEComplete(w http.ResponseWriter, r *http.Request, a authCtx) {
	var body struct {
		FlowID      string `json:"flowId"`
		CallbackURL string `json:"callbackUrl"`
	}
	if !decodeJSON(w, r, &body, 16384) {
		return
	}
	s.flows.mu.Lock()
	pf, ok := s.flows.pkces[body.FlowID]
	if ok && s.store.Now().After(pf.ExpiresAt) {
		delete(s.flows.pkces, body.FlowID)
		ok = false
	}
	s.flows.mu.Unlock()
	if !ok {
		writeErr(w, http.StatusBadRequest, "PKCE 登录会话不存在或已过期，请重新生成授权链接")
		return
	}

	code, state, err := oauth.ParseCallbackInput(body.CallbackURL)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if state != "" && subtle.ConstantTimeCompare([]byte(state), []byte(pf.State)) != 1 {
		writeErr(w, http.StatusBadRequest, "回调 URL 中的 state 校验不匹配")
		return
	}

	authRes, err := s.oauth.ExchangeAuthCode(r.Context(), code, pf.CodeVerifier, pf.RedirectURI, pf.ProxyURL)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}

	s.flows.mu.Lock()
	delete(s.flows.pkces, body.FlowID)
	s.flows.mu.Unlock()

	accID, prevRT, wipedDevices, err := s.store.UpsertAccount(store.AccountUpsertInput{
		ReauthAccountID:  pf.ReauthAccountID,
		Label:            pf.Label,
		Email:            authRes.UserInfo.Email,
		ChatGPTAccountID: authRes.UserInfo.ChatGPTAccountID,
		ChatGPTUserID:    authRes.UserInfo.ChatGPTUserID,
		OrgID:            authRes.UserInfo.OrgID,
		PlanType:         authRes.UserInfo.PlanType,
		ProxyURL:         pf.ProxyURL,
		MaxShared:        pf.MaxShared,
		ATExpiresAt:      authRes.ATExpiresAt,
		Bundle:           authRes.Bundle,
		SourceKind:       "login",
		Detail:           "通过 1455 PKCE 回调完成 OAuth 授权",
		Actor:            a.actor(),
	})
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	s.postReloginCleanup(accID, prevRT, pf.ProxyURL, wipedDevices)

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"accountId": accID,
		"email":     authRes.UserInfo.Email,
		"planType":  authRes.UserInfo.PlanType,
	})
}

func (s *Server) handleAccountImport(w http.ResponseWriter, r *http.Request, a authCtx) {
	var body struct {
		Label           string `json:"label"`
		ProxyURL        string `json:"proxyUrl"`
		MaxShared       int    `json:"maxShared"`
		ForceRefresh    bool   `json:"forceRefresh"`
		ReauthAccountID string `json:"reauthAccountId"`
		Payload         string `json:"payload"`
	}
	if !decodeJSON(w, r, &body, 2<<20) {
		return
	}
	items, err := oauth.ParseImportedPayloads(body.Payload, s.store.Now())
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.ReauthAccountID != "" && len(items) != 1 {
		writeErr(w, http.StatusBadRequest, "重新登录指定账号时只能导入单条凭据")
		return
	}

	imported := make([]map[string]any, 0, len(items))
	for idx, item := range items {
		proxy := strings.TrimSpace(body.ProxyURL)
		if proxy == "" {
			proxy = item.ProxyURL
		}
		bundle := item.Bundle
		ui := item.UserInfo
		atExp := item.ATExpiresAt

		if body.ForceRefresh && bundle.HasRefreshToken() {
			res, refErr := s.oauth.Refresh(r.Context(), bundle.RefreshToken, proxy)
			if refErr != nil {
				writeErr(w, http.StatusBadGateway, fmt.Sprintf("第 %d 条凭据导入强刷失败: %v", idx+1, refErr))
				return
			}
			if res.Bundle.IDToken == "" {
				res.Bundle.IDToken = bundle.IDToken
			}
			if res.Bundle.ChatGPTAccountID == "" {
				res.Bundle.ChatGPTAccountID = bundle.ChatGPTAccountID
			}
			bundle = res.Bundle
			if res.UserInfo.Email != "" {
				ui = res.UserInfo
			}
			if res.ATExpiresAt > 0 {
				atExp = res.ATExpiresAt
			}
		}

		label := strings.TrimSpace(body.Label)
		if label == "" {
			label = item.Label
		} else if len(items) > 1 {
			label = fmt.Sprintf("%s-%d", label, idx+1)
		}

		accID, prevRT, wipedDevices, err := s.store.UpsertAccount(store.AccountUpsertInput{
			ReauthAccountID:  body.ReauthAccountID,
			Label:            label,
			Email:            ui.Email,
			ChatGPTAccountID: ui.ChatGPTAccountID,
			ChatGPTUserID:    ui.ChatGPTUserID,
			OrgID:            ui.OrgID,
			PlanType:         ui.PlanType,
			ProxyURL:         proxy,
			MaxShared:        body.MaxShared,
			ATExpiresAt:      atExp,
			Bundle:           bundle,
			SourceKind:       "import",
			Detail:           fmt.Sprintf("导入凭据 (forceRefresh=%t)", body.ForceRefresh),
			Actor:            a.actor(),
		})
		if err != nil {
			writeStoreErr(w, err)
			return
		}
		if body.ReauthAccountID != "" {
			s.postReloginCleanup(accID, prevRT, proxy, wipedDevices)
		}
		imported = append(imported, map[string]any{
			"accountId": accID,
			"email":     ui.Email,
			"planType":  ui.PlanType,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "imported": imported})
}

func (s *Server) postReloginCleanup(accountID, prevRT, proxyURL string, wipedDevices []string) {
	for _, devID := range wipedDevices {
		s.hub.Send(devID, hub.ServerMessage{
			Type:      "wipe",
			AccountID: accountID,
			Reason:    "账号已由管理员重新登录，旧凭据已作废",
		})
	}
	if prevRT != "" {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_ = s.oauth.Revoke(ctx, prevRT, proxyURL)
		}()
	}
}

// --- Account Maintenance ---

func (s *Server) handleAccountPatch(w http.ResponseWriter, r *http.Request, a authCtx) {
	id := r.PathValue("id")
	var body struct {
		Label     string   `json:"label"`
		ProxyURL  string   `json:"proxyUrl"`
		MaxShared int      `json:"maxShared"`
		PoolIDs   []string `json:"poolIds"`
	}
	if !decodeJSON(w, r, &body, 16384) {
		return
	}
	if err := s.store.UpdateAccountMeta(id, body.Label, body.ProxyURL, body.MaxShared, body.PoolIDs, a.actor()); err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAccountRefresh(w http.ResponseWriter, r *http.Request, _ authCtx) {
	id := r.PathValue("id")
	gen, atExp, err := s.coord.RefreshAccount(r.Context(), id, "管理员手动触发续签")
	if err != nil {
		if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrNotFound) {
			writeStoreErr(w, err)
			return
		}
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"generation":  gen,
		"atExpiresAt": store.FormatTime(atExp),
	})
}

func (s *Server) handleAccountCheckUsage(w http.ResponseWriter, r *http.Request, _ authCtx) {
	id := r.PathValue("id")
	q, err := s.coord.CheckAccountUsage(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeStoreErr(w, err)
			return
		}
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "quota": q})
}

func (s *Server) handleAccountMarkLost(w http.ResponseWriter, r *http.Request, a authCtx) {
	id := r.PathValue("id")
	var body struct {
		Reason string `json:"reason"`
	}
	if !decodeJSON(w, r, &body, 8192) {
		return
	}
	devID, err := s.store.MarkAccountLeaseLost(id, body.Reason, a.actor())
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if devID != "" {
		s.hub.Send(devID, hub.ServerMessage{
			Type:      "wipe",
			AccountID: id,
			Reason:    "租约已被标记为失联，请清除本地凭据",
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAccountDelete(w http.ResponseWriter, r *http.Request, a authCtx) {
	id := r.PathValue("id")
	if err := s.store.DeleteAccount(id, a.actor()); err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- Tenants & Pools ---

func parseOptionalRFC3339(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.Unix(), nil
	}
	if t, err := time.Parse("2006-01-02", raw); err == nil {
		return t.Add(24*time.Hour - time.Second).Unix(), nil
	}
	return 0, fmt.Errorf("无效的时间格式: %s", raw)
}

func (s *Server) handleTenantCreate(w http.ResponseWriter, r *http.Request, a authCtx) {
	var body struct {
		Name            string   `json:"name"`
		PlanName        string   `json:"planName"`
		MaxDevices      int      `json:"maxDevices"`
		MaxSharedGrants int      `json:"maxSharedGrants"`
		MaxLeases       int      `json:"maxLeases"`
		ExpiresAt       string   `json:"expiresAt"`
		PoolIDs         []string `json:"poolIds"`
	}
	if !decodeJSON(w, r, &body, 16384) {
		return
	}
	exp, err := parseOptionalRFC3339(body.ExpiresAt)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	id, key, err := s.store.CreateTenant(store.TenantInput{
		Name:            body.Name,
		PlanName:        body.PlanName,
		MaxDevices:      body.MaxDevices,
		MaxSharedGrants: body.MaxSharedGrants,
		MaxLeases:       body.MaxLeases,
		ExpiresAt:       exp,
		PoolIDs:         body.PoolIDs,
	}, a.actor())
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "key": key})
}

func (s *Server) handleTenantUpdate(w http.ResponseWriter, r *http.Request, a authCtx) {
	id := r.PathValue("id")
	var body struct {
		Name            string   `json:"name"`
		Status          string   `json:"status"`
		PlanName        string   `json:"planName"`
		MaxDevices      int      `json:"maxDevices"`
		MaxSharedGrants int      `json:"maxSharedGrants"`
		MaxLeases       int      `json:"maxLeases"`
		ExpiresAt       string   `json:"expiresAt"`
		PoolIDs         []string `json:"poolIds"`
	}
	if !decodeJSON(w, r, &body, 16384) {
		return
	}
	exp, err := parseOptionalRFC3339(body.ExpiresAt)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.store.UpdateTenant(id, store.TenantInput{
		Name:            body.Name,
		Status:          body.Status,
		PlanName:        body.PlanName,
		MaxDevices:      body.MaxDevices,
		MaxSharedGrants: body.MaxSharedGrants,
		MaxLeases:       body.MaxLeases,
		ExpiresAt:       exp,
		PoolIDs:         body.PoolIDs,
	}, a.actor()); err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleTenantRotateKey(w http.ResponseWriter, r *http.Request, a authCtx) {
	id := r.PathValue("id")
	key, err := s.store.RotateTenantKey(id, a.actor())
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"key": key})
}

func (s *Server) handlePoolCreate(w http.ResponseWriter, r *http.Request, a authCtx) {
	var body struct {
		Name        string   `json:"name"`
		Description string   `json:"description"`
		AccountIDs  []string `json:"accountIds"`
	}
	if !decodeJSON(w, r, &body, 16384) {
		return
	}
	id, err := s.store.CreatePool(body.Name, body.Description, body.AccountIDs, a.actor())
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
}

func (s *Server) handlePoolUpdate(w http.ResponseWriter, r *http.Request, a authCtx) {
	id := r.PathValue("id")
	var body struct {
		Name        string   `json:"name"`
		Description string   `json:"description"`
		AccountIDs  []string `json:"accountIds"`
	}
	if !decodeJSON(w, r, &body, 16384) {
		return
	}
	if err := s.store.UpdatePool(id, body.Name, body.Description, body.AccountIDs, a.actor()); err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handlePoolDelete(w http.ResponseWriter, r *http.Request, a authCtx) {
	id := r.PathValue("id")
	if err := s.store.DeletePool(id, a.actor()); err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- Devices & Codes ---

func (s *Server) handleCodeCreate(w http.ResponseWriter, r *http.Request, a authCtx) {
	var body struct {
		TenantID string `json:"tenantId"`
		Label    string `json:"label"`
	}
	if !decodeJSON(w, r, &body, 8192) {
		return
	}
	tid := strings.TrimSpace(body.TenantID)
	if a.role == "tenant" {
		if tid != "" && tid != a.tenantID {
			writeErr(w, http.StatusForbidden, "无权为其他租户生成注册码")
			return
		}
		tid = a.tenantID
	}
	if tid == "" {
		writeErr(w, http.StatusBadRequest, "请指定租户")
		return
	}
	code, exp, err := s.store.CreateEnrollmentCode(tid, body.Label, a.actor())
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	ep := s.agentEndpoint
	if ep == "" {
		ep = "https://127.0.0.1:8788"
	}
	cmd := fmt.Sprintf(`./accts-agent -server %q -name "我的工作站" -code %s enroll`, ep, code)
	writeJSON(w, http.StatusOK, map[string]any{
		"code":         code,
		"expiresAt":    store.FormatTime(exp),
		"agentCommand": cmd,
	})
}

func (s *Server) handleDeviceRevoke(w http.ResponseWriter, r *http.Request, a authCtx) {
	id := r.PathValue("id")
	var body struct {
		Reason string `json:"reason"`
	}
	if !decodeJSON(w, r, &body, 8192) {
		return
	}
	_, err := s.store.RevokeDevice(id, a.tenantID, body.Reason, a.actor())
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	s.hub.Disconnect(id, &hub.ServerMessage{
		Type:   "revoked",
		Reason: "设备已被管理员吊销，请清空本地托管凭据",
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- Grants & Leases ---

func (s *Server) handleGrantCreate(w http.ResponseWriter, r *http.Request, a authCtx) {
	var body struct {
		AccountID string `json:"accountId"`
		DeviceID  string `json:"deviceId"`
		Kind      string `json:"kind"`
		Minutes   int    `json:"minutes"`
	}
	if !decodeJSON(w, r, &body, 8192) {
		return
	}
	g, acc, pushed, err := s.coord.IssueGrant(r.Context(), body.AccountID, body.DeviceID, body.Kind, a.tenantID, body.Minutes, a.actor())
	if err != nil {
		if errors.Is(err, store.ErrInvalid) || errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrForbidden) || errors.Is(err, store.ErrNotFound) {
			writeStoreErr(w, err)
			return
		}
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":         g.ID,
		"generation": acc.Generation,
		"pushed":     pushed,
	})
}

func (s *Server) handleGrantRelease(w http.ResponseWriter, r *http.Request, a authCtx) {
	id := r.PathValue("id")
	var body struct {
		Force bool `json:"force"`
	}
	if !decodeJSON(w, r, &body, 4096) {
		return
	}
	status, g, err := s.store.ReleaseGrant(id, a.tenantID, body.Force, a.actor())
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	switch status {
	case store.GrantStatusRevoked:
		s.hub.Send(g.DeviceID, hub.ServerMessage{
			Type:      "wipe",
			GrantID:   g.ID,
			AccountID: g.AccountID,
			Reason:    "共享授权已被收回",
		})
	case store.GrantStatusReturning:
		s.hub.Send(g.DeviceID, hub.ServerMessage{
			Type:      "lease_return",
			GrantID:   g.ID,
			AccountID: g.AccountID,
			Reason:    "管理员发起独占租约归还，请上传最新凭据并清空本地文件",
		})
	case store.ModeLeaseLost:
		s.hub.Send(g.DeviceID, hub.ServerMessage{
			Type:      "wipe",
			GrantID:   g.ID,
			AccountID: g.AccountID,
			Reason:    "独占租约已被强制收回",
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": status})
}

func (s *Server) handleGrantRotate(w http.ResponseWriter, r *http.Request, a authCtx) {
	id := r.PathValue("id")
	var body struct {
		TargetAccountID string `json:"targetAccountId"`
	}
	if !decodeJSON(w, r, &body, 4096) {
		return
	}
	// Release existing Mode A grant first, then issue a replacement Mode A grant on target account.
	status, oldGrant, err := s.store.ReleaseGrant(id, a.tenantID, false, a.actor())
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if oldGrant.Kind != store.GrantShare || status != store.GrantStatusRevoked {
		writeErr(w, http.StatusConflict, "仅 A 模式共享授权支持一键换号")
		return
	}
	targetAcc := strings.TrimSpace(body.TargetAccountID)
	if targetAcc == "" {
		targetAcc, err = s.store.FindAlternativeShareAccount(oldGrant.TenantID, oldGrant.AccountID)
		if err != nil {
			// Notify device wipe for the old grant since it was released.
			s.hub.Send(oldGrant.DeviceID, hub.ServerMessage{Type: "wipe", GrantID: oldGrant.ID, AccountID: oldGrant.AccountID, Reason: "原共享授权已释放"})
			writeStoreErr(w, err)
			return
		}
	}
	remMin := int((oldGrant.EndsAt - s.store.Now().Unix()) / 60)
	if remMin < 10 {
		remMin = 60
	}
	newGrant, _, _, err := s.coord.IssueGrant(r.Context(), targetAcc, oldGrant.DeviceID, store.GrantShare, a.tenantID, remMin, a.actor())
	if err != nil {
		s.hub.Send(oldGrant.DeviceID, hub.ServerMessage{Type: "wipe", GrantID: oldGrant.ID, AccountID: oldGrant.AccountID, Reason: "换号失败，原授权已释放"})
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"grantId":   newGrant.ID,
		"accountId": newGrant.AccountID,
	})
}

// --- JSON Helpers ---

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any, maxBytes int64) bool {
	if r.Body == nil {
		return true
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		mt, _, _ := mime.ParseMediaType(ct)
		if mt != "application/json" {
			writeErr(w, http.StatusUnsupportedMediaType, "需要 application/json 请求体")
			return false
		}
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBytes))
	if err := dec.Decode(dst); err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, "请求 JSON 格式有误")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func writeStoreErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrInvalid):
		writeErr(w, http.StatusBadRequest, cleanErrMsg(err))
	case errors.Is(err, store.ErrForbidden):
		writeErr(w, http.StatusForbidden, cleanErrMsg(err))
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, cleanErrMsg(err))
	case errors.Is(err, store.ErrConflict), errors.Is(err, store.ErrGenerationConflict):
		writeErr(w, http.StatusConflict, cleanErrMsg(err))
	default:
		log.Printf("internal error: %v", err)
		writeErr(w, http.StatusInternalServerError, "服务端内部错误")
	}
}

func cleanErrMsg(err error) string {
	s := err.Error()
	for _, prefix := range []string{"invalid input: ", "conflict: ", "forbidden: ", "not found: "} {
		if strings.HasPrefix(s, prefix) {
			return strings.TrimPrefix(s, prefix)
		}
	}
	return s
}
