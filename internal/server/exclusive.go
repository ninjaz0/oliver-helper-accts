package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

type exclusiveTarget struct {
	id, actor, session string
	generation         int64
}

var errExclusiveFlowInProgress = fmt.Errorf("%w: 正在处理授权，请稍后刷新列表", store.ErrConflict)

// Reserve the record before asking the provider for a challenge. Check the
// previous session outside the flow mutex so it can still complete or cancel.
func (s *Server) reserveExclusiveStart(target *exclusiveTarget) (func(), error) {
	m := s.flows
	m.mu.Lock()
	if m.closed || m.startingExclusive[target.id] {
		m.mu.Unlock()
		return nil, errExclusiveFlowInProgress
	}
	var oldID, oldSession string
	var expires time.Time
	for _, f := range m.devices {
		if f.exclusive == nil || f.exclusive.id != target.id {
			continue
		}
		if f.Status == "completing" {
			m.mu.Unlock()
			return nil, errExclusiveFlowInProgress
		}
		if f.Status == "pending" && f.exclusive.session != target.session {
			oldID, oldSession, expires = f.ID, f.exclusive.session, f.ExpiresAt
		}
	}
	m.startingExclusive[target.id] = true
	m.mu.Unlock()
	release := func() {
		m.mu.Lock()
		delete(m.startingExclusive, target.id)
		m.mu.Unlock()
	}
	if oldID != "" {
		role, _, _, err := s.store.LookupSession(oldSession)
		if err != nil && !errors.Is(err, store.ErrNotFound) && !errors.Is(err, store.ErrForbidden) {
			release()
			return nil, err
		}
		if remaining := time.Until(expires); err == nil && role == "platform" && remaining > 0 {
			release()
			minutes := (remaining + time.Minute - 1) / time.Minute
			return nil, fmt.Errorf("%w: 另一会话正在授权，请联系发起人取消，或约 %d 分钟后重试", store.ErrConflict, minutes)
		}
		if !m.cancelDeviceFlow(oldID) {
			release()
			return nil, errExclusiveFlowInProgress
		}
	}
	return release, nil
}

// A saved draft can outlive the browser session that started authorization.
// Revoking a session releases its pending flows, never another admin's flows.
func (s *Server) endBrowserSession(hash string) {
	_ = s.store.DeleteSession(hash)
	s.cancelPendingExclusive(func(t *exclusiveTarget) bool { return t.session == hash })
}

func (s *Server) cancelPendingExclusive(matches func(*exclusiveTarget) bool) {
	s.flows.mu.Lock()
	defer s.flows.mu.Unlock()
	for _, f := range s.flows.devices {
		if f.exclusive != nil && matches(f.exclusive) && f.Status == "pending" {
			f.Status = "cancelled"
			f.cancel()
		}
	}
}

func (s *Server) exclusiveSession(r *http.Request) string {
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil {
		return ""
	}
	return s.sessionHash(cookie.Value)
}

func platformActor(a authCtx) string {
	if a.selfTenantID != "" {
		return "platform:" + a.selfTenantID
	}
	return a.actor()
}

func (s *Server) registerExclusiveRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/exclusive/current", s.requireAuth(false, s.handleExclusiveCurrent))
	mux.HandleFunc("PUT /api/exclusive/auto-switch", s.requireAuth(false, s.handleExclusiveAutoSwitch))
	mux.HandleFunc("POST /api/admin/exclusive", s.requireAuth(true, s.handleExclusiveAdd))
	mux.HandleFunc("POST /api/admin/exclusive/{id}/authorize", s.requireAuth(true, s.handleExclusiveAuthorize))
	mux.HandleFunc("POST /api/admin/exclusive/{id}/check", s.requireAuth(true, s.handleExclusiveCheck))
	mux.HandleFunc("POST /api/admin/exclusive/{id}/assign", s.requireAuth(true, s.handleExclusiveAssign))
	mux.HandleFunc("DELETE /api/admin/exclusive/{id}/draft", s.requireAuth(true, s.handleExclusiveDiscard))
}

// Reject trailing entries and unknown fields, without reflecting any input.
// invalid names what the caller must correct for this endpoint.
func decodeStrictJSON(w http.ResponseWriter, r *http.Request, dst any, invalid string) bool {
	mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mt != "application/json" {
		writeErr(w, http.StatusUnsupportedMediaType, "需要 application/json 请求体")
		return false
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
	d.DisallowUnknownFields()
	if d.Decode(dst) != nil || d.Decode(new(any)) != io.EOF {
		writeErr(w, http.StatusBadRequest, invalid)
		return false
	}
	return true
}

// A TLS link to a reverse proxy says nothing about the browser's connection.
// Only a configured proxy may attest to that connection, using a single value.
func (s *Server) secureExclusiveIntake(r *http.Request) bool {
	proto := r.Header.Values("X-Forwarded-Proto")
	if s.trustProxy {
		return len(proto) == 1 && strings.EqualFold(strings.TrimSpace(proto[0]), "https")
	}
	return r.TLS != nil && len(proto) == 0 && len(r.Header.Values("Forwarded")) == 0
}

func (s *Server) handleExclusiveAdd(w http.ResponseWriter, r *http.Request, a authCtx) {
	if !s.secureExclusiveIntake(r) {
		writeErr(w, http.StatusForbidden, "请通过 HTTPS 录入独享账号")
		return
	}
	var body store.ExclusiveInput
	if !decodeStrictJSON(w, r, &body, "请检查录入字段和有效天数，每次只能提交一条记录") {
		return
	}
	id, err := s.store.CreateExclusive(body, platformActor(a))
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"id": id})
}

