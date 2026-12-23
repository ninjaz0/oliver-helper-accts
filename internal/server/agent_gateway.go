package server

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/ninjaz0/oliver-helper-accts/internal/egress"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// AgentTLSConfig builds the strict TLS 1.3 + RequireAnyClientCert config for the mTLS Agent gateway.
func AgentTLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		ClientAuth: tls.RequireAnyClientCert,
		NextProtos: []string{"http/1.1"},
	}
}

func (s *Server) registerAgentRoutes(mux *http.ServeMux) {
	wrap := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			if r.Header.Get("Origin") != "" {
				writeErr(w, http.StatusForbidden, "Agent 接口不接受浏览器跨域请求")
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("POST /agent/v1/reports", wrap(s.handleReport))
	mux.HandleFunc("POST /agent/v1/login", wrap(s.handleAgentLogin))
	mux.HandleFunc("POST /agent/v1/logout", wrap(s.handleAgentLogout))
	mux.HandleFunc("POST /agent/v1/register", wrap(s.handleAgentRegister))
	mux.HandleFunc("GET /agent/v1/state", wrap(s.handleAgentState))
	mux.HandleFunc("GET /agent/v1/update-policy", wrap(s.handleUpdatePolicy))
	mux.HandleFunc("POST /agent/v1/update-result", wrap(s.handleUpdateResult))
	mux.HandleFunc("POST /agent/v1/exclusive/current", wrap(s.handleAgentExclusive))
	mux.HandleFunc("PUT /agent/v1/exclusive/auto-switch", wrap(s.handleAgentExclusive))
	mux.HandleFunc("POST /agent/v1/exclusive/secret", wrap(s.handleAgentExclusiveSecret))
	mux.HandleFunc("POST /agent/v1/exclusive/refresh", wrap(s.handleAgentExclusiveRefresh))
	mux.HandleFunc("POST /agent/v1/exclusive/login/start", wrap(s.handleLoginStart))
	mux.HandleFunc("POST /agent/v1/exclusive/login/result", wrap(s.handleLoginResult))
	mux.HandleFunc("POST /agent/v1/exclusive/login/tokens", wrap(s.handleLoginTokens))
	mux.HandleFunc("POST /agent/v1/exclusive/login/fetch", wrap(s.handleLoginFetch))
	mux.HandleFunc("POST /agent/v1/exclusive/login/lost", wrap(s.handleLoginLost))
	mux.HandleFunc("POST /agent/v1/exclusive/quota", wrap(s.handleExclusiveQuota))
	mux.HandleFunc("POST /agent/v1/budget-cleanup", wrap(s.handleBudgetCleanup))
	mux.HandleFunc("POST /agent/v1/grants/switch", wrap(s.handleAgentGrantSwitch))
	mux.HandleFunc("POST /agent/v1/lease/return", wrap(s.handleAgentLeaseReturnHTTP))
	mux.HandleFunc("POST /agent/v1/lease/return/upload", wrap(s.handleAgentLeaseReturnHTTP))
	mux.HandleFunc("POST /agent/v1/lease/return/confirm", wrap(s.handleAgentLeaseReturnHTTP))
	mux.HandleFunc("POST /agent/v1/cert/renew", wrap(s.handleAgentCertRenew))
	mux.HandleFunc("GET /agent/v1/stream", wrap(s.handleAgentStream))
	mux.HandleFunc("GET /agent/v2/stream", wrap(s.handleAgentStream))
	mux.HandleFunc("GET /agent/v1/grants", wrap(s.handleAgentState))
	mux.HandleFunc("GET /agent/v1/lease/return/receipt", wrap(s.handleReceipt))
	mux.HandleFunc("POST /agent/v1/stop", wrap(s.handleStop))
	mux.HandleFunc("POST /agent/v1/swap-request", wrap(s.handleAgentSwapRequest))
	// Usage channel: never touches device liveness or lease state.
	mux.HandleFunc("GET /agent/v1/usage/config", wrap(s.handleAgentUsageConfig))
	mux.HandleFunc("POST /agent/v1/usage/batches", wrap(s.handleAgentUsageBatches))
	mux.HandleFunc("POST /agent/v1/usage/status", wrap(s.handleAgentUsageStatus))
	// Exit address observation: only tickets come from here.
	mux.HandleFunc("POST "+egress.SessionPath, wrap(s.handleEgressSession))
	mux.HandleFunc("POST "+egress.EndPath, wrap(s.handleEgressEnd))
}

// AgentHandler serves the dedicated mTLS Agent API & bidirectional WebSocket stream.
func (s *Server) AgentHandler() http.Handler {
	mux := http.NewServeMux()
	s.registerAgentRoutes(mux)
	s.registerEgressRoutes(mux)
	return s.trackRequests(mux.ServeHTTP)
}

func certFingerprint(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(sum[:])
}

func (s *Server) extractCertInfo(r *http.Request) (fingerprint string, certNotAfter time.Time, certExpired bool, ok bool) {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return "", time.Time{}, false, false
	}
	cert := r.TLS.PeerCertificates[0]
	now := s.store.Now()
	if !now.Before(cert.NotAfter) {
		return "", cert.NotAfter, true, false
	}
	if now.Before(cert.NotBefore) || len(cert.Raw) == 0 {
		return "", cert.NotAfter, false, false
	}
	return certFingerprint(cert), cert.NotAfter, false, true
}

