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
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/scheduler"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/usagestore"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
	"github.com/ninjaz0/oliver-helper-accts/web"
)

const sessionCookieName = "accts_session"

func init() {
	// Pin RFC 9239 JS MIME type regardless of legacy OS registry entries (e.g. Windows application/javascript).
	_ = mime.AddExtensionType(".js", "text/javascript; charset=utf-8")
}

// Config configures the Control Plane HTTP server and Agent gateway.
type Config struct {
	AdminKey      string
	AgentEndpoint string
	TrustProxy    bool   // trust X-Forwarded-Proto only behind a configured reverse proxy
	ReleasesDir   string // published desktop client releases (manifest.json + artifacts)

	// UsageStore is the separate usage ledger (data/usage.db). Optional: when
	// nil the usage endpoints degrade gracefully (disabled / empty / 503).
	UsageStore *usagestore.Store
	// Vault is used only to derive tenant usage dedup keys.
	Vault *vault.Vault
	// UsageEnabled is the server-wide usage collection switch (nil = enabled).
	UsageEnabled *bool
	// UsageFailed reports that the usage store exists but could not be opened.
	UsageFailed bool
}

// Server ties together Store, OAuth Client, Coordinator, Hub, and embedded Web UI.
type Server struct {
	errors              *ErrorRecorder
	reportSlots         chan struct{}
	anonymousSlots      chan struct{}
	store               *store.Store
	oauth               *oauth.Client
	coord               *scheduler.Coordinator
	hub                 *hub.Hub
	adminKeyHash        string
	agentEndpoint       string
	trustProxy          bool
	releasesDir         string
	streamMu            sync.Mutex
	deviceLocks         [256]sync.Mutex
	closing             bool
	requestWG, revokeWG sync.WaitGroup
	flows               *flowManager
	usageStore          *usagestore.Store
	vault               *vault.Vault
	usageOn             bool
	usageFailed         bool
	usageProbe          chan struct{}
	usageLimits         *usageLimiter
	budgetMu            sync.Mutex
	budgetWake          chan struct{}
	radarClient         *http.Client
	radarMu             sync.Mutex
	radarAttempt        time.Time
}

func New(st *store.Store, oa *oauth.Client, coord *scheduler.Coordinator, h *hub.Hub, cfg Config) *Server {
	rec := newErrorRecorder(st)
	if coord != nil {
		coord.Recorder = rec
	}
	if h != nil {
		h.OnPushFailure = func(id string) {
			rec.Record(context.Background(), "error", "hub", "设备推送队列已满", map[string]string{"deviceId": id})
		}
	}
	return &Server{
		errors:         rec,
		reportSlots:    make(chan struct{}, 8),
		anonymousSlots: make(chan struct{}, 4),
		store:          st,
		oauth:          oa,
		coord:          coord,
		hub:            h,
		adminKeyHash:   store.HashSHA256(strings.TrimSpace(cfg.AdminKey)),
		agentEndpoint:  strings.TrimSpace(cfg.AgentEndpoint),
		trustProxy:     cfg.TrustProxy,
		releasesDir:    strings.TrimSpace(cfg.ReleasesDir),
		flows:          newFlowManager(),
		usageStore:     cfg.UsageStore,
		vault:          cfg.Vault,
		usageOn:        cfg.UsageEnabled == nil || *cfg.UsageEnabled,
		usageFailed:    cfg.UsageFailed,
		usageProbe:     make(chan struct{}, 1),
		usageLimits:    newUsageLimiter(),
		budgetWake:     make(chan struct{}, 1),
		radarClient:    &http.Client{Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
}

// Shutdown stops admitting streams and cancels outstanding login pollers.
func (s *Server) Shutdown() {
	s.streamMu.Lock()
	s.closing = true
	s.streamMu.Unlock()
	s.flows.CancelAll()
}

// Wait drains hijacked WebSockets and background work after HTTP shutdown.
func (s *Server) Wait() {
	s.requestWG.Wait()
	s.flows.wg.Wait()
	s.revokeWG.Wait()
	s.errors.Close()
}

// net/http does not wait for upgraded sockets, nor for handlers still
// finishing a rotation after Shutdown times out and closes their connection.
func (s *Server) trackRequests(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.streamMu.Lock()
		if s.closing {
			s.streamMu.Unlock()
			writeErr(w, http.StatusServiceUnavailable, "服务正在关闭")
			return
		}
		s.requestWG.Add(1)
		s.streamMu.Unlock()
		defer s.requestWG.Done()
		s.serveRecorded(w, r, next)
	})
}