// Recheck after the provider replies. Deletion or logout may have completed
// while the challenge was in flight, before there was a poller to cancel.
func (s *Server) validateExclusiveStart(target *exclusiveTarget) error {
	role, _, _, err := s.store.LookupSession(target.session)
	if err != nil || role != "platform" {
		return fmt.Errorf("%w: 管理员登录已失效，请重新登录", store.ErrForbidden)
	}
	card, err := s.store.Exclusive(target.id)
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("%w: 待授权资料已删除，请刷新列表", store.ErrNotFound)
	}
	if err != nil {
		return err
	}
	if card.Generation != target.generation || (card.Status != "pending" && card.Status != "needs_relogin") {
		return fmt.Errorf("%w: 账号已授权或已到期，请刷新列表", store.ErrConflict)
	}
	return nil
}

func (s *Server) handleExclusiveAuthorize(w http.ResponseWriter, r *http.Request, a authCtx) {
	card, err := s.store.Exclusive(r.PathValue("id"))
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if card.Status != "pending" && card.Status != "needs_relogin" {
		writeErr(w, http.StatusConflict, "账号已授权或已到期，请刷新列表")
		return
	}
	target := &exclusiveTarget{id: card.ID, generation: card.Generation, actor: platformActor(a), session: s.exclusiveSession(r)}
	f, err := s.startDeviceFlow(r.Context(), "", "", "", 0, "", target)
	if err != nil {
		if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrForbidden) {
			writeStoreErr(w, err)
			return
		}
		writeErr(w, http.StatusBadGateway, "暂时无法获取设备码，请确认已启用设备码登录后重试")
		return
	}
	writeDeviceChallenge(w, f)
}

func (s *Server) finishExclusiveFlow(flowID string, target *exclusiveTarget, res *oauth.AuthResult) {
	role, _, _, err := s.store.LookupSession(target.session)
	if err != nil || role != "platform" {
		s.finishDeviceFlowError(flowID, "发起授权的管理员登录已失效")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	if err := s.coord.CompleteExclusive(ctx, target.id, target.generation, res, target.actor); err != nil {
		_, msg := storeErrorResponse(err)
		s.finishDeviceFlowError(flowID, msg)
		return
	}
	card, err := s.store.Exclusive(target.id)
	if err != nil {
		s.finishDeviceFlowError(flowID, "请刷新列表核对授权状态")
		return
	}
	s.finishDeviceFlow(flowID, card.ID, card.Email, card.PlanType)
}

func (s *Server) handleExclusiveCheck(w http.ResponseWriter, r *http.Request, _ authCtx) {
	card, err := s.coord.CheckExclusive(r.Context(), r.PathValue("id"))
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		if errors.Is(err, context.DeadlineExceeded) {
			writeErr(w, http.StatusGatewayTimeout, "核验额度超时，请稍后重试")
			return
		}
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, card)
}

func (s *Server) handleExclusiveAssign(w http.ResponseWriter, r *http.Request, a authCtx) {
	var body struct {
		TenantID string `json:"tenantId"`
		SampleID string `json:"sampleId"`
	}
	if !decodeStrictJSON(w, r, &body, "请选择用户并核验对应额度") {
		return
	}
	if body.TenantID == "" || body.SampleID == "" {
		writeErr(w, http.StatusBadRequest, "请选择用户并核验对应额度")
		return
	}
	if err := s.store.AssignExclusive(r.PathValue("id"), body.TenantID, body.SampleID, platformActor(a)); err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleExclusiveDiscard(w http.ResponseWriter, r *http.Request, a authCtx) {
	id := r.PathValue("id")
	if err := s.store.DiscardExclusiveDraft(id, platformActor(a)); err != nil {
		writeStoreErr(w, err)
		return
	}
	s.cancelPendingExclusive(func(t *exclusiveTarget) bool { return t.id == id })
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func exclusiveOwner(a authCtx, requested string) (string, error) {
	requested = strings.TrimSpace(requested)
	if a.role == "platform" {
		if requested == "" {
			return "", fmt.Errorf("%w: 管理员必须指定用户", store.ErrInvalid)
		}
		return requested, nil
	}
	if a.tenantID == "" || (requested != "" && requested != a.tenantID) {
		return "", fmt.Errorf("%w: 只能操作自己的独享账号", store.ErrForbidden)
	}
	return a.tenantID, nil
}

func (s *Server) handleExclusiveCurrent(w http.ResponseWriter, r *http.Request, a authCtx) {
	var body struct {
		ID       string `json:"id"`
		DeviceID string `json:"deviceId"`
		TenantID string `json:"tenantId"`
	}
	if !decodeStrictJSON(w, r, &body, "请选择独享账号") {
		return
	}
	tenant, err := exclusiveOwner(a, body.TenantID)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	id := strings.TrimSpace(body.ID)
	if id == "" {
		writeErr(w, http.StatusBadRequest, "请选择独享账号")
		return
	}
	device := strings.TrimSpace(body.DeviceID)
	if device == "" {
		writeErr(w, http.StatusBadRequest, "请选择要切换的电脑")
		return
	}
	if err = s.store.SetExclusiveCurrent(tenant, device, id, platformActor(a)); err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "currentId": id, "deviceId": device})
}