func (s *Server) requireCert(w http.ResponseWriter, r *http.Request) (string, time.Time, bool) {
	fp, expires, expired, ok := s.extractCertInfo(r)
	if expired {
		writeErr(w, http.StatusForbidden, "设备证书已过期")
	} else if !ok {
		writeErr(w, http.StatusForbidden, "需要有效的 mTLS 客户端证书")
	}
	return fp, expires, ok
}

func (s *Server) requireDevice(w http.ResponseWriter, r *http.Request) (store.Device, time.Time, bool) {
	return s.requireDeviceWithStatus(w, r, http.StatusUnauthorized)
}

func (s *Server) requireDeviceWithStatus(w http.ResponseWriter, r *http.Request, denied int) (store.Device, time.Time, bool) {
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(auth, "Bearer ") {
		rawTok := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		if rawTok == "" {
			writeErr(w, denied, "缺少设备登录凭证")
			return store.Device{}, time.Time{}, false
		}
		dev, err := s.store.LookupActiveDeviceByTokenHash(store.HashSHA256(rawTok))
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, denied, "设备未登录或已被吊销")
		} else if err != nil {
			writeStoreErr(w, err)
		}
		return dev, time.Time{}, err == nil
	}

	fp, expires, ok := s.requireCert(w, r)
	if !ok {
		return store.Device{}, expires, false
	}
	dev, err := s.store.LookupActiveDeviceByCert(fp)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, denied, "设备未注册或已被吊销")
	} else if err != nil {
		// Agents interpret 401 as positive proof of revocation.
		writeStoreErr(w, err)
	}
	return dev, expires, err == nil
}

func (s *Server) handleAgentLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Username string        `json:"username"`
		Password string        `json:"password"`
		Name     string        `json:"name"`
		OS       string        `json:"os"`
		Arch     string        `json:"arch"`
		Hostname string        `json:"hostname"`
		AppInfo  store.AppInfo `json:"appInfo"`
	}
	if !decodeJSON(w, r, &body, 32768) {
		return
	}
	if r.Header.Get("X-Accts-Protocol") == "2" && s.refuseOutdated(w, r, "", "") {
		return
	}
	src := s.loginSource(r)
	if !s.admitLogin(w, body.Username, src, false, true) {
		return
	}
	dev, tenantName, token, err := s.store.LoginDevice(body.Username, body.Password, body.Name, body.OS, body.Arch, body.Hostname, body.AppInfo)
	if err != nil {
		if errors.Is(err, store.ErrForbidden) {
			_ = s.store.RecordAuth(body.Username, "desktop", false, src, body.Name)
		}
		writeStoreErr(w, err)
		return
	}
	if err := s.store.LoginSucceeded(body.Username, src); err != nil {
		writeStoreErr(w, err)
		return
	}
	_ = s.store.RecordAuth(body.Username, "desktop", true, src, dev.Name)
	// V2 pool users choose later. Exclusive devices receive only the server-selected share.
	if r.Header.Get("X-Accts-Protocol") == "2" {
		if err := s.store.UseProtocolV2(dev.ID); err != nil {
			writeStoreErr(w, err)
			return
		}
	}
	if r.Header.Get("X-Accts-Protocol") != "2" || s.isExclusiveDevice(dev) {
		actx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		s.autoGrantDevice(actx, dev.ID)
		cancel()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"deviceId":   dev.ID,
		"tenantId":   dev.TenantID,
		"tenantName": tenantName,
		"username":   strings.ToLower(strings.TrimSpace(body.Username)),
		"name":       dev.Name,
		"token":      token,
	})
}