func (s *Server) secureRequest(r *http.Request) bool {
	return r.TLS != nil || (s.trustProxy && strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https"))
}

func (s *Server) sessionHash(rawToken string) string {
	return store.HashSHA256(s.adminKeyHash + ":" + rawToken)
}

type authCtx struct {
	role string // "platform" | "tenant"
	// tenantID scopes every store query: always "" for platform sessions.
	tenantID   string
	tenantName string
	// selfTenantID/selfTenantName name the user account behind a platform
	// session opened with an is_admin tenant's credentials ("" for admin.key).
	// They are identity only and never widen or narrow data access.
	selfTenantID   string
	selfTenantName string
}

func sessionIdentity(role, id, name string) authCtx {
	if role == "platform" {
		return authCtx{role: role, selfTenantID: id, selfTenantName: name}
	}
	return authCtx{role: role, tenantID: id, tenantName: name}
}

// identity returns the tenant a frontend should treat as "my account".
func (a authCtx) identity() (string, string) {
	if a.role == "platform" {
		return a.selfTenantID, a.selfTenantName
	}
	return a.tenantID, a.tenantName
}

func (a authCtx) actor() string {
	if a.role == "platform" {
		if a.selfTenantID != "" {
			return "admin:" + a.selfTenantID
		}
		return "platform_key"
	}
	return "tenant:" + a.tenantID
}

// A long ledger query may hold its sole connection. Limit both the wait
// time and the number of outstanding probes so /healthz stays responsive.
func (s *Server) usageHealthy(ctx context.Context) bool {
	if s.usageStore == nil {
		return false
	}
	select {
	case s.usageProbe <- struct{}{}:
	default:
		return false
	}
	result := make(chan bool, 1)
	go func() {
		defer func() { <-s.usageProbe }()
		result <- s.usageStore.Ping() == nil
	}()
	select {
	case ok := <-result:
		return ok
	case <-ctx.Done():
		return false
	case <-time.After(250 * time.Millisecond):
		return false
	}
}

// Handler returns the main Control Plane HTTP handler (Admin Console + Customer Portal + REST API).
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		status := http.StatusOK
		if s.store.Ping() != nil {
			status = http.StatusServiceUnavailable
		}
		healthy := s.usageHealthy(r.Context())
		reason := ""
		if !healthy && (s.usageOn || s.usageFailed || s.usageStore != nil) {
			reason = "用量库不可用"
		}
		writeJSON(w, status, map[string]any{"ok": status == 200, "usageEnabled": s.usageOn, "usageHealthy": healthy, "usageError": reason})
	})

	// Auth endpoints
	mux.HandleFunc("POST /api/auth/login", s.handleLogin)
	mux.HandleFunc("POST /api/auth/logout", s.handleLogout)
	mux.HandleFunc("GET /api/auth/me", s.requireAuth(false, s.handleMe))

	// Snapshot
	mux.HandleFunc("GET /api/state", s.requireAuth(false, s.handleState))

	// Accounts onboarding & lifecycle (platform only)
	s.registerExclusiveRoutes(mux)
	mux.HandleFunc("POST /api/accounts/login/device/start", s.requireAuth(true, s.handleDeviceLoginStart))
	mux.HandleFunc("GET /api/accounts/login/device/{flowId}", s.requireAuth(true, s.handleDeviceLoginPoll))
	mux.HandleFunc("POST /api/accounts/login/device/{flowId}/cancel", s.requireAuth(true, s.handleDeviceLoginCancel))
	mux.HandleFunc("POST /api/accounts/login/pkce/start", s.requireAuth(true, s.handlePKCEStart))
	mux.HandleFunc("POST /api/accounts/login/pkce/complete", s.requireAuth(true, s.handlePKCEComplete))
	mux.HandleFunc("POST /api/accounts/import", s.requireAuth(true, s.handleAccountImport))
	mux.HandleFunc("GET /api/accounts/import-receipts/{batchId}", s.requireAuth(true, s.handleImportReceiptGet))
	mux.HandleFunc("PATCH /api/accounts/{id}", s.requireAuth(true, s.handleAccountPatch))
	mux.HandleFunc("POST /api/accounts/{id}/refresh", s.requireAuth(true, s.handleAccountRefresh))
	mux.HandleFunc("POST /api/portal/check-usage", s.requireAuth(false, s.handleAccountsCheckUsageBatch))
	mux.HandleFunc("POST /api/accounts/check-usage", s.requireAuth(false, s.handleAccountsCheckUsageBatch))
	mux.HandleFunc("POST /api/accounts/{id}/check-usage", s.requireAuth(true, s.handleAccountCheckUsage))
	mux.HandleFunc("POST /api/accounts/{id}/mark-lost", s.requireAuth(true, s.handleAccountMarkLost))
	mux.HandleFunc("DELETE /api/accounts/{id}", s.requireAuth(true, s.handleAccountDelete))

	// Tenants & Pools (platform only)
	mux.HandleFunc("POST /api/tenants", s.requireAuth(true, s.handleTenantCreate))
	mux.HandleFunc("PATCH /api/tenants/{id}", s.requireAuth(true, s.handleTenantUpdate))
	mux.HandleFunc("POST /api/pools", s.requireAuth(true, s.handlePoolCreate))
	mux.HandleFunc("PATCH /api/pools/{id}", s.requireAuth(true, s.handlePoolUpdate))
	mux.HandleFunc("GET /api/pools/{id}/delete-preview", s.requireAuth(true, s.handlePoolPreview))
	mux.HandleFunc("POST /api/pools/{id}/membership-preview", s.requireAuth(true, s.handlePoolPreview))
	mux.HandleFunc("GET /api/tenants/{id}/pools/{poolId}/unbind-preview", s.requireAuth(true, s.handlePoolPreview))
	mux.HandleFunc("DELETE /api/pools/{id}", s.requireAuth(true, s.handlePoolDelete))

	// Devices & enrollment codes (platform + tenant)
	mux.HandleFunc("POST /api/codes", s.requireAuth(false, s.handleCodeCreate))
	mux.HandleFunc("POST /api/devices/{id}/revoke", s.requireAuth(false, s.handleDeviceRevoke))

	// Grants & leases (platform + tenant)
	mux.HandleFunc("POST /api/grants", s.requireAuth(false, s.handleGrantCreate))
	mux.HandleFunc("POST /api/grants/{id}/release", s.requireAuth(false, s.handleGrantRelease))
	mux.HandleFunc("POST /api/grants/{id}/rotate", s.requireAuth(false, s.handleGrantRotate))

	// Observed token usage (independent of /api/state polling).
	s.registerUsageRoutes(mux)
	mux.HandleFunc("GET /api/budgets", s.requireAuth(false, s.handleBudgets))
	mux.HandleFunc("GET /api/budgets/eligibility", s.requireAuth(false, s.handleBudgetEligibility))
	mux.HandleFunc("POST /api/admin/budgets", s.requireAuth(true, s.handleBudgetChange))
	mux.HandleFunc("POST /api/admin/budgets/refresh-radar", s.requireAuth(true, s.handleRadarRefresh))
	mux.HandleFunc("POST /api/admin/budgets/calibrate", s.requireAuth(true, s.handleCalibration))
	mux.HandleFunc("POST /api/admin/budgets/retry-start", s.requireAuth(true, s.handleRetryBudgetStartup))

	// Health probes & managed-pool swap requests.
	s.registerSwapRoutes(mux)
	s.registerErrorRoutes(mux)

	// Agent HTTPS / WSS routes on the primary Control Plane domain (Bearer device token & optional mTLS).
	s.registerAgentRoutes(mux)

	// Published desktop client releases (public, read-only).
	s.registerReleaseRoutes(mux)

	// Static embedded frontend: "/" is the Customer Portal, "/admin/" the
	// Admin Console; shared styles/scripts/favicon live at the root.
	staticFS, err := fs.Sub(web.Assets, ".")
	if err != nil {
		log.Fatalf("embed web assets failed: %v", err)
	}
	redirect := func(to string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, to, http.StatusFound)
		}
	}
	mux.HandleFunc("GET /admin", redirect("/admin/"))
	// Legacy portal location (bookmarks, older desktop clients).
	mux.HandleFunc("GET /portal", redirect("/"))
	mux.HandleFunc("GET /portal/{$}", redirect("/"))
	files := http.FileServerFS(staticFS)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api" && !strings.HasPrefix(r.URL.Path, "/api/") {
			files.ServeHTTP(w, r)
			return
		}
		// The catch-all file handler otherwise hides ServeMux's 405.
		var allowed []string
		probe := r.Clone(r.Context())
		for _, method := range []string{"DELETE", "GET", "HEAD", "PATCH", "POST", "PUT"} {
			probe.Method = method
			if _, pattern := mux.Handler(probe); pattern != "" && pattern != "/" {
				allowed = append(allowed, method)
			}
		}
		if len(allowed) > 0 {
			w.Header().Set("Allow", strings.Join(allowed, ", "))
			writeErr(w, 405, "接口不支持此请求方法")
			return
		}
		writeErr(w, 404, "接口不存在")
	})

	protected := http.NewCrossOriginProtection().Handler(mux)
	return s.trackRequests(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		if s.secureRequest(r) {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000")
		}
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
			if !errors.Is(err, store.ErrNotFound) && !errors.Is(err, store.ErrForbidden) {
				writeErr(w, 503, "暂时无法核验会话，请稍后重试")
				return
			}
			writeErr(w, http.StatusUnauthorized, "登录会话无效或已过期，请重新登录")
			return
		}
		if platformOnly && role != "platform" {
			writeErr(w, http.StatusForbidden, "仅平台管理员可执行此操作")
			return
		}
		a := sessionIdentity(role, tenantID, tenantName)
		next(w, r, a)
	}
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Key      string `json:"key"`
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &body, 8192) {
		return
	}
	var role, tenantID, tenantName string
	var tenantKeyVersion int64
	if strings.TrimSpace(body.Username) != "" {
		tid, tname, tstatus, tkv, tadmin, err := s.store.LookupTenantByCredentials(body.Username, body.Password)
		if err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				writeErr(w, 503, "暂时无法核验账号，请稍后重试")
				return
			}
			writeErr(w, http.StatusUnauthorized, "账号或密码错误")
			return
		}
		// Tenants never expire; only an administrator suspension blocks login.
		if tstatus != "active" {
			writeErr(w, http.StatusForbidden, "该账号已被暂停，请联系管理员")
			return
		}
		// An is_admin user signs into a platform session that still records
		// their own tenant identity. Desktop device login never sees this.
		role = "tenant"
		if tadmin {
			role = "platform"
		}
		tenantID = tid
		tenantName = tname
		tenantKeyVersion = tkv
	} else {
		// Key login is reserved for the platform admin key; tenants sign in with username + password.
		keyHash := store.HashSHA256(strings.TrimSpace(body.Key))
		if subtle.ConstantTimeCompare([]byte(keyHash), []byte(s.adminKeyHash)) != 1 {
			writeErr(w, http.StatusUnauthorized, "管理密钥无效")
			return
		}
		role = "platform"
	}

	if old, err := r.Cookie(sessionCookieName); err == nil && old.Value != "" {
		s.endBrowserSession(s.sessionHash(old.Value))
	}
	rawTok := store.NewSecret()
	if tenantID != "" {
		create := s.store.CreateTenantSession
		if role == "platform" {
			create = s.store.CreateAdminTenantSession
		}
		if err := create(s.sessionHash(rawTok), tenantID, tenantKeyVersion, 12*time.Hour); err != nil {
			writeStoreErr(w, err)
			return
		}
	} else {
		if err := s.store.CreateSession(s.sessionHash(rawTok), role, tenantID, 12*time.Hour); err != nil {
			writeStoreErr(w, err)
			return
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    rawTok,
		Path:     "/",
		MaxAge:   12 * 3600,
		HttpOnly: true,
		Secure:   s.secureRequest(r),
		SameSite: http.SameSiteStrictMode,
	})
	s.handleMe(w, r, sessionIdentity(role, tenantID, tenantName))
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		s.endBrowserSession(s.sessionHash(c.Value))
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   s.secureRequest(r),
		SameSite: http.SameSiteStrictMode,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request, a authCtx) {
	tid, tname := a.identity()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"role":         a.role,
		"tenantId":     tid,
		"tenantName":   tname,
		"selfTenantId": tid,
		"actor":        a.actor(),
	})
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request, a authCtx) {
	snap, err := s.store.BuildSnapshot(a.role, a.tenantID, s.agentEndpoint, s.hub.IsOnline)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	// Platform snapshots stay unscoped; tenantId only names the admin's own account.
	snap.TenantID, snap.TenantName = a.identity()
	writeJSON(w, http.StatusOK, struct {
		store.DashboardSnapshot
		SelfTenantID  string `json:"selfTenantId"`
		Actor         string `json:"actor"`
		LoginInstance string `json:"loginInstance"`
	}{snap, snap.TenantID, a.actor(), store.HashSHA256("portal-budget-warnings:v1:" + s.exclusiveSession(r))[:32]})
}

