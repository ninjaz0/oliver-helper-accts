package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

type loginReply struct {
	code            int
	body            map[string]any
	reason, message string
}

func (r *loginReply) write(w http.ResponseWriter) {
	if r.reason != "" {
		r.body["reason"], r.body["error"] = r.reason, r.message
	}
	writeJSON(w, r.code, r.body)
}

func loginError(code int, reason, message string) *loginReply {
	return &loginReply{code: code, reason: reason, message: message, body: make(map[string]any)}
}

func loginStoreError(err error) *loginReply {
	code, message := storeErrorResponse(err)
	switch code {
	case 403:
		return loginError(code, "session_ended", message)
	case 400:
		return loginError(code, "invalid_login", message)
	case 404:
		if errors.Is(err, store.ErrAccountDeleted) {
			return loginError(code, "target_changed", message)
		}
		return loginError(code, "target_changed", "原账号或待授权资料已不存在，请刷新列表")
	case 409:
		return loginError(code, "target_changed", message)
	default:
		return loginError(code, "check_result", "暂时无法确认结果，请刷新账号列表核对")
	}
}

func missingFlow() *loginReply {
	return loginError(404, "flow_missing", "授权流程不存在或已清理，请核对账号列表")
}

type startOptions struct {
	RequestID     string `json:"requestId"`
	ReplaceFlowID string `json:"replaceFlowId"`
}

type poolOptions struct {
	Label           string `json:"label"`
	ProxyURL        string `json:"proxyUrl"`
	DispatchMode    string `json:"dispatchMode"`
	MaxShared       int    `json:"maxShared"`
	ReauthAccountID string `json:"reauthAccountId"`
}

type poolStart struct {
	startOptions
	poolOptions
}

