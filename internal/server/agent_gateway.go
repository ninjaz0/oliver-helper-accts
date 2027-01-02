package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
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
	// Reject unversioned clients before reading credentials or looking up a
	// possibly revoked device. Cleanup and update discovery remain available.
	current := func(h http.HandlerFunc) http.HandlerFunc {
		return wrap(func(w http.ResponseWriter, r *http.Request) {
			if !s.refuseOutdated(w, r, "", "") {
				h(w, r)
			}
		})
	}
	mux.HandleFunc("POST /agent/v1/reports", wrap(s.handleReport))
	mux.HandleFunc("POST /agent/v1/login", current(s.handleAgentLogin))
	mux.HandleFunc("POST /agent/v1/logout", wrap(s.handleAgentLogout))
	s.registerClientShopRoutes(mux, current)
	mux.HandleFunc("GET /agent/v1/announcements", current(s.handleDeviceAnnouncements))
	mux.HandleFunc("POST /agent/v1/announcements/read", current(s.handleDeviceAnnouncements))
	mux.HandleFunc("GET /agent/v1/state", wrap(s.handleAgentState))
	mux.HandleFunc("GET /agent/v1/update-policy", wrap(s.handleUpdatePolicy))
	mux.HandleFunc("POST /agent/v1/update-result", wrap(s.handleUpdateResult))
	mux.HandleFunc("POST /agent/v1/exclusive/current", wrap(s.handleAgentExclusive))
	mux.HandleFunc("PUT /agent/v1/exclusive/auto-switch", wrap(s.handleAgentExclusive))
	mux.HandleFunc("POST /agent/v1/exclusive/secret", wrap(s.handleAgentExclusiveSecret))
	mux.HandleFunc("POST /agent/v1/ip/continue", wrap(s.handleAgentIPContinue))
	mux.HandleFunc("POST /agent/v1/exclusive/refresh", wrap(s.handleAgentExclusiveRefresh))
	mux.HandleFunc("POST /agent/v1/exclusive/login/start", wrap(s.handleLoginStart))
	mux.HandleFunc("POST /agent/v1/exclusive/login/close", wrap(s.handleLoginClose))
	mux.HandleFunc("POST /agent/v1/exclusive/login/result", wrap(s.handleLoginResult))
	mux.HandleFunc("POST /agent/v1/exclusive/login/tokens", wrap(s.handleLoginTokens))
	mux.HandleFunc("POST /agent/v1/exclusive/login/fetch", wrap(s.handleLoginFetch))
	mux.HandleFunc("POST /agent/v1/exclusive/login/lost", wrap(s.handleLoginLost))
	mux.HandleFunc("POST /agent/v1/exclusive/quota", wrap(s.handleExclusiveQuota))
	mux.HandleFunc("POST /agent/v1/budget-cleanup", wrap(s.handleBudgetCleanup))
	mux.HandleFunc("POST /agent/v1/grants/switch", wrap(s.handleAgentGrantSwitch))
	mux.HandleFunc("POST /agent/v1/lease/return/upload", wrap(s.handleAgentLeaseReturnHTTP))
	mux.HandleFunc("POST /agent/v1/lease/return/confirm", wrap(s.handleAgentLeaseReturnHTTP))
	mux.HandleFunc("GET /agent/v2/stream", current(s.handleAgentStream))
	mux.HandleFunc("GET /agent/v1/lease/return/receipt", wrap(s.handleReceipt))
	mux.HandleFunc("POST /agent/v1/stop", wrap(s.handleStop))
	mux.HandleFunc("POST /agent/v1/swap-request", wrap(s.handleAgentSwapRequest))
	// Usage channel: never touches device liveness or lease state.
	mux.HandleFunc("GET /agent/v1/usage/config", wrap(s.handleAgentUsageConfig))
	mux.HandleFunc("POST /agent/v1/usage/batches", wrap(s.handleAgentUsageBatches))
	mux.HandleFunc("POST /agent/v1/usage/status", wrap(s.handleAgentUsageStatus))
	// Exit address observation: only tickets come from here. A client that waits
	// for a required update goes on reporting, only unversioned ones are refused.
	mux.HandleFunc("POST "+egress.SessionPath, current(s.handleEgressSession))
	mux.HandleFunc("POST "+egress.EndPath, wrap(s.handleEgressEnd))
}