func (s *Server) handleAgentLogout(w http.ResponseWriter, r *http.Request) {
	dev, _, ok := s.requireDevice(w, r)
	if !ok {
		return
	}
	if err := s.store.LogoutDevice(dev.ID); err != nil {
		writeStoreErr(w, err)
		return
	}
	s.endEgressDevice(dev.ID)
	s.hub.DisconnectWithCode(dev.ID, hub.CloseCodeDeviceRevoked, "device logged out", nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAgentCertRenew(w http.ResponseWriter, r *http.Request) {
	dev, _, ok := s.requireDevice(w, r)
	if !ok {
		return
	}
	var body struct {
		NewCertPEM string `json:"newCertPem"`
	}
	if !decodeJSON(w, r, &body, 32768) {
		return
	}
	block, rest := pem.Decode([]byte(strings.TrimSpace(body.NewCertPEM)))
	if block == nil || block.Type != "CERTIFICATE" || len(rest) != 0 {
		writeErr(w, http.StatusBadRequest, "请提供单个有效的 PEM 证书")
		return
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	now := s.store.Now()
	if err != nil || now.Before(cert.NotBefore) || !now.Before(cert.NotAfter) || cert.IsCA ||
		!slices.Contains(cert.ExtKeyUsage, x509.ExtKeyUsageClientAuth) ||
		(cert.KeyUsage != 0 && cert.KeyUsage&x509.KeyUsageDigitalSignature == 0) {
		writeErr(w, http.StatusBadRequest, "新设备证书无效、已过期或未指定客户端认证用途")
		return
	}
	newFP := certFingerprint(cert)
	defer s.lockDevice(dev.ID)()
	s.streamMu.Lock()
	err = s.store.RenewDeviceCert(dev.ID, dev.CertFingerprint, newFP)
	if err == nil {
		s.hub.DisconnectWithCode(dev.ID, hub.CloseCodeReplaced, "certificate renewed", nil)
	}
	s.streamMu.Unlock()
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	s.recordCertValidity(dev.ID, cert)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "fingerprint": newFP})
}

// Registration/renewal has already committed. A concurrent pin change
// must not be overwritten or turn success into a retry of a consumed code.
func (s *Server) recordCertValidity(id string, cert *x509.Certificate) {
	if err := s.store.RecordDeviceCertValidity(id, certFingerprint(cert), cert.NotBefore.Unix(), cert.NotAfter.Unix()); err != nil {
		s.errors.Record(context.Background(), "error", "agent", "设备证书有效期未写入", map[string]string{"deviceId": id})
	}
}

func (s *Server) handleAgentRegister(w http.ResponseWriter, r *http.Request) {
	fp, _, ok := s.requireCert(w, r)
	if !ok {
		return
	}
	var body struct {
		Code     string        `json:"code"`
		Name     string        `json:"name"`
		OS       string        `json:"os"`
		Arch     string        `json:"arch"`
		Hostname string        `json:"hostname"`
		AppInfo  store.AppInfo `json:"appInfo"`
	}
	if !decodeJSON(w, r, &body, 32768) {
		return
	}
	dev, tenantName, err := s.store.RegisterDevice(body.Code, body.Name, body.OS, body.Arch, body.Hostname, body.AppInfo, fp)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	s.recordCertValidity(dev.ID, r.TLS.PeerCertificates[0])
	if r.Header.Get("X-Accts-Protocol") == "2" {
		if err := s.store.UseProtocolV2(dev.ID); err != nil {
			writeStoreErr(w, err)
			return
		}
	}
	if s.isExclusiveDevice(dev) {
		s.autoGrantDevice(r.Context(), dev.ID)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"deviceId":   dev.ID,
		"tenantId":   dev.TenantID,
		"tenantName": tenantName,
	})
}

