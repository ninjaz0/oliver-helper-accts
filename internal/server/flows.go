package server

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

const (
	deviceMethod = "device"
	linkMethod   = "pkce"
)

type loginTarget struct {
	exclusiveID, reauthID string
}

type loginRequest struct {
	session, requestID string
}

// Only the request handler, or the single worker that won the claim, owns
// these fields. They are never serialized in a progress response.
type loginWork struct {
	target             loginTarget
	pool               poolOptions
	guard              store.LoginGuard
	actor              string
	generation         int64
	verifier, redirect string
}

type loginFlow struct {
	id, method                       string
	request                          loginRequest
	target                           loginTarget
	digest, replace                  string
	expires                          time.Time
	status, reason, message          string
	accountID, email, plan           string
	work                             loginWork
	state, userCode, verificationURL string
	cancel                           context.CancelFunc
	timer                            *time.Timer
}

func (f *loginFlow) waiting() bool {
	return f.status == "starting" || f.status == "pending"
}

// Called under mu. Return a detached snapshot, never the mutable flow.
func (f *loginFlow) progress() map[string]any {
	out := map[string]any{"flowId": f.id, "method": f.method, "status": f.status,
		"expiresAt": f.expires.UTC().Format(time.RFC3339), "canCancel": f.waiting()}
	if f.reason != "" {
		out["reason"] = f.reason
	}
	if f.message != "" {
		out["error"] = f.message
	}
	if f.accountID != "" {
		out["accountId"] = f.accountID
	}
	return out
}

type flowManager struct {
	mu        sync.Mutex
	wg        sync.WaitGroup
	closed    bool
	now       func() time.Time
	byID      map[string]*loginFlow
	byRequest map[loginRequest]*loginFlow
	imports   map[string]bool
}

func newFlowManager(now func() time.Time) *flowManager {
	return &flowManager{now: now, byID: make(map[string]*loginFlow), byRequest: make(map[loginRequest]*loginFlow), imports: make(map[string]bool)}
}

func (f *loginFlow) clearChallenge() {
	if f.cancel != nil {
		f.cancel()
		f.cancel = nil
	}
	if f.timer != nil {
		f.timer.Stop()
		f.timer = nil
	}
	f.work = loginWork{}
	f.state, f.userCode, f.verificationURL = "", "", ""
}

func (m *flowManager) finishLocked(f *loginFlow, status, reason, message string) {
	f.clearChallenge()
	f.status, f.reason, f.message = status, reason, message
	if !m.closed {
		f.timer = time.AfterFunc(10*time.Minute, func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			delete(m.byID, f.id)
			delete(m.byRequest, f.request)
		})
	}
}

func (m *flowManager) expireLocked(f *loginFlow) {
	if f != nil && f.waiting() && !m.now().Before(f.expires) {
		m.finishLocked(f, "expired", "expired", "授权已过期，请重新发起")
	}
}

// Timeouts also run with no further HTTP requests. The synchronous check in
// every transition handles delayed timers and the exact deadline boundary.
func (m *flowManager) scheduleLocked(f *loginFlow) {
	if f.timer != nil {
		f.timer.Stop()
	}
	f.timer = time.AfterFunc(f.expires.Sub(m.now()), func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.expireLocked(f)
	})
}

func (m *flowManager) CancelAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	for _, f := range m.byID {
		if f.waiting() {
			m.finishLocked(f, "cancelled", "shutdown", "")
		}
		if f.timer != nil {
			f.timer.Stop()
		}
	}
}

func (m *flowManager) cancelAccount(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, f := range m.byID {
		if f.target.reauthID != id && f.target.exclusiveID != id {
			continue
		}
		if f.waiting() {
			m.finishLocked(f, "cancelled", "target_changed", "账号已删除，请刷新列表")
		}
	}
}

func (m *flowManager) invalidate(reason string, match func(*loginFlow) bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, f := range m.byID {
		if f.waiting() && match(f) {
			m.finishLocked(f, "cancelled", reason, "")
		}
	}
}

func (s *Server) endBrowserSession(hash string) error {
	if err := s.store.DeleteSession(hash); err != nil {
		return err
	}
	s.flows.invalidate("session_ended", func(f *loginFlow) bool { return f.request.session == hash })
	return nil
}

func (m *flowManager) cancelTarget(target loginTarget) {
	m.invalidate("target_changed", func(f *loginFlow) bool { return f.target == target })
}

func (m *flowManager) ownedLocked(id, session, method string) *loginFlow {
	f := m.byID[id]
	if f == nil || f.request.session != session || (method != "" && f.method != method) {
		return nil
	}
	m.expireLocked(f)
	return f
}

func (m *flowManager) cancelLocked(f *loginFlow) bool {
	m.expireLocked(f)
	if f.waiting() {
		m.finishLocked(f, "cancelled", "cancelled", "")
	}
	return f.status == "cancelled"
}

// Match both id and original operation. Independent new pool accounts have
// no natural key; only an explicit replacement refers to a previous one.
func (m *flowManager) replacementLocked(f *loginFlow) *loginFlow {
	old := m.ownedLocked(f.replace, f.request.session, "")
	if old == nil || old.status != "pending" || old.target != f.target || old.digest != f.digest {
		return nil
	}
	return old
}