func (s *Server) requireDevice(w http.ResponseWriter, r *http.Request) (store.Device, bool) {
	return s.requireDeviceWithStatus(w, r, http.StatusUnauthorized)
}

// Agents interpret 401 as positive proof of revocation, so nothing else may
// answer with it. Since 0.7.0 they compare the whole answer, so its words and
// headers stay as they are.
func (s *Server) requireDeviceWithStatus(w http.ResponseWriter, r *http.Request, denied int) (store.Device, bool) {
	token, ok := strings.CutPrefix(strings.TrimSpace(r.Header.Get("Authorization")), "Bearer ")
	if token = strings.TrimSpace(token); !ok || token == "" {
		writeErr(w, denied, "缺少设备登录凭证")
		return store.Device{}, false
	}
	dev, err := s.store.LookupActiveDeviceByTokenHash(store.HashSHA256(token))
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, denied, "设备未登录或已被吊销")
	} else if err != nil {
		writeStoreErr(w, err)
	}
	return dev, err == nil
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
		// A solved puzzle, when asked for.
		Challenge string `json:"challenge"`
		Answer    string `json:"answer"`
	}
	if !decodeJSON(w, r, &body, 32768) {
		return
	}
	src := s.loginSource(r)
	solved := body.Challenge != "" && s.puzzles.solved(body.Challenge, body.Answer)
	if !s.admitLogin(w, body.Username, src, solved, true) {
		return
	}
	dev, tenantName, token, version, err := s.store.LoginDeviceVersion(body.Username, body.Password, body.Name, body.OS, body.Arch, body.Hostname, body.AppInfo)
	if err != nil {
		if errors.Is(err, store.ErrForbidden) {
			_ = s.store.RecordAuth(body.Username, "desktop", false, src, body.Name)
		}
		writeStoreErr(w, err)
		return
	}
	// The attempts of an administrator on the website are counted on their own.
	admin, err := s.store.IsAdmin(dev.TenantID)
	if err == nil {
		err = s.store.LoginSucceeded(body.Username, src, !admin)
	}
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	_ = s.store.RecordAuth(body.Username, "desktop", true, src, dev.Name)
	// Pool users choose later. Exclusive devices receive only the server-selected share.
	if s.isExclusiveDevice(dev) {
		actx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		s.autoGrantDevice(actx, dev.ID)
		cancel()
	}
	s.answerComputerLogin(w, body.Username, store.ComputerLogin{Device: dev, TenantName: tenantName, Token: token, KeyVersion: version})
}

func (s *Server) answerComputerLogin(w http.ResponseWriter, username string, v store.ComputerLogin) {
	writeJSON(w, http.StatusOK, map[string]any{
		"deviceId":   v.Device.ID,
		"tenantId":   v.Device.TenantID,
		"tenantName": v.TenantName,
		"username":   strings.ToLower(strings.TrimSpace(username)),
		"name":       v.Device.Name,
		"token":      v.Token,
		// The password was entered just now, which also counts for the shop.
		"proof": s.proofs.issue(v.Device.ID, v.Device.TokenHash, v.KeyVersion, s.store.Now()),
	})
}