func (s *Server) handleAgentState(w http.ResponseWriter, r *http.Request) {
	dev, _, ok := s.requireDevice(w, r)
	if !ok {
		return
	}
	// Before anything is read: what a card needs depends on the client.
	if err := s.store.SetDeviceFeatures(dev.TenantID, dev.ID, clientLoginSupported(r)); err != nil {
		writeStoreErr(w, err)
		return
	}
	// Taken before the grants are read. A device compares it with the time of
	// a stream decision to tell which of the two knows the newer term.
	serverTime := s.store.Now().UTC().Truncate(time.Millisecond).Format(time.RFC3339Nano)
	g, valid, err := s.store.CheckActiveGrantValid(dev.ID)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	grants, err := s.store.ListOpenGrantsForDevice(dev.ID)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	resp := map[string]any{
		"deviceId": dev.ID,
		"tenantId": dev.TenantID,
		"name":     dev.Name,
		"grant":    nil,
		"grants":   grants,
	}
	s.addAgentSwapState(resp, dev)
	s.sawClient(r, dev.ID)
	resp["clientUpdate"], _ = s.policyFor(dev.TenantID, clientBuild(r), clientPlatform(r))
	// Clients time expiry and quota resets against the server clock.
	resp["serverTime"] = serverTime
	state, err := s.store.ExclusiveState(dev.TenantID, dev.ID)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if state.UserKind == store.UserKindExclusive {
		resp["userKind"] = state.UserKind
		resp["exclusiveAutoSwitch"] = state.ExclusiveAutoSwitch
		resp["exclusiveCurrentId"] = state.ExclusiveCurrentID
		resp["exclusiveAllExhausted"] = state.ExclusiveAllExhausted
		resp["exclusiveAccounts"] = state.ExclusiveAccounts
		resp["exclusiveClientLogin"] = state.ExclusiveClientLogin
		if wanted := s.coord.WantedQuotas(state); len(wanted) > 0 {
			resp["exclusiveQuotaWanted"] = wanted
		}
	}
	if err := s.addAgentBudgets(resp, dev); err != nil {
		writeStoreErr(w, err)
		return
	}
	if g != nil && (valid || g.Kind == store.GrantLease) {
		if !valid {
			g.Status = store.GrantStatusReturning
		}
		acc, err := s.store.DeliveryAccount(g.AccountID, g.TenantID, dev.ID)
		// A deletion can commit between reading the grants and looking up
		// the account. Do not turn that race into a device-wide 404.
		if errors.Is(err, store.ErrNotFound) {
			current, listErr := s.store.ListOpenGrantsForDevice(dev.ID)
			if listErr != nil {
				writeStoreErr(w, listErr)
				return
			}
			resp["grants"] = current
		} else if err != nil && !(store.IsExclusiveID(g.AccountID) && errors.Is(err, store.ErrConflict)) {
			writeStoreErr(w, err)
			return
		}
		if err == nil {
			resp["grant"] = map[string]any{
				"id":               g.ID,
				"accountId":        g.AccountID,
				"label":            store.TenantAccountName(acc.Email),
				"email":            acc.Email,
				"chatgptAccountId": acc.ChatGPTAccountID,
				"chatgptUserId":    acc.ChatGPTUserID,
				"planType":         acc.PlanType,
				"kind":             g.Kind,
				"rental":           g.Rental,
				"status":           g.Status,
				"generation":       acc.Generation,
				"startsAt":         store.FormatTime(g.StartsAt),
				"endsAt":           store.FormatTime(g.EndsAt),
			}
		}
	}
	if err := s.store.RecordClientPresence(dev.ID, r.Header.Get("X-ACCTS-Local-State")); err != nil {
		// A display-only write cannot invalidate an authenticated grant read.
		log.Printf("记录客户端在线状态失败: %s", oauth.SanitizeError(err))
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAgentGrantSwitch(w http.ResponseWriter, r *http.Request) {
	dev, _, ok := s.requireDevice(w, r)
	if !ok {
		return
	}
	var body struct {
		GrantID *string `json:"grantId"`
		Reason  string  `json:"reason"`
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil || body.GrantID == nil {
		writeErr(w, http.StatusBadRequest, "必须提供 grantId 字段")
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeErr(w, http.StatusBadRequest, "请求体包含多余数据")
		return
	}
	defer s.lockDevice(dev.ID)()
	if !validReason(body.Reason) || body.Reason == "stop" && *body.GrantID != "" {
		writeStoreErr(w, store.ErrInvalid)
		return
	}
	if d, err := s.store.DispatchState(dev.ID); err != nil || *body.GrantID != "" && (d.Protocol >= 2 || !d.Enabled) {
		writeStoreErr(w, store.ErrForbidden)
		return
	}
	activated, _, err := s.store.SwitchActiveGrant(dev.ID, *body.GrantID, body.Reason)
	if err == nil && body.Reason == "stop" {
		s.hub.Stop(dev.ID)
	} else if err == nil && activated == nil {
		s.hub.Retire(dev.ID, s.hub.Current(dev.ID))
	}
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	activeID := ""
	pushed := false
	if activated != nil {
		activeID = activated.ID
		pushed = s.coord.PushCurrentStateToDevice(dev.ID)
	}
	grants, err := s.store.ListOpenGrantsForDevice(dev.ID)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"activeGrantId": activeID,
		"pushed":        pushed,
		"grants":        grants,
	})
}

// Both transports pass identity from the JWTs, never from the device's
// chatgptUserId field. The store also checks for contradictory token claims.
func agentBundle(msg hub.AgentMessage) (vault.TokenBundle, oauth.UserInfo, int64) {
	b := vault.TokenBundle{
		AuthMode: "chatgpt", AccessToken: msg.AccessToken, RefreshToken: msg.RefreshToken,
		IDToken: msg.IDToken, ChatGPTAccountID: msg.ChatGPTAccountID,
	}
	return b, oauth.ExtractUserInfo(b.IDToken, b.AccessToken), parseAgentATExp(msg.ATExpiresAt, b.AccessToken)
}

func (s *Server) stageReturn(dev store.Device, msg hub.AgentMessage) (int64, error) {
	b, ui, exp := agentBundle(msg)
	return s.store.StageLeaseReturnUpload(msg.GrantID, msg.AccountID, dev.ID, msg.Generation, b, ui.ChatGPTAccountID, ui.ChatGPTUserID, exp, msg.Reason)
}

func hasBundle(msg hub.AgentMessage) bool {
	return msg.RefreshToken != "" || msg.AccessToken != "" || msg.IDToken != ""
}

func (s *Server) handleAgentLeaseReturnHTTP(w http.ResponseWriter, r *http.Request) {
	dev, _, ok := s.requireDevice(w, r)
	if !ok {
		return
	}
	var body struct {
		hub.AgentMessage
		Wiped *bool `json:"wiped"` // distinguish an explicit failure from a legacy request
	}
	if !decodeJSON(w, r, &body, 256*1024) {
		return
	}
	msg := body.AgentMessage
	if !validReason(msg.Reason) {
		writeStoreErr(w, store.ErrInvalid)
		return
	}
	defer s.lockDevice(dev.ID)()
	if msg.Reason == "stop" {
		defer s.syncStop(dev.ID)
	}
	if msg.GrantID == "" || msg.AccountID == "" {
		writeErr(w, http.StatusBadRequest, "必须提供 grantId 和 accountId")
		return
	}
	g, err := s.store.GetActiveGrantForDevice(dev.ID)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	current := g != nil && g.ID == msg.GrantID && g.AccountID == msg.AccountID
	if !current {
		// A closed lease can finish cleanup on its original device, even if
		// that device already holds a different grant. Never touch the latter.
		closed, err := s.store.IsGrantClosedForDevice(msg.GrantID, msg.AccountID, dev.ID)
		if err != nil {
			writeStoreErr(w, err)
			return
		}
		receipt, err := s.store.LeaseReturnReceipt(dev.ID, msg.GrantID, 0)
		if err != nil {
			writeStoreErr(w, err)
			return
		}
		if closed && r.URL.Path == "/agent/v1/lease/return/confirm" && body.Wiped != nil && *body.Wiped &&
			receipt.Status == "returned" && msg.Generation == receipt.FinalGeneration {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": "returned"})
			return
		}
		if !closed || !receipt.Late || r.URL.Path == "/agent/v1/lease/return" {
			writeErr(w, http.StatusConflict, "请求与设备当前授权不匹配")
			return
		}
	}
	status := "returned"
	switch {
	case r.URL.Path == "/agent/v1/lease/return/upload":
		gen, err := s.stageReturn(dev, msg)
		if err != nil {
			writeStoreErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "generation": gen})
		return
	case current && g.Kind == store.GrantShare:
		if msg.Reason == "stop" {
			_, _, err = s.store.SwitchActiveGrant(dev.ID, "", "stop")
		} else {
			_, _, err = s.store.ReleaseGrant(g.ID, dev.TenantID, false, store.DeviceOwner(dev.ID))
		}
		if r.URL.Path == "/agent/v1/lease/return" {
			status = store.GrantStatusRevoked
		}
	case r.URL.Path == "/agent/v1/lease/return/confirm":
		err = s.store.ConfirmLeaseReturnWipe(msg.GrantID, msg.AccountID, dev.ID, msg.Generation, body.Wiped != nil && *body.Wiped, msg.Reason)
	case body.Wiped != nil && !*body.Wiped:
		err = store.ErrConflict
	default:
		var bundle *vault.TokenBundle
		var exp int64
		if hasBundle(msg) {
			b, _, atExp := agentBundle(msg)
			bundle, exp = &b, atExp
		}
		err = s.store.CompleteLeaseReturn(g.ID, g.AccountID, dev.ID, msg.Generation, bundle, exp, msg.Reason)
	}
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": status})
	if current && msg.Reason != "stop" {
		if g.Kind == store.GrantLease {
			s.afterLeaseReturn(dev.ID, g.ID, g.AccountID)
		} else {
			s.hub.Retire(dev.ID, s.hub.Current(dev.ID))
		}
	}
}