// settleReplaced looks at the flow that f failed to replace, whatever f failed
// with. If that one went through meanwhile, its outcome counts: completing it
// is itself a change of the account. If the account changed so that it cannot
// be completed any more, it ends. Otherwise it stays available.
func (s *Server) settleReplaced(f *loginFlow, reply *loginReply) *loginReply {
	m := s.flows
	m.mu.Lock()
	old := m.ownedLocked(f.replace, f.request.session, "")
	if old == nil || old.target != f.target {
		m.mu.Unlock()
		return reply
	}
	if old.status == "completing" || old.status == "completed" {
		defer m.mu.Unlock()
		if reply.reason != "target_changed" {
			return reply // The page asks for the previous flow anyway.
		}
		reply = loginError(409, "flow_changed", "原授权已处理，请核对结果")
		if f.status == "failed" {
			f.reason, f.message = reply.reason, reply.message // for a lookup by request
		}
		return reply
	}
	work := old.work
	pending := old.status == "pending"
	m.mu.Unlock()
	if !pending {
		return reply
	}
	err := s.validateLogin(work)
	if !errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrNotFound) {
		return reply
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if old.status == "pending" {
		m.finishLocked(old, "failed", "target_changed", loginStoreError(err).message)
	}
	return reply
}

// No database transaction or provider call may take this lock. Session
// reads here finish before invalidation, which follows the database commit.
func (s *Server) checkAvailabilityLocked(f *loginFlow) *loginReply {
	m := s.flows
	if m.closed {
		return loginError(503, "shutdown", "服务正在关闭")
	}
	if f.target == (loginTarget{}) && f.replace == "" {
		return nil
	}
	if f.target.reauthID != "" && m.imports[f.target.reauthID] {
		return loginError(409, "flow_busy", "该账号正在导入，请稍后刷新列表")
	}
	var replacing *loginFlow
	if f.replace != "" {
		replacing = m.replacementLocked(f)
		if replacing == nil {
			// The previous login may well go on, for example with the settings
			// entered in another tab. Only target_changed says that it cannot.
			return loginError(409, "flow_changed", "原授权已变更或使用了不同的设置，请先核对进度")
		}
	}
	for _, old := range m.byID {
		if old.target != f.target || old == replacing {
			continue
		}
		if f.target == (loginTarget{}) && old.replace != f.replace {
			continue
		}
		m.expireLocked(old)
		if !old.waiting() && old.status != "completing" {
			continue
		}
		if old.request.session == f.request.session {
			reply := loginError(409, "flow_busy", "此账号已有授权流程，请先核对进度")
			reply.body["flow"] = old.progress()
			return reply
		}
		if old.waiting() {
			role, _, _, err := s.store.LookupSession(old.request.session)
			if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrForbidden) || (err == nil && role != "platform") {
				m.finishLocked(old, "cancelled", "session_ended", "")
				continue
			}
			if err != nil {
				return loginStoreError(err)
			}
			minutes := max(1, (old.expires.Sub(m.now())+time.Minute-1)/time.Minute)
			return loginError(409, "flow_busy", fmt.Sprintf("另一会话正在授权，请联系发起人取消，或约 %d 分钟后重试", minutes))
		}
		return loginError(409, "flow_busy", "正在处理授权，请稍后刷新列表")
	}
	return nil
}

func (s *Server) reserveLogin(ctx context.Context, f *loginFlow) (context.Context, *loginReply) {
	m := s.flows
	m.mu.Lock()
	defer m.mu.Unlock()
	if old := m.byRequest[f.request]; old != nil {
		if old.target != f.target || old.method != f.method || old.digest != f.digest || old.replace != f.replace {
			return nil, loginError(409, "request_conflict", "启动编号已用于其他授权")
		}
		m.expireLocked(old)
		return nil, &loginReply{code: 200, body: old.progress()}
	}
	if reply := s.checkAvailabilityLocked(f); reply != nil {
		return nil, reply
	}
	ctx, f.cancel = context.WithCancel(ctx)
	m.byID[f.id], m.byRequest[f.request] = f, f
	m.scheduleLocked(f)
	return ctx, nil
}

// Synchronous JSON re-login shares the target lock, including the time
// spent rotating a supplied refresh token. Batch additions stay independent.
func (s *Server) reserveImport(session, id string) (func(), *loginReply) {
	m := s.flows
	m.mu.Lock()
	defer m.mu.Unlock()
	f := &loginFlow{request: loginRequest{session: session}, target: loginTarget{reauthID: id}}
	if reply := s.checkAvailabilityLocked(f); reply != nil {
		return nil, reply
	}
	m.imports[id] = true
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.imports, id)
	}, nil
}

func (m *flowManager) claimLocked(f *loginFlow, state string) (loginWork, bool) {
	m.expireLocked(f)
	if m.closed || f.status != "pending" {
		return loginWork{}, false
	}
	if f.method == linkMethod && (state == "" || subtle.ConstantTimeCompare([]byte(state), []byte(f.state)) != 1) {
		return loginWork{}, false
	}
	work := f.work
	f.status = "completing"
	f.clearChallenge()
	return work, true
}