func (s *Server) handleAgentLogout(w http.ResponseWriter, r *http.Request) {
	dev, ok := s.requireDevice(w, r)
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

func (s *Server) handleAgentState(w http.ResponseWriter, r *http.Request) {
	dev, ok := s.requireDevice(w, r)
	if !ok {
		return
	}
	// Before anything is read: what a card needs depends on the client.
	if err := s.store.SetDeviceFeatures(dev.TenantID, dev.ID, clientLoginSupported(r)); err != nil {
		writeStoreErr(w, err)
		return
	}
	g, valid, err := s.store.CheckActiveGrantValid(dev.ID)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	grants, at, err := s.store.OpenGrantsSnapshot(dev.ID)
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
	v := s.bannersFor(dev.TenantID)
	if v.HasAnnouncements {
		resp["hasAnnouncements"] = true
		resp["announcementsVersion"] = v.AnnouncementsVersion
	}
	if v.MoreAnnouncements > 0 {
		resp["moreAnnouncements"] = v.MoreAnnouncements
	}
	if len(v.Banners) > 0 {
		resp["banners"] = v.Banners
		if v.OpenAIStatus != nil {
			resp["openaiStatus"] = v.OpenAIStatus
		}
	}
	s.addAgentSwapState(resp, dev)
	s.sawClient(r, dev.ID)
	resp["clientUpdate"], _ = s.policyFor(dev.TenantID, clientBuild(r), clientPlatform(r))
	// Clients time expiry and quota resets against the server clock.
	resp["serverTime"] = at.UTC().Format(streamTime)
	if offers, err := s.store.OffersShop(deviceBuyer(dev)); err != nil {
		writeStoreErr(w, err)
		return
	} else if offers {
		resp["shop"] = true
	}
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
		s.addQuotaForecasts(state.ExclusiveAccounts, dev.TenantID, nil)
		if !hasFeature(r, featureHiddenInfo) {
			for i := range state.ExclusiveAccounts {
				card := &state.ExclusiveAccounts[i]
				if card.HideInfo && card.Status == "assigned" {
					// Keep login and version for local renewal and recovery.
					card.Status = "update_required"
					// Older shells compare the cached email to determine whether
					// a switch is pending. Keep the actual choice in currentId.
					card.IsCurrent = false
				}
			}
		}
		resp["exclusiveAccounts"] = state.ExclusiveAccounts
		resp["exclusiveClientLogin"] = state.ExclusiveClientLogin
		if err := s.addRenewals(resp, dev); err != nil {
			writeStoreErr(w, err)
			return
		}
		if wanted := s.coord.WantedQuotas(state); len(wanted) > 0 {
			resp["exclusiveQuotaWanted"] = wanted
		}
	}
	if err := s.addAgentIP(resp, r, dev); err != nil {
		writeStoreErr(w, err)
		return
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
			current, at, listErr := s.store.OpenGrantsSnapshot(dev.ID)
			if listErr != nil {
				writeStoreErr(w, listErr)
				return
			}
			resp["grants"] = current
			resp["serverTime"] = at.UTC().Format(streamTime)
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
	dev, ok := s.requireDevice(w, r)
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
	if _, err := s.store.DispatchState(dev.ID); err != nil || *body.GrantID != "" {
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

func (s *Server) handleAgentLeaseReturnHTTP(w http.ResponseWriter, r *http.Request) {
	dev, ok := s.requireDevice(w, r)
	if !ok {
		return
	}
	var msg hub.AgentMessage
	if !decodeJSON(w, r, &msg, 256*1024) {
		return
	}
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
		if closed && r.URL.Path == "/agent/v1/lease/return/confirm" && msg.Wiped &&
			receipt.Status == "returned" && msg.Generation == receipt.FinalGeneration {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": "returned"})
			return
		}
		if !closed || !receipt.Late {
			writeErr(w, http.StatusConflict, "请求与设备当前授权不匹配")
			return
		}
	}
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
	case r.URL.Path == "/agent/v1/lease/return/confirm":
		err = s.store.ConfirmLeaseReturnWipe(msg.GrantID, msg.AccountID, dev.ID, msg.Generation, msg.Wiped, msg.Reason)
	}
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": "returned"})
	if current && msg.Reason != "stop" {
		if g.Kind == store.GrantLease {
			s.afterLeaseReturn(dev.ID, g.ID, g.AccountID)
		} else {
			s.hub.Retire(dev.ID, s.hub.Current(dev.ID))
		}
	}
}

// keepConn remembers the connection below a WebSocket.
type keepConn struct {
	http.ResponseWriter
	conn net.Conn
}

func (k *keepConn) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(k.ResponseWriter).Hijack()
	k.conn = conn
	return conn, rw, err
}