// --- Account Onboarding ---

func (s *Server) handleDeviceLoginStart(w http.ResponseWriter, r *http.Request, a authCtx) {
	var body struct {
		Label           string `json:"label"`
		ProxyURL        string `json:"proxyUrl"`
		DispatchMode    string `json:"dispatchMode"`
		MaxShared       int    `json:"maxShared"`
		ReauthAccountID string `json:"reauthAccountId"`
	}
	if !decodeJSON(w, r, &body, 8192) {
		return
	}
	dm := strings.TrimSpace(body.DispatchMode)
	if dm != "" && dm != store.GrantShare && dm != store.GrantLease {
		writeErr(w, http.StatusBadRequest, "分发模式仅支持 share 或 lease")
		return
	}
	if err := oauth.ValidateProxyURL(body.ProxyURL); err != nil {
		writeErr(w, http.StatusBadRequest, oauth.SanitizeError(err))
		return
	}
	if !validNewLabel(body.Label, body.ReauthAccountID) {
		writeErr(w, http.StatusBadRequest, "账号备注最多 64 个字符")
		return
	}
	f, err := s.startDeviceFlow(r.Context(), body.Label, body.ProxyURL, dm, body.MaxShared, body.ReauthAccountID, nil, a.actor())
	if err != nil {
		writeErr(w, http.StatusBadGateway, oauth.SanitizeError(err))
		return
	}
	writeDeviceChallenge(w, f)
}

// Match the limit that editing applies. A re-login may resubmit the label the
// account already has, which can predate that limit.
func validNewLabel(label, reauthAccountID string) bool {
	return reauthAccountID != "" || utf8.RuneCountInString(strings.TrimSpace(label)) <= 64
}