var validLoginID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,96}$`)

func (s *Server) loginStart(method string) func(http.ResponseWriter, *http.Request, authCtx) {
	return func(w http.ResponseWriter, r *http.Request, a authCtx) {
		id := r.PathValue("id")
		var opts startOptions
		var pool poolOptions
		if id != "" {
			if method == linkMethod && !s.secureExclusiveIntake(r) {
				writeErr(w, 403, "请通过 HTTPS 授权独享账号")
				return
			}
			// The original device endpoint accepted no body or JSON null.
			var body *startOptions
			if method != deviceMethod || r.ContentLength != 0 {
				if !decodeStrict(w, r, &body, "请检查独享授权参数", 8192) {
					return
				}
			}
			if body != nil {
				opts = *body
			} else if method != deviceMethod {
				writeErr(w, 400, "请提交授权参数对象")
				return
			}
		} else {
			var body poolStart
			if r.ContentLength != 0 && !decodeStrict(w, r, &body, "请检查号池授权参数", 8192) {
				return
			}
			opts, pool = body.startOptions, body.poolOptions
			pool.DispatchMode = strings.TrimSpace(pool.DispatchMode)
			if pool.DispatchMode != "" && pool.DispatchMode != store.GrantShare && pool.DispatchMode != store.GrantLease {
				writeErr(w, 400, "分发模式仅支持 share 或 lease")
				return
			}
			if err := oauth.ValidateProxyURL(pool.ProxyURL); err != nil {
				writeErr(w, 400, oauth.SanitizeError(err))
				return
			}
			if !s.validNewLabel(pool.Label, pool.ReauthAccountID) {
				writeErr(w, 400, "账号备注最多 64 个字符")
				return
			}
		}
		if opts.RequestID == "" {
			opts.RequestID = store.NewID("req")
		}
		if !validLoginID.MatchString(opts.RequestID) || (opts.ReplaceFlowID != "" && !validLoginID.MatchString(opts.ReplaceFlowID)) {
			writeErr(w, 400, "请检查授权编号")
			return
		}
		ttl := 15 * time.Minute
		if method == linkMethod && id == "" {
			ttl = 30 * time.Minute
		}
		params, _ := json.Marshal(pool)
		f := &loginFlow{id: store.NewID("flow"), method: method, status: "starting", expires: s.store.Now().Add(ttl).Truncate(time.Second),
			request: loginRequest{a.session, opts.RequestID}, replace: opts.ReplaceFlowID, digest: store.HashSHA256(string(params)),
			target: loginTarget{exclusiveID: id, reauthID: pool.ReauthAccountID}}
		ctx, reply := s.reserveLogin(r.Context(), f)
		if reply == nil {
			reply = s.prepareLogin(ctx, f, pool, a.actor())
			if reply.code != 200 && f.replace != "" {
				reply = s.settleReplaced(f, reply)
			}
		}
		reply.write(w)
	}
}

func (s *Server) handleLoginLookup(w http.ResponseWriter, r *http.Request, a authCtx) {
	var body struct {
		RequestID string `json:"requestId"`
	}
	if !decodeStrict(w, r, &body, "请检查启动编号", 1024) {
		return
	}
	if !validLoginID.MatchString(body.RequestID) {
		writeErr(w, 400, "请检查启动编号")
		return
	}
	m := s.flows
	m.mu.Lock()
	f := m.byRequest[loginRequest{a.session, body.RequestID}]
	reply := missingFlow()
	if f != nil {
		m.expireLocked(f)
		reply = &loginReply{code: 200, body: f.progress()}
	}
	m.mu.Unlock()
	reply.write(w)
}

func (s *Server) loginProgress(method string, cancel bool) func(http.ResponseWriter, *http.Request, authCtx) {
	return func(w http.ResponseWriter, r *http.Request, a authCtx) {
		if cancel && method == "" && r.ContentLength != 0 {
			var empty *struct{}
			if !decodeStrict(w, r, &empty, "取消授权只需提交空对象", 1024) {
				return
			}
			if empty == nil {
				writeErr(w, 400, "取消授权只需提交空对象")
				return
			}
		}
		m := s.flows
		m.mu.Lock()
		f := m.ownedLocked(r.PathValue("flowId"), a.session, method)
		if f == nil {
			m.mu.Unlock()
			missingFlow().write(w)
			return
		}
		code := 200
		if cancel && !m.cancelLocked(f) {
			code = 409
		}
		out := f.progress()
		if cancel {
			out["ok"] = code == 200
			if code == 409 {
				out["error"] = "当前授权已不能取消，请核对处理结果"
				if f.status == "completing" {
					out["reason"] = "already_processing"
				}
			}
		} else if method == deviceMethod {
			// Preserve the original device client’s status vocabulary.
			switch f.status {
			case "completing", "starting":
				out["status"] = "pending"
			case "expired":
				out["status"] = "failed"
			case "pending":
				out["userCode"], out["verificationUrl"] = f.userCode, f.verificationURL
			}
			out["email"], out["planType"] = f.email, f.plan
			out["accountId"], out["error"] = f.accountID, f.message
		}
		m.mu.Unlock()
		writeJSON(w, code, out)
	}
}

func (s *Server) handlePKCEComplete(w http.ResponseWriter, r *http.Request, a authCtx) {
	id := r.PathValue("id")
	if id != "" && !s.secureExclusiveIntake(r) {
		writeErr(w, 403, "请通过 HTTPS 完成独享授权")
		return
	}
	var body struct {
		FlowID      string `json:"flowId"`
		CallbackURL string `json:"callbackUrl"`
	}
	if !decodeStrict(w, r, &body, "请只提交授权编号和完整回调地址", 16<<10) {
		return
	}
	code, state, err := oauth.ParseCallbackInput(body.CallbackURL)
	if err != nil {
		loginError(400, "invalid_callback", err.Error()).write(w)
		return
	}
	m := s.flows
	m.mu.Lock()
	f := m.ownedLocked(body.FlowID, a.session, linkMethod)
	if f == nil || f.target.exclusiveID != id {
		m.mu.Unlock()
		missingFlow().write(w)
		return
	}
	work, claimed := m.claimLocked(f, state)
	if !claimed {
		out := f.progress()
		status := f.status
		m.mu.Unlock()
		if status == "pending" {
			loginError(400, "callback_mismatch", "回调与本次授权不匹配，请核对原标签页后重新粘贴").write(w)
		} else if id != "" && (status == "completing" || status == "completed") {
			writeJSON(w, 202, out)
		} else {
			reply := loginError(409, "flow_consumed", "本次授权已受理或已结束，请核对进度")
			reply.body["flow"] = out
			reply.write(w)
		}
		return
	}
	if id != "" {
		out := f.progress()
		m.wg.Go(func() {
			defer s.errors.RecoverGo("flows")
			s.exchangeLogin(f, work, code)
		})
		m.mu.Unlock()
		writeJSON(w, 202, out)
		return
	}
	m.mu.Unlock()
	// Keep the original pool completion contract synchronous.
	s.exchangeLogin(f, work, code).write(w)
}