func (s *Server) handleExclusiveAutoSwitch(w http.ResponseWriter, r *http.Request, a authCtx) {
	var body struct {
		Enabled  *bool  `json:"enabled"`
		TenantID string `json:"tenantId"`
	}
	if !decodeStrictJSON(w, r, &body, "请选择是否自动切换账号") {
		return
	}
	tenant, err := exclusiveOwner(a, body.TenantID)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if body.Enabled == nil {
		writeErr(w, http.StatusBadRequest, "请指定是否开启自动换号")
		return
	}
	if err = s.store.SetExclusiveAutoSwitch(tenant, *body.Enabled, platformActor(a)); err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true, "enabled": *body.Enabled})
}

func (s *Server) isExclusiveDevice(d store.Device) bool {
	t, err := s.store.GetTenantAccessForDevice(d.ID)
	return err == nil && t.UserKind == store.UserKindExclusive
}

func (s *Server) handleAgentExclusive(w http.ResponseWriter, r *http.Request) {
	d, _, ok := s.requireDeviceWithStatus(w, r, http.StatusForbidden)
	if !ok {
		return
	}
	if !s.isExclusiveDevice(d) {
		writeErr(w, http.StatusConflict, "仅个人独享用户可使用此功能")
		return
	}
	actor := store.DeviceOwner(d.ID)
	var err error
	if r.Method == http.MethodPost {
		var body struct {
			ID string `json:"id"`
		}
		if !decodeStrictJSON(w, r, &body, "请选择独享账号") {
			return
		}
		id := strings.TrimSpace(body.ID)
		if id == "" {
			writeErr(w, http.StatusBadRequest, "请选择独享账号")
			return
		}
		err = s.store.SetExclusiveCurrent(d.TenantID, d.ID, id, actor)
	} else {
		var body struct {
			Enabled *bool `json:"enabled"`
		}
		if !decodeStrictJSON(w, r, &body, "请选择是否自动切换账号") {
			return
		}
		if body.Enabled == nil {
			writeErr(w, http.StatusBadRequest, "请指定是否开启自动换号")
			return
		}
		err = s.store.SetExclusiveAutoSwitch(d.TenantID, *body.Enabled, actor)
	}
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// agentExclusiveCard authenticates the device and reads the card it names.
// The store checks ownership again in the transaction that reads the card.
func (s *Server) agentExclusiveCard(w http.ResponseWriter, r *http.Request, dst any, id *string) (store.Device, bool) {
	d, _, ok := s.requireDeviceWithStatus(w, r, http.StatusForbidden)
	if !ok || !decodeStrictJSON(w, r, dst, "请选择独享账号") {
		return d, false
	}
	if *id = strings.TrimSpace(*id); *id == "" {
		writeErr(w, http.StatusBadRequest, "请选择独享账号")
		return d, false
	}
	return d, true
}

// handleAgentExclusiveSecret returns one login field of the owner's card. The
// route already forbids caching and requests that come from a browser.
func (s *Server) handleAgentExclusiveSecret(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID    string `json:"id"`
		Field string `json:"field"`
	}
	d, ok := s.agentExclusiveCard(w, r, &body, &body.ID)
	if !ok {
		return
	}
	// A window reads one code per period, plus one each time it regains focus.
	quota := usageQuota{"exclusive-code:" + d.ID, 60, time.Minute}
	if body.Field != store.ExclusiveFieldCode {
		quota = usageQuota{"exclusive-password:" + d.ID, 10, time.Minute}
	}
	if !s.admit(w, "查看过于频繁，请稍后再试", quota) {
		return
	}
	secret, err := s.store.ExclusiveSecret(d.TenantID, d.ID, body.ID, body.Field)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, secret)
}

func (s *Server) handleAgentExclusiveRefresh(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	d, ok := s.agentExclusiveCard(w, r, &body, &body.ID)
	if !ok {
		return
	}
	if err := s.coord.RefreshExclusive(r.Context(), d.TenantID, d.ID, body.ID); err != nil {
		switch {
		case errors.Is(err, context.Canceled):
		case errors.Is(err, context.DeadlineExceeded):
			writeErr(w, http.StatusGatewayTimeout, "刷新额度超时，请稍后重试")
		default:
			writeStoreErr(w, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