func (s *Server) handleAgentStream(w http.ResponseWriter, r *http.Request) {
	dev, ok := s.requireDevice(w, r)
	if !ok {
		return
	}
	s.sawClient(r, dev.ID)
	if s.refuseOutdated(w, r, dev.TenantID, dev.ID) {
		return
	}
	keep := &keepConn{ResponseWriter: w}
	conn, err := websocket.Accept(keep, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	// conn.Close waits five seconds for an answer, whatever its caller wants.
	defer context.AfterFunc(s.gone, func() { _ = keep.conn.Close() })()
	conn.SetReadLimit(2 << 20)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	sendCh := make(chan hub.ServerMessage, 32)
	closeCh := make(chan hub.CloseDirective, 1)
	connID, err := s.registerStream(dev, sendCh, closeCh, cancel)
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
		s.writeAgentStream(ctx, conn, dev, connID, sendCh, closeCh)
	}()
	stream := agentStream{id: connID}
	defer func() {
		cancel()
		<-writeDone
	}()
	for {
		var msg hub.AgentMessage
		if err := wsjson.Read(ctx, conn, &msg); err != nil {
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
		reply := map[string]any{
			"type": msg.Type, "reqId": msg.ReqID, "decision": msg.Decision, "deviceId": msg.DeviceID, "tenantId": msg.TenantID,
			"grantId": msg.GrantID, "accountId": msg.AccountID, "mode": msg.Mode, "deviceSeq": msg.DeviceSeq, "generation": msg.Generation,
			"serverTime": msg.ServerTime, "endsAt": msg.EndsAt, "verifyBy": verifyBy, "connId": msg.ConnID, "graceSeconds": msg.GraceSeconds,
		}
		if msg.Moved {
			reply["moved"] = true
		}
		return wsjson.Write(wctx, conn, reply)
	}
	if msg.Type == "upload_ack" {
		// ServerMessage omits false/zero values. ACKs must explicitly convey
		// failure and echo the request identifiers even on malformed uploads.
		return wsjson.Write(wctx, conn, map[string]any{
			"type": msg.Type, "reqId": msg.ReqID, "ok": msg.OK, "grantId": msg.GrantID, "accountId": msg.AccountID,
			"generation": msg.Generation, "error": msg.Error,
		})
	}
	return wsjson.Write(wctx, conn, msg)
}

func (s *Server) writeAgentStream(ctx context.Context, conn *websocket.Conn, dev store.Device, connID uint64, sendCh <-chan hub.ServerMessage, closeCh <-chan hub.CloseDirective) {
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
				if !session.Activated || session.GrantID != msg.GrantID || session.Seq != msg.DeviceSeq {
					continue
				}
				if msg.Mode == store.GrantShare && s.holdBackIP(dev.ID, connID) {
					continue
				}
				ends, err := s.store.CheckDelivery(dev.ID, msg.GrantID, msg.DeviceSeq, msg.Generation, msg.Type == "grant_state")
				if err != nil || s.hub.Current(dev.ID) != session {
					continue
				}
				msg.EndsAt = store.FormatTime(ends)
			}
			if err := writeAgentFrame(ctx, conn, msg, 10*time.Second); err != nil {
				if ctx.Err() == nil && s.gone.Err() == nil {
					s.errors.Record(ctx, "error", "hub", "设备消息推送失败", map[string]string{"deviceId": dev.ID, "tenantId": dev.TenantID})
				}
				return
			}
		case <-pingTicker.C:
			now := s.store.Now()
			current, err := s.store.LookupActiveDeviceByTokenHash(dev.TokenHash)
			if errors.Is(err, store.ErrNotFound) || (err == nil && current.ID != dev.ID) {
				_ = conn.Close(hub.CloseCodeDeviceRevoked, "device revoked")
				return
			}
			if err != nil {
				s.errors.Record(ctx, "error", "agent_gateway", err.Error(), map[string]string{"deviceId": dev.ID})
				log.Printf("agent %s device lookup: %s", dev.ID, oauth.SanitizeError(err))
			}
			if writeAgentFrame(ctx, conn, hub.ServerMessage{Type: "ping", ServerTime: store.FormatTime(now.Unix())}, 5*time.Second) != nil {
				return
			}
		}
	}
}

func (s *Server) handleAgentMessage(ctx context.Context, dev store.Device, msg hub.AgentMessage) *hub.ServerMessage {
	switch msg.Type {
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
	case "rt_upload", "sync_upload":
		reply := &hub.ServerMessage{Type: "upload_ack", GrantID: msg.GrantID, AccountID: msg.AccountID, Generation: msg.Generation}
		b, ui, exp := agentBundle(msg)
		_, err := s.store.AcceptLeaseTokenUpload(msg.GrantID, msg.AccountID, dev.ID, msg.Generation, b, ui.ChatGPTAccountID, ui.ChatGPTUserID, exp, msg.Reason)
		reply.ReqID = msg.ReqID
		reply.OK = err == nil
		if msg.Reason == "stop" {
			s.syncStop(dev.ID)
		}
		if err != nil {
			_, reply.Error = storeErrorResponse(err)
		}
		return reply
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
