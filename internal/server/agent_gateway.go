package server

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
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

// AgentHandler serves the dedicated mTLS Agent API & bidirectional WebSocket stream.
func (s *Server) AgentHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/v1/register", s.handleAgentRegister)
	mux.HandleFunc("GET /agent/v1/state", s.handleAgentState)
	mux.HandleFunc("POST /agent/v1/lease/return", s.handleAgentLeaseReturnHTTP)
	mux.HandleFunc("GET /agent/v1/stream", s.handleAgentStream)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Header.Get("Origin") != "" {
			writeErr(w, http.StatusForbidden, "Agent 接口不接受浏览器跨域请求")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (s *Server) extractCertFingerprint(r *http.Request) (string, bool) {
	if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
		cert := r.TLS.PeerCertificates[0]
		now := s.store.Now()
		if now.Before(cert.NotBefore) || !now.Before(cert.NotAfter) {
			return "", false
		}
		sum := sha256.Sum256(cert.Raw)
		return hex.EncodeToString(sum[:]), true
	}
	if s.allowInsecureLoopback {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		ip := net.ParseIP(host)
		if ip != nil && ip.IsLoopback() {
			if fp := strings.TrimSpace(r.Header.Get("X-ACCTS-Device-Fingerprint")); len(fp) >= 16 {
				return fp, true
			}
		}
	}
	return "", false
}

func (s *Server) handleAgentRegister(w http.ResponseWriter, r *http.Request) {
	fp, ok := s.extractCertFingerprint(r)
	if !ok {
		writeErr(w, http.StatusForbidden, "需要有效的 mTLS 客户端证书")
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
	writeJSON(w, http.StatusOK, map[string]any{
		"deviceId":   dev.ID,
		"tenantId":   dev.TenantID,
		"tenantName": tenantName,
	})
}

func (s *Server) handleAgentState(w http.ResponseWriter, r *http.Request) {
	fp, ok := s.extractCertFingerprint(r)
	if !ok {
		writeErr(w, http.StatusForbidden, "需要有效的 mTLS 客户端证书")
		return
	}
	dev, err := s.store.LookupActiveDeviceByCert(fp)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "设备未注册或已被吊销")
		return
	}
	_ = s.store.TouchDeviceHeartbeat(dev.ID, nil)
	g, err := s.store.GetActiveGrantForDevice(dev.ID)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	resp := map[string]any{
		"deviceId": dev.ID,
		"tenantId": dev.TenantID,
		"name":     dev.Name,
		"grant":    nil,
	}
	if g != nil {
		acc, _ := s.store.GetAccount(g.AccountID)
		resp["grant"] = map[string]any{
			"id":         g.ID,
			"accountId":  g.AccountID,
			"email":      acc.Email,
			"planType":   acc.PlanType,
			"kind":       g.Kind,
			"status":     g.Status,
			"generation": acc.Generation,
			"startsAt":   store.FormatTime(g.StartsAt),
			"endsAt":     store.FormatTime(g.EndsAt),
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAgentLeaseReturnHTTP(w http.ResponseWriter, r *http.Request) {
	fp, ok := s.extractCertFingerprint(r)
	if !ok {
		writeErr(w, http.StatusForbidden, "需要有效的 mTLS 客户端证书")
		return
	}
	dev, err := s.store.LookupActiveDeviceByCert(fp)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "设备未注册或已被吊销")
		return
	}
	var body struct {
		GrantID          string `json:"grantId"`
		AccountID        string `json:"accountId"`
		Generation       int64  `json:"generation"`
		AccessToken      string `json:"accessToken"`
		RefreshToken     string `json:"refreshToken"`
		IDToken          string `json:"idToken"`
		ChatGPTAccountID string `json:"chatgptAccountId"`
		ATExpiresAt      string `json:"atExpiresAt"`
	}
	if !decodeJSON(w, r, &body, 256*1024) {
		return
	}
	g, err := s.store.GetActiveGrantForDevice(dev.ID)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if g == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "当前无活跃授权"})
		return
	}
	if g.Kind == store.GrantShare {
		_, _, err := s.store.ReleaseGrant(g.ID, dev.TenantID, false, store.DeviceOwner(dev.ID))
		if err != nil {
			writeStoreErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": "revoked"})
		return
	}

	var bundle *vault.TokenBundle
	var atExp int64
	if body.RefreshToken != "" && body.AccessToken != "" {
		bundle = &vault.TokenBundle{
			AuthMode:         "chatgpt",
			AccessToken:      body.AccessToken,
			RefreshToken:     body.RefreshToken,
			IDToken:          body.IDToken,
			ChatGPTAccountID: body.ChatGPTAccountID,
		}
		atExp = parseAgentATExp(body.ATExpiresAt, body.AccessToken)
	}
	if err := s.store.CompleteLeaseReturn(g.ID, g.AccountID, dev.ID, body.Generation, bundle, atExp); err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": "returned"})
}