func (s *Server) handleAgentStream(w http.ResponseWriter, r *http.Request) {
	dev, certNotAfter, ok := s.requireDevice(w, r)
	if !ok {
		return
	}
	// The command line agent is meant as well. It ends, and is updated by hand.
	s.sawClient(r, dev.ID)
	if s.refuseOutdated(w, r, dev.TenantID, dev.ID) {
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(2 << 20)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	protocol := 1
	if r.URL.Path == "/agent/v2/stream" {
		protocol = 2
	}
	sendCh := make(chan hub.ServerMessage, 32)
	closeCh := make(chan hub.CloseDirective, 1)
	connID, err := s.registerStream(dev, protocol, sendCh, closeCh, cancel)
	if err != nil {
		_ = conn.Close(websocket.StatusTryAgainLater, "device unavailable")
		return
	}
	defer s.hub.Unregister(dev.ID, connID)
	writeDone := make(chan struct{})
	go func() {
		defer s.errors.RecoverGo("agent_gateway")
		defer close(writeDone)
		defer cancel()
		s.writeAgentStream(ctx, conn, dev, connID, certNotAfter, sendCh, closeCh)
	}()
	if protocol == 1 && !s.autoGrantDevice(ctx, dev.ID) {
		s.coord.PushCurrentStateToDevice(dev.ID)
	}
	stream := agentStream{id: connID, protocol: protocol}
	defer func() {
		cancel()
		<-writeDone
	}()
	for {
		var msg hub.AgentMessage
		if err := wsjson.Read(ctx, conn, &msg); err != nil {
			return
		}
		if !certNotAfter.IsZero() && !s.store.Now().Before(certNotAfter) {
			return
		}
		reply, ok := s.processFrame(ctx, dev, &stream, msg)
		if !ok {
			return
		}
		if reply != nil {
			// Acknowledgements are bound to the requesting connection. Apply
			// backpressure instead of dropping them when its queue is full.
			select {
			case sendCh <- *reply:
			case <-ctx.Done():
				return
			}
		}
	}
}

func writeAgentFrame(ctx context.Context, conn *websocket.Conn, msg hub.ServerMessage, timeout time.Duration) error {
	wctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if msg.Decision != "" {
		verifyBy := ""
		if msg.VerifyBy != nil {
			verifyBy = *msg.VerifyBy
		}
		return wsjson.Write(wctx, conn, map[string]any{
			"type": msg.Type, "reqId": msg.ReqID, "decision": msg.Decision, "deviceId": msg.DeviceID, "tenantId": msg.TenantID,
			"grantId": msg.GrantID, "accountId": msg.AccountID, "mode": msg.Mode, "deviceSeq": msg.DeviceSeq, "generation": msg.Generation,
			"serverTime": msg.ServerTime, "endsAt": msg.EndsAt, "verifyBy": verifyBy, "connId": msg.ConnID, "graceSeconds": msg.GraceSeconds,
		})
	}
	if msg.Type == "upload_ack" || msg.Type == "return_uploaded" || msg.Type == "return_confirmed" {
		// ServerMessage omits false/zero values. ACKs must explicitly convey
		// failure and echo the request identifiers even on malformed uploads.
		return wsjson.Write(wctx, conn, map[string]any{
			"type": msg.Type, "reqId": msg.ReqID, "ok": msg.OK, "grantId": msg.GrantID, "accountId": msg.AccountID,
			"generation": msg.Generation, "error": msg.Error,
		})
	}
	return wsjson.Write(wctx, conn, msg)
}

func (s *Server) writeAgentStream(ctx context.Context, conn *websocket.Conn, dev store.Device, connID uint64, certNotAfter time.Time, sendCh <-chan hub.ServerMessage, closeCh <-chan hub.CloseDirective) {
	welcome := hub.ServerMessage{Type: "welcome", ServerTime: store.FormatTime(s.store.Now().Unix()), DeviceID: dev.ID, TenantID: dev.TenantID}
	if writeAgentFrame(ctx, conn, welcome, 10*time.Second) != nil {
		return
	}
	pingTicker := time.NewTicker(25 * time.Second)
	defer pingTicker.Stop()
	closeStream := func(dir hub.CloseDirective) {
		if dir.FinalMsg != nil {
			_ = writeAgentFrame(ctx, conn, *dir.FinalMsg, 2*time.Second)
		}
		_ = conn.Close(dir.Code, dir.Reason)
	}
	for {
		// Prioritize a pending directive over any queued credential frames.
		select {
		case dir := <-closeCh:
			closeStream(dir)
			return
		default:
		}
		select {
		case <-ctx.Done():
			return
		case dir := <-closeCh:
			closeStream(dir)
			return
		case msg := <-sendCh:
			session := s.hub.Current(dev.ID)
			if session.ID != connID || session.Stopped && msg.Decision == "active" {
				continue
			}
			if msg.Decision == "active" && msg.Mode == store.GrantLease {
				if closed, err := s.store.SessionNeedsCleanup(dev.ID, msg.GrantID); err != nil || closed {
					continue
				}
			}
			if msg.Decision == "active" && msg.Mode == store.GrantShare {
				until, err := s.store.BudgetConfirmation(dev.ID, msg.GrantID, msg.DeviceSeq, msg.Type == "heartbeat_ack")
				if err != nil {
					continue
				}
				if until > 0 {
					// Either may be the earlier one, and the term may end first.
					limit := func(at string) string {
						if e, err := time.Parse(time.RFC3339, at); err != nil || e.Unix() > until {
							return store.FormatTime(until)
						}
						return at
					}
					verifyBy := ""
					if msg.VerifyBy != nil {
						verifyBy = *msg.VerifyBy
					}
					verifyBy = limit(verifyBy)
					msg.EndsAt, msg.VerifyBy = limit(msg.EndsAt), &verifyBy
				}
			}
			if msg.Type == "token_push" || msg.Type == "grant_state" {
				if !certNotAfter.IsZero() && !s.store.Now().Before(certNotAfter) {
					_ = conn.Close(hub.CloseCodeCertExpired, "certificate expired")
					return
				}
				if !session.Activated || session.Protocol == 2 && (session.GrantID != msg.GrantID || session.Seq != msg.DeviceSeq) {
					continue
				}
				seq, ends, err := s.store.CheckDelivery(dev.ID, msg.GrantID, msg.DeviceSeq, msg.Generation, msg.Type == "grant_state", session.Protocol == 1)
				if err != nil || s.hub.Current(dev.ID) != session {
					continue
				}
				msg.DeviceSeq, msg.EndsAt = seq, store.FormatTime(ends)
			}
			if err := writeAgentFrame(ctx, conn, msg, 10*time.Second); err != nil {
				if ctx.Err() == nil {
					s.errors.Record(ctx, "error", "hub", "设备消息推送失败", map[string]string{"deviceId": dev.ID, "tenantId": dev.TenantID})
				}
				return
			}
		case <-pingTicker.C:
			now := s.store.Now()
			if !certNotAfter.IsZero() && !now.Before(certNotAfter) {
				_ = conn.Close(hub.CloseCodeCertExpired, "certificate expired")
				return
			}
			var current store.Device
			var err error
			if dev.TokenHash != "" {
				current, err = s.store.LookupActiveDeviceByTokenHash(dev.TokenHash)
			} else {
				current, err = s.store.LookupActiveDeviceByCert(dev.CertFingerprint)
			}
			if errors.Is(err, store.ErrNotFound) || (err == nil && current.ID != dev.ID) {
				_ = conn.Close(hub.CloseCodeDeviceRevoked, "device revoked")
				return
			}
			if err != nil {
				s.errors.Record(ctx, "error", "agent_gateway", err.Error(), map[string]string{"deviceId": dev.ID})
				log.Printf("agent %s certificate lookup: %s", dev.ID, oauth.SanitizeError(err))
			}
			if writeAgentFrame(ctx, conn, hub.ServerMessage{Type: "ping", ServerTime: store.FormatTime(now.Unix())}, 5*time.Second) != nil {
				return
			}
		}
	}
}

func (s *Server) handleAgentMessage(ctx context.Context, dev store.Device, msg hub.AgentMessage) *hub.ServerMessage {
	switch msg.Type {
	case "heartbeat":
		if _, err := s.store.CheckContact(dev.ID, store.Contact{Type: "legacy_heartbeat", GrantID: msg.GrantID, AccountID: msg.AccountID, Mode: msg.Mode, Generation: msg.Generation, AppInfo: msg.AppInfo}); err != nil {
			return nil
		}
		active, valid, err := s.store.CheckActiveGrantValid(dev.ID)
		if err != nil {
			return nil
		}
		if msg.GrantID != "" && (active == nil || active.ID != msg.GrantID) {
			s.hub.Send(dev.ID, hub.ServerMessage{Type: "wipe", GrantID: msg.GrantID, Reason: "授权已失效，清除本地托管凭据"})
		}
		if active != nil && active.Status != store.GrantStatusReturning && !valid {
			if err := s.coord.ExpireGrants(); err != nil {
				s.errors.Record(ctx, "error", "agent_gateway", err.Error(), map[string]string{"deviceId": dev.ID})
				log.Printf("agent expiry: %s", oauth.SanitizeError(err))
			} else {
				s.reconcileManagedTenants()
				active, valid, err = s.store.CheckActiveGrantValid(dev.ID)
				if err != nil {
					return nil
				}
			}
		}
		ack := &hub.ServerMessage{
			Type:       "heartbeat_ack",
			ServerTime: store.FormatTime(s.store.Now().Unix()),
		}
		if active == nil {
			return ack
		}
		ack.GrantID = active.ID
		ack.AccountID = active.AccountID
		ack.Mode = active.Kind
		ack.Status = active.Status
		ack.DeviceSeq = active.DeviceSeq
		if active.Status == store.GrantStatusReturning {
			s.coord.PushCurrentStateToDevice(dev.ID)
			return ack
		}
		if !valid {
			ack.GrantID = ""
			ack.AccountID = ""
			ack.Mode = ""
			ack.Status = ""
			ack.DeviceSeq = 0
			return ack
		}
		if acc, err := s.store.DeliveryAccount(active.AccountID, active.TenantID, dev.ID); err == nil {
			ack.Generation = acc.Generation
			if active.Kind == store.GrantShare && (msg.GrantID != active.ID || msg.Generation < acc.Generation) {
				s.coord.PushCurrentStateToDevice(dev.ID)
			}
		}
		return ack
	case "ack":
		if msg.OK && msg.GrantID != "" && msg.Generation > 0 {
			_ = s.store.RecordGrantAck(msg.GrantID, dev.ID, msg.Generation)
		} else if !msg.OK && msg.Error != "" {
			s.errors.Record(ctx, "error", "agent_gateway", msg.Error, map[string]string{"deviceId": dev.ID})
			log.Printf("agent %s ack error: %s", dev.ID, oauth.SanitizeText(msg.Error))
		}
	case "pull_request":
		if err := s.coord.PullRefreshModeA(ctx, dev.ID); err != nil {
			s.errors.Record(ctx, "error", "agent_gateway", err.Error(), map[string]string{"deviceId": dev.ID})
			log.Printf("agent %s pull failed: %s", dev.ID, oauth.SanitizeError(err))
		}
	case "rt_upload", "sync_upload", "return_upload":
		reply := &hub.ServerMessage{Type: "upload_ack", GrantID: msg.GrantID, AccountID: msg.AccountID, Generation: msg.Generation}
		var err error
		if msg.Type != "return_upload" {
			b, ui, exp := agentBundle(msg)
			_, err = s.store.AcceptLeaseTokenUpload(msg.GrantID, msg.AccountID, dev.ID, msg.Generation, b, ui.ChatGPTAccountID, ui.ChatGPTUserID, exp, msg.Reason)
		} else {
			reply.Type = "return_uploaded"
			var gen int64
			gen, err = s.stageReturn(dev, msg)
			if err == nil {
				reply.Generation = gen
			}
		}
		reply.ReqID = msg.ReqID
		reply.OK = err == nil
		if msg.Reason == "stop" {
			s.syncStop(dev.ID)
		}
		if err != nil {
			_, reply.Error = storeErrorResponse(err)
		}
		return reply
	case "return_ack":
		reply := s.confirmReturn(dev, msg)
		if msg.ReqID != "" {
			return reply
		}
	case "wipe_ack":
		if msg.Wiped {
			log.Printf("agent %s wiped grant (restoredBackup=%t)", dev.ID, msg.RestoredBackup)
		} else {
			log.Printf("warning: agent %s did not confirm wipe (restoredBackup=%t)", dev.ID, msg.RestoredBackup)
			s.errors.Record(context.Background(), "warn", "agent", "设备未确认清理成功", map[string]string{"deviceId": dev.ID})
		}
	}
	return nil
}

func parseAgentATExp(raw, accessToken string) int64 {
	if exp := oauth.ExtractAccessTokenExp(accessToken, 0, time.Now()); exp > 0 {
		return exp
	}
	t, _ := time.Parse(time.RFC3339, raw)
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}