func writeDeviceChallenge(w http.ResponseWriter, f *deviceFlow) {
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
	if !ok || (f.exclusive != nil && f.exclusive.session != s.exclusiveSession(r)) {
		s.flows.mu.Unlock()
		writeErr(w, http.StatusNotFound, "登录流程不存在或已过期")
		return
	}
	status := f.Status
	phase := f.Status
	if status == "completing" {
		status = "pending"
	}
	resp := map[string]any{
		"flowId":          f.ID,
		"status":          status,
		"phase":           phase,
		"canCancel":       phase == "pending",
		"expiresAt":       f.ExpiresAt.UTC().Format(time.RFC3339),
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
	phase, ok := s.flows.cancelForSession(r.PathValue("flowId"), s.exclusiveSession(r))
	if !ok {
		writeErr(w, http.StatusNotFound, "登录流程不存在或已过期")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cancelled": phase == "cancelled", "phase": phase})
}

func (s *Server) handlePKCEStart(w http.ResponseWriter, r *http.Request, _ authCtx) {
	var body struct {
		Label           string `json:"label"`
		ProxyURL        string `json:"proxyUrl"`
		DispatchMode    string `json:"dispatchMode"`
		MaxShared       int    `json:"maxShared"`
		ReauthAccountID string `json:"reauthAccountId"`
	}
	if !decodeJSON(w, r, &body, 8192) {
		return
	}
	dm := strings.TrimSpace(body.DispatchMode)
	if dm != "" && dm != store.GrantShare && dm != store.GrantLease {
		writeErr(w, http.StatusBadRequest, "分发模式仅支持 share 或 lease")
		return
	}
	if err := oauth.ValidateProxyURL(body.ProxyURL); err != nil {
		writeErr(w, http.StatusBadRequest, oauth.SanitizeError(err))
		return
	}
	if !validNewLabel(body.Label, body.ReauthAccountID) {
		writeErr(w, http.StatusBadRequest, "账号备注最多 64 个字符")
		return
	}
	pf, ch, err := s.startPKCEFlow(body.Label, body.ProxyURL, dm, body.MaxShared, body.ReauthAccountID)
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
	code, state, err := oauth.ParseCallbackInput(body.CallbackURL)
	if err != nil {
		writeCodedErr(w, http.StatusBadRequest, "pkce_callback_invalid", err.Error(), nil)
		return
	}
	pf, ok := s.flows.claimPKCEFlow(body.FlowID, s.store.Now())
	if !ok {
		writeCodedErr(w, http.StatusBadRequest, "pkce_flow_ended", "PKCE 登录会话不存在、已被使用或已过期，请重新生成授权链接", nil)
		return
	}
	if state == "" || subtle.ConstantTimeCompare([]byte(state), []byte(pf.State)) != 1 {
		writeCodedErr(w, http.StatusBadRequest, "pkce_state_mismatch", "回调 URL 中的 state 缺失或不匹配", nil)
		return
	}

	exCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
	authRes, err := s.oauth.ExchangeAuthCode(exCtx, code, pf.CodeVerifier, pf.RedirectURI, pf.ProxyURL)
	cancel()
	if err != nil {
		writeCodedErr(w, http.StatusBadGateway, "pkce_exchange_failed", oauth.SanitizeError(err), nil)
		return
	}

	accID, prevRT, wipedDevices, err := s.coord.UpsertReauthAccount(store.AccountUpsertInput{
		ReauthAccountID:  pf.ReauthAccountID,
		Label:            pf.Label,
		Email:            authRes.UserInfo.Email,
		ChatGPTAccountID: authRes.UserInfo.ChatGPTAccountID,
		ChatGPTUserID:    authRes.UserInfo.ChatGPTUserID,
		OrgID:            authRes.UserInfo.OrgID,
		PlanType:         authRes.UserInfo.PlanType,
		DispatchMode:     pf.DispatchMode,
		SetDispatchMode:  pf.DispatchMode != "",
		ProxyURL:         pf.ProxyURL,
		MaxShared:        pf.MaxShared,
		SetMaxShared:     pf.MaxShared > 0,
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

func (s *Server) handleImportReceiptGet(w http.ResponseWriter, r *http.Request, a authCtx) {
	batchID := strings.TrimSpace(r.PathValue("batchId"))
	items, err := s.store.GetImportBatch(a.actor(), batchID)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"clientBatchId": batchID, "items": items})
}

func (s *Server) handleAccountImport(w http.ResponseWriter, r *http.Request, a authCtx) {
	var body struct {
		ClientBatchID   string `json:"clientBatchId"`
		Label           string `json:"label"`
		ProxyURL        string `json:"proxyUrl"`
		DispatchMode    string `json:"dispatchMode"`
		MaxShared       int    `json:"maxShared"`
		ForceRefresh    bool   `json:"forceRefresh"`
		ReauthAccountID string `json:"reauthAccountId"`
		Payload         string `json:"payload"`
	}
	if !decodeJSON(w, r, &body, 2<<20) {
		return
	}
	dm := strings.TrimSpace(body.DispatchMode)
	if dm != "" && dm != store.GrantShare && dm != store.GrantLease {
		writeErr(w, http.StatusBadRequest, "分发模式仅支持 share 或 lease")
		return
	}
	if err := oauth.ValidateProxyURL(body.ProxyURL); err != nil {
		writeErr(w, http.StatusBadRequest, oauth.SanitizeError(err))
		return
	}
	if !validNewLabel(body.Label, body.ReauthAccountID) {
		writeErr(w, http.StatusBadRequest, "账号备注最多 64 个字符")
		return
	}
	entries, err := importEntries(body.Payload)
	if err != nil || len(entries) == 0 {
		writeErr(w, http.StatusBadRequest, "导入内容必须为有效的凭据 JSON 对象或非空数组")
		return
	}
	if body.ReauthAccountID != "" && len(entries) != 1 {
		writeErr(w, http.StatusBadRequest, "重新登录指定账号时只能导入单条凭据")
		return
	}
	batchID := strings.TrimSpace(body.ClientBatchID)
	if batchID != "" {
		existing, existed, err := s.store.ReserveImportBatch(a.actor(), batchID, len(entries))
		if err != nil {
			writeStoreErr(w, err)
			return
		}
		if existed {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":            true,
				"reconciled":    true,
				"clientBatchId": batchID,
				"items":         existing,
			})
			return
		}
		_, _ = s.store.PruneImportReceipts(7 * 86400)
	}
	imported := make([]map[string]any, 0, len(entries))
	failed := make([]map[string]any, 0)
	firstStatus, firstError := 0, ""
	// Recovery infers from the last saved receipt which entries were started.
	// Import nothing more once a receipt could not be saved.
	stopped := false
	mark := func(index int, status, accountID, detail string) {
		if err := s.store.MarkImportItem(a.actor(), batchID, index, status, accountID, detail); err != nil {
			log.Printf("import receipt for item %d not saved: %s", index+1, oauth.SanitizeError(err))
			stopped = true
		}
	}
	if batchID != "" {
		defer func() { _ = s.store.SettleImportBatch(a.actor(), batchID) }()
	}
	fail := func(index, status int, msg string) {
		if firstStatus == 0 {
			firstStatus, firstError = status, msg
		}
		failed = append(failed, map[string]any{"index": index, "error": msg})
		if batchID != "" {
			mark(index-1, store.ImportReceiptFailed, "", msg)
		}
	}
	seen := make(map[string]int)
	for i, entry := range entries {
		idx := i + 1
		if r.Context().Err() != nil {
			if batchID != "" {
				for rem := i; rem < len(entries); rem++ {
					mark(rem, store.ImportReceiptUnknown, "", "连接中断，未处理")
				}
			}
			return // An already started rotation has been committed before moving on.
		}
		if stopped {
			fail(idx, http.StatusInternalServerError, "前一项的结果未能保存，导入已停止，本项未处理")
			continue
		}
		items, err := oauth.ParseImportedPayloads(string(entry), s.store.Now())
		if err != nil || len(items) != 1 {
			fail(idx, http.StatusBadRequest, "凭据无效，请检查令牌和代理地址")
			continue
		}
		item := items[0]
		if item.Bundle.HasRefreshToken() {
			hash := store.HashSHA256(item.Bundle.RefreshToken)
			if first := seen[hash]; first != 0 {
				fail(idx, http.StatusConflict, fmt.Sprintf("与第 %d 条凭据的 refresh_token 重复", first))
				continue
			}
			seen[hash] = idx
		}
		proxy := strings.TrimSpace(body.ProxyURL)
		if proxy == "" {
			proxy = item.ProxyURL
		}
		if body.ReauthAccountID != "" {
			acc, err := s.store.GetAccount(body.ReauthAccountID)
			if err != nil {
				status, msg := storeErrorResponse(err)
				fail(idx, status, msg)
				continue
			}
			if proxy == "" || proxy == oauth.RedactProxyURL(acc.ProxyURL) {
				proxy = acc.ProxyURL
			}
		}
		label := strings.TrimSpace(body.Label)
		if label == "" {
			label = item.Label
		} else if len(entries) > 1 {
			label = fmt.Sprintf("%s-%d", label, idx)
		}
		ui := item.UserInfo
		id, prevRT, wipedDevices, err := s.coord.UpsertReauthAccount(store.AccountUpsertInput{
			ReauthAccountID: body.ReauthAccountID, Label: label, Email: ui.Email,
			ChatGPTAccountID: ui.ChatGPTAccountID, ChatGPTUserID: ui.ChatGPTUserID,
			OrgID: ui.OrgID, PlanType: ui.PlanType, DispatchMode: dm, SetDispatchMode: dm != "", ProxyURL: proxy,
			MaxShared: body.MaxShared, SetMaxShared: body.MaxShared > 0, ForceRefresh: body.ForceRefresh,
			ATExpiresAt: item.ATExpiresAt, Bundle: item.Bundle, SourceKind: "import",
			Detail: fmt.Sprintf("导入凭据 (forceRefresh=%t)", body.ForceRefresh), Actor: a.actor(),
		})
		if err != nil {
			status, msg := storeErrorResponse(err)
			if rw, ok := w.(*responseStatus); ok && status >= 500 {
				rw.msg = err.Error()
			}
			fail(idx, status, msg)
			continue
		}
		s.postReloginCleanup(id, prevRT, proxy, wipedDevices)
		if body.ForceRefresh {
			if saved, err := s.store.GetAccount(id); err == nil {
				ui.Email, ui.PlanType = saved.Email, saved.PlanType
			}
		}
		if batchID != "" {
			mark(i, store.ImportReceiptCommitted, id, "")
		}
		imported = append(imported, map[string]any{"index": idx, "accountId": id, "email": ui.Email, "planType": ui.PlanType})
	}
	resp := map[string]any{"ok": len(failed) == 0, "imported": imported, "failed": failed}
	if batchID != "" {
		resp["clientBatchId"] = batchID
	}
	status := http.StatusOK
	if len(imported) == 0 {
		status, resp["error"] = firstStatus, firstError
	}
	writeJSON(w, status, resp)
}

// Split batches before parsing individual credentials. A later bad item must
// not hide the outcome of earlier, irreversible rotations.
func importEntries(payload string) ([]json.RawMessage, error) {
	raw := []byte(strings.TrimSpace(payload))
	if len(raw) > 0 && raw[0] == '[' {
		var entries []json.RawMessage
		err := json.Unmarshal(raw, &entries)
		return entries, err
	}
	var wrapper struct {
		Accounts []json.RawMessage `json:"accounts"`
	}
	if err := json.Unmarshal(raw, &wrapper); err != nil {
		return nil, err
	}
	if wrapper.Accounts != nil {
		return wrapper.Accounts, nil
	}
	return []json.RawMessage{raw}, nil
}

func (s *Server) wipeRevokedGrant(accountID, deviceID, reason string) {
	grantID, err := s.store.LatestRevokedGrantID(accountID, deviceID)
	if err != nil {
		log.Printf("revoked grant lookup: %s", oauth.SanitizeError(err))
		return
	}
	if grantID != "" {
		s.hub.Send(deviceID, hub.ServerMessage{Type: "wipe", GrantID: grantID, AccountID: accountID, Reason: reason})
	}
}

func (s *Server) postReloginCleanup(accountID, prevRT, proxyURL string, wipedDevices []string) {
	for _, devID := range wipedDevices {
		s.wipeRevokedGrant(accountID, devID, "账号已由管理员重新登录，旧凭据已作废")
	}
	if prevRT != "" {
		s.revokeWG.Go(func() {
			defer s.errors.RecoverGo("flows")
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := s.oauth.Revoke(ctx, prevRT, proxyURL); err != nil {
				log.Printf("warning: revoke previous credentials for account %s: %s", accountID, oauth.SanitizeError(err))
			}
		})
	}
}

// --- Account Maintenance ---

func (s *Server) handleAccountPatch(w http.ResponseWriter, r *http.Request, a authCtx) {
	id := r.PathValue("id")
	var body struct {
		Label        string   `json:"label"`
		ProxyURL     string   `json:"proxyUrl"`
		DispatchMode string   `json:"dispatchMode"`
		MaxShared    int      `json:"maxShared"`
		PoolIDs      []string `json:"poolIds"`
	}
	if !decodeJSON(w, r, &body, 16384) {
		return
	}
	if err := oauth.ValidateProxyURL(body.ProxyURL); err != nil {
		writeErr(w, http.StatusBadRequest, oauth.SanitizeError(err))
		return
	}
	devices, err := s.store.UpdateAccountMetaWithSync(id, body.Label, body.ProxyURL, body.DispatchMode, body.MaxShared, body.PoolIDs, a.actor())
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if !s.applyPoolChange(w, devices) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAccountRefresh(w http.ResponseWriter, r *http.Request, _ authCtx) {
	id := r.PathValue("id")
	gen, atExp, err := s.coord.RefreshAccount(r.Context(), id, "管理员手动触发续签")
	if err != nil {
		if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrGenerationConflict) || errors.Is(err, store.ErrNotFound) {
			writeStoreErr(w, err)
			return
		}
		writeErr(w, http.StatusBadGateway, oauth.SanitizeError(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"generation":  gen,
		"atExpiresAt": store.FormatTime(atExp),
	})
}

func (s *Server) handleAccountsCheckUsageBatch(w http.ResponseWriter, r *http.Request, a authCtx) {
	var body struct {
		Force bool `json:"force"`
	}
	if r.ContentLength != 0 && !decodeJSON(w, r, &body, 1024) {
		return
	}
	tenant := strings.TrimSpace(r.URL.Query().Get("tenantId"))
	if a.role != "platform" {
		if tenant != "" && tenant != a.tenantID {
			writeStoreErr(w, store.ErrForbidden)
			return
		}
		tenant = a.tenantID
	}
	if tenant == "" && (a.role != "platform" || r.Pattern == "POST /api/portal/check-usage" || r.URL.Query().Has("tenantId")) {
		writeErr(w, 400, "请指定要核对的租户")
		return
	}
	scope := "platform"
	var allowIDs []string
	var err error
	if tenant != "" {
		scope = "tenant"
		allowIDs, err = s.store.ListTenantVisibleAccountIDs(tenant)
		if allowIDs == nil {
			allowIDs = []string{}
		}
	}
	minAge := 30 * time.Second
	if body.Force {
		minAge = 0
	}
	var checked, failed, skipped int
	if err == nil {
		checked, failed, skipped, err = s.coord.RefreshUsageBatchResult(r.Context(), allowIDs, minAge)
	}
	out := map[string]any{"ok": err == nil && (checked > 0 || failed == 0), "checked": checked, "failed": failed, "skipped": skipped, "scope": scope, "candidateError": ""}
	if err != nil {
		out["error"] = "无法读取查额候选列表"
		out["candidateError"] = out["error"]
		writeJSON(w, 503, out)
		return
	}
	writeJSON(w, 200, out)
}

func (s *Server) handleAccountCheckUsage(w http.ResponseWriter, r *http.Request, _ authCtx) {
	id := r.PathValue("id")
	q, err := s.coord.CheckAccountUsage(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeStoreErr(w, err)
			return
		}
		writeErr(w, http.StatusBadGateway, oauth.SanitizeError(err))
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
		s.wipeRevokedGrant(id, devID, "租约已被标记为失联，请清除本地凭据")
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

// tenantPoolBody is one tenant x pool binding in a request; ExpiresAt is
// RFC3339 or YYYY-MM-DD (end of that UTC day), "" meaning permanent.
type tenantPoolBody struct {
	PoolID    string `json:"poolId"`
	ExpiresAt string `json:"expiresAt"`
}

func parseTenantPools(in []tenantPoolBody) ([]store.TenantPoolInput, error) {
	if in == nil {
		return nil, nil
	}
	out := make([]store.TenantPoolInput, 0, len(in))
	for _, p := range in {
		exp, err := parseOptionalRFC3339(p.ExpiresAt)
		if err != nil {
			return nil, err
		}
		out = append(out, store.TenantPoolInput{PoolID: p.PoolID, ExpiresAt: exp})
	}
	return out, nil
}

// applyPoolChange reclaims grants whose pool entitlement lapsed (Mode A wipe,
// Mode B two-phase return), syncs devices whose grant end time moved, and
// reconciles pool_managed tenants whose bound pool lapsed or gained capacity.
func (s *Server) applyPoolChange(w http.ResponseWriter, devices []string) bool {
	if err := s.coord.ExpireGrants(); err != nil {
		writeStoreErr(w, err)
		return false
	}
	s.coord.SyncGrantTerms(devices)
	s.reconcileManagedTenants()
	s.signalBudget()
	return true
}

func (s *Server) handleTenantCreate(w http.ResponseWriter, r *http.Request, a authCtx) {
	var body struct {
		Name            string           `json:"name"`
		Username        string           `json:"username"`
		Password        string           `json:"password"`
		PlanName        string           `json:"planName"`
		MaxDevices      int              `json:"maxDevices"`
		MaxSharedGrants int              `json:"maxSharedGrants"`
		MaxLeases       int              `json:"maxLeases"`
		PoolIDs         []string         `json:"poolIds"`
		Pools           []tenantPoolBody `json:"pools"`
		IsAdmin         *bool            `json:"isAdmin"`
		tenantModeBody
	}
	if !decodeJSON(w, r, &body, 16384) {
		return
	}
	pools, err := parseTenantPools(body.Pools)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	id, err := s.store.CreateTenant(store.TenantInput{
		UserKind:            body.UserKind,
		ExclusiveAutoSwitch: body.ExclusiveAutoSwitch,
		IsAdmin:             body.IsAdmin,
		Name:                body.Name,
		Username:            body.Username,
		Password:            body.Password,
		PlanName:            body.PlanName,
		MaxDevices:          body.MaxDevices,
		MaxSharedGrants:     body.MaxSharedGrants,
		MaxLeases:           body.MaxLeases,
		PoolIDs:             body.PoolIDs,
		Pools:               pools,
		Mode:                body.config(),
	}, a.actor())
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
}

func (s *Server) handleTenantUpdate(w http.ResponseWriter, r *http.Request, a authCtx) {
	id := r.PathValue("id")
	var body struct {
		Name            string           `json:"name"`
		Username        string           `json:"username"`
		Password        string           `json:"password"`
		Status          string           `json:"status"`
		PlanName        string           `json:"planName"`
		MaxDevices      int              `json:"maxDevices"`
		MaxSharedGrants int              `json:"maxSharedGrants"`
		MaxLeases       int              `json:"maxLeases"`
		PoolIDs         []string         `json:"poolIds"`
		Pools           []tenantPoolBody `json:"pools"`
		IsAdmin         *bool            `json:"isAdmin"`
		// Pool ID to the impactDigest returned by its unbind preview.
		UnbindDigests map[string]string `json:"unbindDigests"`
		tenantModeBody
	}
	if !decodeJSON(w, r, &body, 16384) {
		return
	}
	if id == a.selfTenantID && (strings.TrimSpace(body.Status) == "suspended" || (body.IsAdmin != nil && !*body.IsAdmin)) {
		writeCodedErr(w, 409, "self_lockout", "不能停用本人账号或撤销自己的管理员权限，请由其他管理员操作", nil)
		return
	}
	pools, err := parseTenantPools(body.Pools)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	devices, err := s.store.UpdateTenantWithSync(id, store.TenantInput{
		UserKind:            body.UserKind,
		ExclusiveAutoSwitch: body.ExclusiveAutoSwitch,
		IsAdmin:             body.IsAdmin,
		Name:                body.Name,
		Username:            body.Username,
		Password:            body.Password,
		Status:              body.Status,
		PlanName:            body.PlanName,
		MaxDevices:          body.MaxDevices,
		MaxSharedGrants:     body.MaxSharedGrants,
		MaxLeases:           body.MaxLeases,
		PoolIDs:             body.PoolIDs,
		Pools:               pools,
		Mode:                body.config(),
		UnbindDigests:       body.UnbindDigests,
	}, a.actor())
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if !s.applyPoolChange(w, devices) {
		return
	}
	s.syncTenantAccess(id)
	s.coord.NotifyTenantDevices(id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handlePoolCreate(w http.ResponseWriter, r *http.Request, a authCtx) {
	var body struct {
		Name        string   `json:"name"`
		Description string   `json:"description"`
		AccountIDs  []string `json:"accountIds"`
		poolVisibilityBody
	}
	if !decodeJSON(w, r, &body, 16384) {
		return
	}
	id, err := s.store.CreatePool(body.Name, body.Description, body.AccountIDs, a.actor())
	if err == nil {
		err = s.applyPoolVisibility(id, body.poolVisibilityBody)
	}
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
}

func (s *Server) handlePoolUpdate(w http.ResponseWriter, r *http.Request, a authCtx) {
	id := r.PathValue("id")
	var body struct {
		Name            string   `json:"name"`
		Description     string   `json:"description"`
		AccountIDs      []string `json:"accountIds"`
		ExpectedVersion *int64   `json:"expectedVersion"`
		ExpectedDigest  *string  `json:"expectedDigest"`
		poolVisibilityBody
	}
	if !decodeJSON(w, r, &body, 16384) {
		return
	}
	var devices []string
	var err error
	if body.ExpectedVersion == nil && body.ExpectedDigest == nil {
		devices, err = s.store.UpdatePoolWithSync(id, body.Name, body.Description, body.AccountIDs, a.actor())
	} else {
		preview, e := s.store.PreviewPoolMembershipChange(id, body.AccountIDs)
		if e != nil {
			writeStoreErr(w, e)
			return
		}
		version, digest := preview.Version, preview.ImpactDigest
		if body.ExpectedVersion != nil {
			version = *body.ExpectedVersion
		}
		if body.ExpectedDigest != nil {
			digest = *body.ExpectedDigest
		}
		devices, err = s.store.UpdatePoolConfirmed(id, body.Name, body.Description, body.AccountIDs, version, digest, a.actor())
	}
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if err := s.applyPoolVisibility(id, body.poolVisibilityBody); err != nil {
		writeStoreErr(w, err)
		return
	}
	if !s.applyPoolChange(w, devices) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handlePoolPreview(w http.ResponseWriter, r *http.Request, _ authCtx) {
	id := r.PathValue("id")
	var impact store.PoolImpact
	var err error
	switch {
	case r.PathValue("poolId") != "":
		// The other pools that the same edit unbinds.
		impact, err = s.store.PreviewTenantPoolUnbind(id, r.PathValue("poolId"), r.URL.Query()["with"]...)
	case r.Method == http.MethodPost:
		var body struct {
			AccountIDs []string `json:"accountIds"`
		}
		if !decodeJSON(w, r, &body, 16384) {
			return
		}
		impact, err = s.store.PreviewPoolMembershipChange(id, body.AccountIDs)
	default:
		impact, err = s.store.PreviewPoolDelete(id)
	}
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, impact)
}

func (s *Server) handlePoolDelete(w http.ResponseWriter, r *http.Request, a authCtx) {
	id := r.PathValue("id")
	p, err := s.store.PreviewPoolDelete(id)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if len(p.EnforceRules) > 0 {
		writeStoreErr(w, &store.PoolConflict{Code: "pool_enforced", Impact: p})
		return
	}
	digest := r.URL.Query().Get("expectedDigest")
	if r.ContentLength != 0 {
		var body struct {
			ExpectedDigest string `json:"expectedDigest"`
		}
		if !decodeJSON(w, r, &body, 2048) {
			return
		}
		if body.ExpectedDigest != "" {
			if digest != "" && body.ExpectedDigest != digest {
				writeErr(w, 400, "两处确认摘要不一致")
				return
			}
			digest = body.ExpectedDigest
		}
	}
	if len(p.Active)+len(p.Standby)+len(p.Lease)+len(p.Shortened) > 0 && digest != p.ImpactDigest {
		writeCodedErr(w, 409, "pool_impact_confirm_required", "请重新核对受影响的授权并确认删除", &p)
		return
	}
	// Pin even an empty preview so a concurrent grant cannot be silently lost.
	if digest == "" {
		digest = p.ImpactDigest
	}
	devices, err := s.store.DeletePoolConfirmed(id, digest, a.actor())
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if !s.applyPoolChange(w, devices) {
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "impact": p, "reconciledDevices": len(devices)})
}

// --- Devices & Codes ---

func externalEndpoint(ep string) bool {
	u, err := url.Parse(ep)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || oauth.ValidateProxyURL(ep) != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" || u.Port() == "0" || host == "*" || host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.Contains(host, "%") {
		return false
	}
	ip := net.ParseIP(host)
	return ip == nil || ip.IsGlobalUnicast()
}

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
	cmd, reason := "", "未配置可供外部设备使用的 HTTPS 入口，请联系管理员核实地址和证书"
	if ep := s.agentEndpoint; externalEndpoint(ep) {
		quoted := "'" + strings.ReplaceAll(ep, "'", `'"'"'`) + "'"
		cmd = fmt.Sprintf(`./accts-agent -server %s -name '我的工作站' enroll`, quoted)
		reason = ""
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"code":               code,
		"expiresAt":          store.FormatTime(exp),
		"agentCommand":       cmd,
		"agentCommandReason": reason,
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
		AccountID        string `json:"accountId"`
		DeviceID         string `json:"deviceId"`
		Kind             string `json:"kind"`
		Minutes          int    `json:"minutes"`
		FollowPoolExpiry bool   `json:"followPoolExpiry"`
	}
	if !decodeJSON(w, r, &body, 8192) {
		return
	}
	if !s.tenantMayAssign(w, a) {
		return
	}
	kind := strings.TrimSpace(body.Kind)
	if kind == "" && strings.TrimSpace(body.AccountID) != "" {
		if acc, err := s.store.GetAccount(body.AccountID); err == nil && acc.DispatchMode != "" {
			kind = acc.DispatchMode
		} else {
			kind = store.GrantShare
		}
	}
	term := store.GrantTerm{Minutes: body.Minutes, FollowPoolExpiry: body.FollowPoolExpiry}
	res, err := s.coord.IssueGrantTermWithStatus(r.Context(), body.AccountID, body.DeviceID, kind, a.tenantID, term, a.actor())
	if err != nil {
		if errors.Is(err, store.ErrInvalid) || errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrForbidden) || errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrGenerationConflict) {
			writeStoreErr(w, err)
			return
		}
		writeErr(w, http.StatusBadGateway, oauth.SanitizeError(err))
		return
	}
	if res.DeliveryState == "prep_failed" || res.DeliveryState == "queue_full" {
		s.errors.Record(r.Context(), "error", "grants", res.DeliveryReason, map[string]string{
			"grantId":       res.Grant.ID,
			"deviceId":      body.DeviceID,
			"deliveryState": res.DeliveryState,
		})
	}
	resp := map[string]any{
		"id":               res.Grant.ID,
		"status":           res.Grant.Status,
		"generation":       res.Account.Generation,
		"pushed":           res.Pushed,
		"deliveryState":    res.DeliveryState,
		"endsAt":           store.FormatTime(res.Grant.EndsAt),
		"followPoolExpiry": res.Grant.FollowPoolExpiry,
	}
	if res.DeliveryReason != "" {
		resp["deliveryReason"] = res.DeliveryReason
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleGrantRelease(w http.ResponseWriter, r *http.Request, a authCtx) {
	id := r.PathValue("id")
	var body struct {
		Force          bool   `json:"force"`
		ExpectedStatus string `json:"expectedStatus"`
	}
	if !decodeJSON(w, r, &body, 4096) {
		return
	}
	if a.role == "tenant" {
		if !s.tenantMayAssign(w, a) {
			return
		}
		if body.Force {
			writeErr(w, http.StatusForbidden, "仅平台管理员可强制收回租约")
			return
		}
	}
	status, g, err := s.store.ReleaseGrantExpected(id, a.tenantID, body.Force, strings.TrimSpace(body.ExpectedStatus), a.actor())
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	delivery := hub.SendOffline
	switch status {
	case store.GrantStatusRevoked:
		if g.PreviousStatus == store.GrantStatusStandby {
			delivery = s.hub.SendWithStatus(g.DeviceID, hub.ServerMessage{Type: "grants_updated"})
		} else {
			delivery = s.hub.SendWithStatus(g.DeviceID, hub.ServerMessage{
				Type:      "wipe",
				GrantID:   g.ID,
				AccountID: g.AccountID,
				Reason:    "共享授权已被收回",
			})
		}
	case store.GrantStatusReturning:
		delivery = s.coord.PushCurrentStateToDeviceWithStatus(g.DeviceID)
	case store.ModeLeaseLost:
		delivery = s.hub.SendWithStatus(g.DeviceID, hub.ServerMessage{
			Type:      "wipe",
			GrantID:   g.ID,
			AccountID: g.AccountID,
			Reason:    "独占租约已被强制收回",
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"status":        status,
		"delivered":     delivery == hub.SendQueued,
		"deliveryState": string(delivery),
	})
}

func (s *Server) handleGrantRotate(w http.ResponseWriter, r *http.Request, a authCtx) {
	id := r.PathValue("id")
	var body struct {
		TargetAccountID string `json:"targetAccountId"`
		ExpectedStatus  string `json:"expectedStatus"`
	}
	if !decodeJSON(w, r, &body, 4096) {
		return
	}
	if !s.tenantMayAssign(w, a) {
		return
	}
	newGrant, _, err := s.store.RotateShareGrantExpected(id, body.TargetAccountID, a.tenantID, body.ExpectedStatus, a.actor())
	if store.DenialCode(err) == "grant_status_changed" {
		writeJSON(w, http.StatusConflict, map[string]string{
			"code": "grant_status_changed", "currentStatus": newGrant.Status, "error": cleanErrMsg(err),
		})
		return
	}
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if newGrant.Status == store.GrantStatusStandby {
		s.hub.Send(newGrant.DeviceID, hub.ServerMessage{Type: "grants_updated"})
	} else {
		s.coord.PushReplacement(id, newGrant)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"grantId":   newGrant.ID,
		"accountId": newGrant.AccountID,
		"status":    newGrant.Status,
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
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBytes))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeErr(w, 413, "请求体过大")
		return false
	}
	if err != nil || (len(data) > 0 && json.Unmarshal(data, dst) != nil) {
		writeErr(w, 400, "请求 JSON 格式有误")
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
	if rw, ok := w.(*responseStatus); ok && code >= 500 && rw.msg == "" {
		rw.msg = msg
	}
	writeJSON(w, code, map[string]string{"error": msg})
}

func writeStoreErr(w http.ResponseWriter, err error) {
	status, msg := storeErrorResponse(err)
	if rw, ok := w.(*responseStatus); ok && status >= 500 {
		rw.msg = err.Error()
	}
	var conflict *store.PoolConflict
	if errors.As(err, &conflict) {
		code := conflict.Code
		if code == "pool_impact_changed" {
			code = "pool_impact_conflict"
		}
		writeCodedErr(w, status, code, msg, &conflict.Impact)
		return
	}
	writeCodedErr(w, status, store.DenialCode(err), msg, nil)
}

func writeCodedErr(w http.ResponseWriter, status int, code, msg string, impact *store.PoolImpact) {
	if code == "" {
		writeErr(w, status, msg)
		return
	}
	body := map[string]any{"error": msg, "code": code}
	if impact != nil {
		body["impact"] = impact
	}
	writeJSON(w, status, body)
}

func storeErrorResponse(err error) (int, string) {
	switch {
	case errors.Is(err, scheduler.ErrImportRefresh):
		return http.StatusBadGateway, oauth.SanitizeError(err)
	case errors.Is(err, store.ErrInvalid):
		return http.StatusBadRequest, cleanErrMsg(err)
	case errors.Is(err, store.ErrForbidden):
		return http.StatusForbidden, cleanErrMsg(err)
	case errors.Is(err, store.ErrNotFound):
		return http.StatusNotFound, cleanErrMsg(err)
	case errors.Is(err, store.ErrConflict), errors.Is(err, store.ErrGenerationConflict):
		return http.StatusConflict, cleanErrMsg(err)
	default:
		log.Printf("internal error: %s", oauth.SanitizeError(err))
		return http.StatusInternalServerError, "服务端内部错误"
	}
}

func cleanErrMsg(err error) string {
	s := oauth.SanitizeError(err)
	for _, prefix := range []string{"invalid input: ", "conflict: ", "forbidden: ", "not found: "} {
		if strings.HasPrefix(s, prefix) {
			return strings.TrimPrefix(s, prefix)
		}
	}
	return s
}