func (s *Server) handleAgentStream(w http.ResponseWriter, r *http.Request) {
	fp, ok := s.extractCertFingerprint(r)
	if !ok {
		writeErr(w, http.StatusForbidden, "需要有效的 mTLS 客户端证书")
		return
	}
	dev, err := s.store.LookupActiveDeviceByCert(fp)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "设备未注册或已被吊销")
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

	sendCh := make(chan hub.ServerMessage, 32)
	connID := s.hub.Register(dev.ID, sendCh, cancel)
	defer s.hub.Unregister(dev.ID, connID)

	_ = s.store.TouchDeviceHeartbeat(dev.ID, nil)

	// Queue initial welcome + active grant / pending lease_return push.
	sendCh <- hub.ServerMessage{
		Type:       "welcome",
		ServerTime: store.FormatTime(s.store.Now().Unix()),
		DeviceID:   dev.ID,
		TenantID:   dev.TenantID,
	}
	if !s.coord.PushCurrentStateToDevice(dev.ID) {
		// No active grant: let device know on heartbeat if it holds stale local credentials.
	}

	// Writer goroutine
	writeDone := make(chan struct{})
	go func() {
		defer close(writeDone)
		pingTicker := time.NewTicker(25 * time.Second)
		defer pingTicker.Stop()
		for {
			select {
			case <-ctx.Done():
				// Drain one final message (e.g. revoked) if queued right before close.
				select {
				case msg := <-sendCh:
					wctx, wcancel := context.WithTimeout(context.Background(), 2*time.Second)
					_ = wsjson.Write(wctx, conn, msg)
					wcancel()
				default:
				}
				return
			case msg := <-sendCh:
				wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
				err := wsjson.Write(wctx, conn, msg)
				wcancel()
				if err != nil {
					cancel()
					return
				}
			case <-pingTicker.C:
				// Verify device hasn't been revoked out-of-band.
				if _, err := s.store.LookupActiveDeviceByCert(fp); err != nil {
					_ = conn.Close(websocket.StatusPolicyViolation, "device revoked")
					cancel()
					return
				}
				wctx, wcancel := context.WithTimeout(ctx, 5*time.Second)
				err := wsjson.Write(wctx, conn, hub.ServerMessage{
					Type:       "ping",
					ServerTime: store.FormatTime(s.store.Now().Unix()),
				})
				wcancel()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()

	// Reader loop
	for {
		var msg hub.AgentMessage
		if err := wsjson.Read(ctx, conn, &msg); err != nil {
			cancel()
			<-writeDone
			return
		}
		s.handleAgentMessage(ctx, dev, msg)
	}
}

func (s *Server) handleAgentMessage(ctx context.Context, dev store.Device, msg hub.AgentMessage) {
	switch msg.Type {
	case "heartbeat":
		_ = s.store.TouchDeviceHeartbeat(dev.ID, msg.AppInfo)
		active, err := s.store.GetActiveGrantForDevice(dev.ID)
		if err != nil {
			return
		}
		if active == nil && msg.GrantID != "" {
			// Device still thinks it holds a revoked/expired grant -> tell it to wipe immediately.
			s.hub.Send(dev.ID, hub.ServerMessage{
				Type:    "wipe",
				GrantID: msg.GrantID,
				Reason:  "授权已失效，清除本地托管凭据",
			})
		} else if active != nil && active.Status == store.GrantStatusReturning {
			s.hub.Send(dev.ID, hub.ServerMessage{
				Type:      "lease_return",
				GrantID:   active.ID,
				AccountID: active.AccountID,
				Reason:    "租约处于归还中，请上传最新凭据并清空本地文件",
			})
		} else if active != nil && active.Kind == store.GrantShare {
			acc, err := s.store.GetAccount(active.AccountID)
			if err == nil && msg.Generation < acc.Generation {
				s.coord.PushCurrentStateToDevice(dev.ID)
			}
		}

	case "ack":
		if msg.OK && msg.GrantID != "" && msg.Generation > 0 {
			_ = s.store.RecordGrantAck(msg.GrantID, dev.ID, msg.Generation)
		} else if !msg.OK && msg.Error != "" {
			log.Printf("agent %s ack error for grant %s: %s", dev.ID, msg.GrantID, msg.Error)
		}

	case "pull_request":
		active, err := s.store.GetActiveGrantForDevice(dev.ID)
		if err != nil || active == nil || active.Kind != store.GrantShare || active.Status != store.GrantStatusActive {
			return
		}
		acc, err := s.store.GetAccount(active.AccountID)
		if err != nil {
			return
		}
		// If server AT is expiring within 45 min, refresh proactively before pushing.
		if acc.HasRefreshToken && (acc.ATExpiresAt == 0 || acc.ATExpiresAt-s.store.Now().Unix() < 45*60) {
			rctx, cancel := context.WithTimeout(ctx, 25*time.Second)
			_, _, _ = s.coord.RefreshAccount(rctx, acc.ID, "响应设备兜底拉取请求")
			cancel()
		}
		s.coord.PushCurrentStateToDevice(dev.ID)

	case "rt_upload":
		bundle := vault.TokenBundle{
			AuthMode:         "chatgpt",
			AccessToken:      msg.AccessToken,
			RefreshToken:     msg.RefreshToken,
			IDToken:          msg.IDToken,
			ChatGPTAccountID: msg.ChatGPTAccountID,
		}
		atExp := parseAgentATExp(msg.ATExpiresAt, msg.AccessToken)
		accepted, err := s.store.AcceptLeaseTokenUpload(msg.GrantID, msg.AccountID, dev.ID, msg.Generation, bundle, atExp)
		if err != nil {
			log.Printf("agent %s rt_upload rejected: %v", dev.ID, err)
			return
		}
		if accepted {
			log.Printf("agent %s backed up rotated RT for account %s gen=%d", dev.ID, msg.AccountID, msg.Generation)
		}

	case "return_ack":
		var bundle *vault.TokenBundle
		var atExp int64
		if msg.RefreshToken != "" && msg.AccessToken != "" {
			bundle = &vault.TokenBundle{
				AuthMode:         "chatgpt",
				AccessToken:      msg.AccessToken,
				RefreshToken:     msg.RefreshToken,
				IDToken:          msg.IDToken,
				ChatGPTAccountID: msg.ChatGPTAccountID,
			}
			atExp = parseAgentATExp(msg.ATExpiresAt, msg.AccessToken)
		}
		if err := s.store.CompleteLeaseReturn(msg.GrantID, msg.AccountID, dev.ID, msg.Generation, bundle, atExp); err != nil {
			log.Printf("agent %s return_ack failed: %v", dev.ID, err)
		}

	case "wipe_ack":
		log.Printf("agent %s wiped grant %s (restoredBackup=%t)", dev.ID, msg.GrantID, msg.RestoredBackup)
	}
}

func parseAgentATExp(raw, accessToken string) int64 {
	if raw != "" {
		if t, err := time.Parse(time.RFC3339, raw); err == nil {
			return t.Unix()
		}
	}
	return oauth.ExtractAccessTokenExp(accessToken, 0, time.Now())
}
