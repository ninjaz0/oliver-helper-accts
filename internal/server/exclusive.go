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

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func (s *Server) registerExclusiveRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/exclusive/current", s.requireAuth(false, s.handleExclusiveCurrent))
	mux.HandleFunc("PUT /api/exclusive/auto-switch", s.requireAuth(false, s.handleExclusiveAutoSwitch))
	mux.HandleFunc("POST /api/admin/exclusive", s.requireAuth(true, s.handleExclusiveAdd))
	mux.HandleFunc("POST /api/admin/exclusive/{id}/authorize", s.requireAuth(true, s.loginStart(deviceMethod)))
	mux.HandleFunc("POST /api/admin/exclusive/{id}/pkce/start", s.requireAuth(true, s.loginStart(linkMethod)))
	mux.HandleFunc("POST /api/admin/exclusive/{id}/pkce/complete", s.requireAuth(true, s.handlePKCEComplete))
	mux.HandleFunc("POST /api/admin/exclusive/{id}/check", s.requireAuth(true, s.handleExclusiveCheck))
	mux.HandleFunc("POST /api/admin/exclusive/{id}/pool/start", s.requireAuth(true, s.handleMoveStart))
	mux.HandleFunc("POST /api/admin/exclusive/{id}/assign", s.requireAuth(true, s.handleExclusiveAssign))
	mux.HandleFunc("GET /api/admin/mail-codes", s.requireAuth(true, s.handleMailWaits))
	mux.HandleFunc("POST /api/admin/mail-codes/{flow}", s.requireAuth(true, s.handleMailEnter))
	mux.HandleFunc("PATCH /api/admin/exclusive/{id}/profile", s.requireAuth(true, s.handleExclusiveEdit))
	mux.HandleFunc("POST /api/admin/exclusive/{id}/mail-check", s.requireAuth(true, s.handleMailCheck))
	mux.HandleFunc("POST /api/admin/exclusive/{id}/logins/{login}/renew", s.requireAuth(true, s.handleOwnLogin))
	mux.HandleFunc("DELETE /api/admin/exclusive/{id}/logins/{login}", s.requireAuth(true, s.handleOwnLogin))
	mux.HandleFunc("GET /api/admin/client-login", s.requireAuth(true, s.handleClientLogin))
	mux.HandleFunc("PUT /api/admin/client-login", s.requireFresh(s.handleClientLogin))
}

// Reject trailing entries and unknown fields, without reflecting any input.
// invalid names what the caller must correct for this endpoint.
func decodeStrictJSON(w http.ResponseWriter, r *http.Request, dst any, invalid string) bool {
	return decodeStrict(w, r, dst, invalid, 32<<10)
}

func decodeStrict(w http.ResponseWriter, r *http.Request, dst any, invalid string, limit int64) bool {
	mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mt != "application/json" {
		writeErr(w, http.StatusUnsupportedMediaType, "需要 application/json 请求体")
		return false
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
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
	var body struct {
		store.ExclusiveInput
		// Pages from before the field do not send it. That is not the same as 0.
		ValidDays *int64 `json:"validDays"`
	}
	if !decodeStrictJSON(w, r, &body, "请检查录入字段和有效天数，每次只能提交一条记录") {
		return
	}
	in := body.ExclusiveInput
	if body.ValidDays != nil {
		if err := store.CheckServiceDays(*body.ValidDays); err != nil {
			writeStoreErr(w, err)
			return
		}
		in.ValidDays = *body.ValidDays
	}
	guard := store.NewLoginGuard(a.session, store.Account{})
	id, err := s.store.CreateExclusiveDraft(in, a.actor(), &guard)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"id": id})
}

func (s *Server) handleExclusiveCheck(w http.ResponseWriter, r *http.Request, _ authCtx) {
	card, err := s.coord.InspectExclusive(r.Context(), r.PathValue("id"))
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
		TenantID  string `json:"tenantId"`
		ValidDays int64  `json:"validDays"` // what the page showed, if it says so
	}
	if !decodeStrictJSON(w, r, &body, "请选择要分配的用户") {
		return
	}
	if body.TenantID == "" {
		writeErr(w, http.StatusBadRequest, "请选择要分配的用户")
		return
	}
	if err := s.store.AssignExclusiveDays(r.PathValue("id"), body.TenantID, body.ValidDays, a.actor()); err != nil {
		writeStoreErr(w, err)
		return
	}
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
	if err = s.store.SetExclusiveCurrent(tenant, device, id, a.actor()); err != nil {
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
	if err = s.store.SetExclusiveAutoSwitch(tenant, *body.Enabled, a.actor()); err != nil {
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
	d, ok := s.requireDeviceWithStatus(w, r, http.StatusForbidden)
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
		if s.refuseIP(w, r, d) {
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
	d, ok := s.requireDeviceWithStatus(w, r, http.StatusForbidden)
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
		Flow  string `json:"flow"` // the sign-in that a code sent by email is for
		// About such a code, see mailAsk. Older clients leave them out.
		PasswordRefused bool   `json:"passwordRefused"`
		Waits           bool   `json:"waits"`
		Resent          int    `json:"resent"`
		Visit           string `json:"visit"`
	}
	d, ok := s.agentExclusiveCard(w, r, &body, &body.ID)
	if !ok {
		return
	}
	refused := s.refuseIP
	if body.Flow != "" {
		refused = s.refuseSigninSecret
	}
	if refused(w, r, d) {
		return
	}
	if body.Field == "mail" {
		s.mailCode(w, r, d, body.ID, body.Flow, mailAsk{body.PasswordRefused, body.Waits, body.Resent, body.Visit})
		return
	}
	if body.Field == "visit" {
		if s.admit(w, "查看过于频繁，请稍后再试", usageQuota{"exclusive-visit:" + d.ID, 12, 10 * time.Minute}) {
			s.mailVisit(w, d, body.ID, body.Flow)
		}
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
	secret, err := s.store.ExclusiveSigninSecret(d.TenantID, d.ID, body.ID, body.Field, body.Flow)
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
