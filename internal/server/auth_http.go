package server

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"math/bits"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// writeCode is an error that a page can act on.
func writeCode(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"error": msg, "code": code})
}

// loginSource names where a sign-in comes from. A forwarded address counts
// only when the peer is a local proxy: the agent listener is also reachable
// directly, where anybody can send that header. IPv6 users own a whole /64.
func (s *Server) loginSource(r *http.Request) string {
	ip := s.callerIP(r)
	if !ip.IsValid() {
		return "unknown"
	}
	if ip.Is4() {
		return ip.String()
	}
	p, _ := ip.Prefix(64)
	return p.String()
}

func (s *Server) callerIP(r *http.Request) netip.Addr {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if peer, err := netip.ParseAddr(host); err == nil && s.trustProxy && (peer.IsLoopback() || peer.IsPrivate()) {
		host = s.clientIP(r)
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}
	}
	return ip.Unmap().WithZone("")
}

func tooMany(w http.ResponseWriter, wait int64) {
	w.Header().Set("Retry-After", strconv.FormatInt(wait, 10))
	msg := "尝试次数过多，请 " + strconv.FormatInt(wait, 10) + " 秒后再试"
	if wait > 90 {
		msg = "尝试次数过多，请 " + strconv.FormatInt((wait+59)/60, 10) + " 分钟后再试"
	}
	writeCode(w, http.StatusTooManyRequests, "too_many_attempts", msg)
}

// admitLogin is shared by the web and desktop sign-in.
func (s *Server) admitLogin(w http.ResponseWriter, username, source string, solved, desktop bool) bool {
	v, err := s.store.AdmitLogin(username, source, solved)
	switch {
	case err != nil:
		writeStoreErr(w, err)
	case v.Challenge && desktop:
		// Clients before 0.7.2 only show the text.
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "该账号近期登录失败次数过多，请先在网页登录一次，再回到客户端登录", "code": "challenge_required", "challenge": s.puzzles.issue(), "bits": puzzleBits})
	case v.Challenge:
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "需要额外验证，请稍候", "code": "challenge_required", "challenge": s.puzzles.issue(), "bits": puzzleBits})
	case v.Wait > 0:
		tooMany(w, v.Wait)
	default:
		return true
	}
	return false
}

// --- Challenge: a small computation in the browser, no third party ---

const (
	puzzleBits = 17
	puzzleTTL  = 5 * time.Minute
)

type puzzles struct {
	key  [32]byte
	mu   sync.Mutex
	used map[string]time.Time
}

func newPuzzles() *puzzles {
	p := &puzzles{used: map[string]time.Time{}}
	if _, err := rand.Read(p.key[:]); err != nil {
		panic(err)
	}
	return p
}

func (p *puzzles) mac(body string) string {
	m := hmac.New(sha256.New, p.key[:])
	m.Write([]byte(body))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (p *puzzles) issue() string {
	body := strconv.FormatInt(time.Now().Add(puzzleTTL).Unix(), 10) + "." + store.NewSecret()
	return body + "." + p.mac(body)
}

// solved accepts each puzzle once.
func (p *puzzles) solved(token, answer string) bool {
	i := strings.LastIndexByte(token, '.')
	if i < 0 || len(token) > 200 || len(answer) > 40 || !hmac.Equal([]byte(p.mac(token[:i])), []byte(token[i+1:])) {
		return false
	}
	exp, _, _ := strings.Cut(token, ".")
	at, err := strconv.ParseInt(exp, 10, 64)
	now := time.Now()
	if err != nil || at < now.Unix() {
		return false
	}
	sum := sha256.Sum256([]byte(token + ":" + answer))
	if bits.LeadingZeros32(uint32(sum[0])<<24|uint32(sum[1])<<16|uint32(sum[2])<<8|uint32(sum[3])) < puzzleBits {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, t := range p.used {
		if t.Before(now) {
			delete(p.used, k)
		}
	}
	if _, again := p.used[token]; again {
		return false
	}
	p.used[token] = time.Unix(at, 0)
	return true
}

// --- Session rules ---

// The few things a restricted session may still do.
var restrictedRoutes = map[string]bool{
	"POST /api/admin/passkeys/create/options": true, "POST /api/admin/passkeys/create/finish": true,
	"GET /api/auth/me": true, "POST /api/auth/password": true, "POST /api/auth/totp/start": true, "POST /api/auth/totp/confirm": true,
}

func (s *Server) allowSession(w http.ResponseWriter, r *http.Request, a *authCtx) bool {
	active := r.Method != http.MethodGet && r.Method != http.MethodHead || r.Header.Get("X-User-Active") == "1"
	info, err := s.store.TouchSession(a.session, a.role, active)
	if errors.Is(err, store.ErrNotFound) {
		s.flows.invalidate("session_ended", func(f *loginFlow) bool { return f.request.session == a.session })
		writeErr(w, http.StatusUnauthorized, "登录已超时，请重新登录")
		return false
	}
	if err != nil {
		writeStoreErr(w, err)
		return false
	}
	a.info = info
	if info.Restricted == "" || restrictedRoutes[r.Method+" "+r.URL.Path] {
		return true
	}
	if info.Restricted == store.RestrictTOTP {
		writeCode(w, http.StatusForbidden, "totp_setup_required", "管理员账号须先设置两步验证")
	} else {
		writeCode(w, http.StatusForbidden, "password_change_required", "请先修改临时密码")
	}
	return false
}

// fresh guards changes to money, prices and passwords.
func (s *Server) fresh(w http.ResponseWriter, a authCtx) bool {
	if a.info.Fresh(s.store.Now().Unix()) {
		return true
	}
	writeCode(w, http.StatusForbidden, "verify_required", "此操作需要重新验证身份")
	return false
}

func (s *Server) requireFresh(next func(http.ResponseWriter, *http.Request, authCtx)) http.HandlerFunc {
	return s.requireAuth(true, func(w http.ResponseWriter, r *http.Request, a authCtx) {
		if s.fresh(w, a) {
			next(w, r, a)
		}
	})
}

func (s *Server) registerAuthRoutes(mux *http.ServeMux) {
	s.registerAdministratorRoutes(mux)
	mux.HandleFunc("POST /api/auth/register", s.handleRegister)
	mux.HandleFunc("POST /api/auth/password", s.requireAuth(false, s.handlePassword))
	mux.HandleFunc("GET /api/auth/sessions", s.requireAuth(false, s.handleSessions))
	mux.HandleFunc("POST /api/auth/sessions/end-others", s.requireAuth(false, s.handleEndSessions))
	mux.HandleFunc("POST /api/auth/verify", s.requireAuth(true, s.handleVerify))
	mux.HandleFunc("POST /api/auth/totp/start", s.requireAuth(true, s.handleTOTPStart))
	mux.HandleFunc("POST /api/auth/totp/confirm", s.requireAuth(true, s.handleTOTPConfirm))
	mux.HandleFunc("POST /api/tenants/{id}/reset-password", s.requireFresh(s.handleResetPassword))
	mux.HandleFunc("POST /api/tenants/{id}/reset-totp", s.requireFresh(s.handleResetTOTP))
	mux.HandleFunc("GET /api/admin/alerts", s.requireAuth(true, s.handleAlerts))
	mux.HandleFunc("POST /api/admin/alerts/seen", s.requireAuth(true, s.handleAlertsSeen))
}

const (
	signupTries   = 30
	inviteGuesses = 10
	dailySignups  = 3
	signupBurst   = 20
)

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	var body struct {
		store.RegisterInput
		Gift string `json:"gift"`
		Team string `json:"team"`
	}
	if !decodeStrictJSON(w, r, &body, "请填写邀请码、登录账号和密码") {
		return
	}
	in := body.RegisterInput
	if in.Gift = body.Gift; in.Gift != "" && in.Invite != "" {
		writeErr(w, http.StatusBadRequest, "邀请码和礼品码只能填一个")
		return
	}
	if in.Team = body.Team; in.Team != "" {
		if in.Gift != "" || in.Invite != "" {
			writeErr(w, http.StatusBadRequest, "拼团链接不能和邀请码、礼品码一起用")
			return
		}
		known, err := s.store.TeamsKnown()
		if err == nil && !known {
			err = store.ErrTeamUnknown
		}
		if err != nil {
			writeStoreErr(w, err)
			return
		}
	}
	if in.Gift != "" {
		// Before there are any codes a wrong one is no guess at anything.
		known, err := s.store.GiftsKnown()
		if err == nil && !known {
			err = store.ErrGiftUnknown
		}
		if err != nil {
			writeStoreErr(w, err)
			return
		}
	}
	var id string
	var version int64
	var resume func() (string, error)
	if in.Gift != "" {
		resume = func() (tenant string, err error) {
			id, version, err = s.store.ResumeGiftSignup(in)
			return id, err
		}
	}
	if !s.signup(w, r, in.Username, r.UserAgent(), resume, func() (tenant string, err error) {
		id, version, err = s.store.Register(in)
		return id, err
	}) {
		return
	}
	s.openSession(w, r, "tenant", id, version, "", false)
}

// signup limits registrations, the same for the website and the client: how often
// one place may try at all and guess at invitations, and how many users it may
// create.
//
// resume finds the user of a registration whose answer was lost, or answers "". That
// is no new user, so it works after the last one of the day as well.
func (s *Server) signup(w http.ResponseWriter, r *http.Request, username, agent string, resume, register func() (tenant string, err error)) bool {
	src := s.loginSource(r)
	guess, daily := "invite:"+src, "signup:"+src
	admit := func(key string, limit int64, window time.Duration) bool {
		wait, err := s.store.Hit(key, limit, window)
		if err != nil {
			writeStoreErr(w, err)
		} else if wait > 0 {
			if key == daily {
				_ = s.store.Unhit(guess)
			}
			tooMany(w, wait)
		}
		return err == nil && wait == 0
	}
	if !admit("signup-try:"+src, signupTries, time.Hour) || !admit(guess, inviteGuesses, time.Hour) {
		return false
	}
	var id string
	var err error
	if resume != nil {
		id, err = resume()
	}
	again := id != ""
	if !again && err == nil {
		if !admit(daily, dailySignups, 24*time.Hour) {
			return false
		}
		id, err = register()
		if resume != nil && store.IsGiftTaken(err) { // maybe by the first try, just now
			if user, failed := resume(); user != "" || failed != nil {
				id, err, again = user, failed, user != ""
			}
		}
		if err != nil || again { // only a new user is a signup
			_ = s.store.Unhit(daily)
		}
	}
	if !store.IsInviteError(err) { // only a wrong code is a guess
		_ = s.store.Unhit(guess)
	}
	if err != nil {
		writeStoreErr(w, err)
		return false
	}
	if again {
		_ = s.store.RecordAuth(username, "web", true, src, agent)
		return true
	}
	if code, n, err := s.store.RecentSignups(id, s.store.Now().Add(-time.Hour).Unix()); err == nil && code != "" && n > signupBurst {
		_ = s.store.Alert("signup_burst", code, "该邀请码 1 小时内注册了 "+strconv.Itoa(n)+" 人")
	}
	_ = s.store.RecordAuth(username, "register", true, src, agent)
	return true
}

// openSession replaces the browser's session and answers like a login.
func (s *Server) openSession(w http.ResponseWriter, r *http.Request, role, tenantID string, version int64, restricted string, verified bool) {
	if old, err := r.Cookie(sessionCookieName); err == nil && old.Value != "" {
		if err := s.endBrowserSession(s.sessionHash(old.Value)); err != nil {
			writeStoreErr(w, err)
			return
		}
	}
	raw := store.NewSecret()
	hash := s.sessionHash(raw)
	var err error
	switch {
	case tenantID == "":
		err = s.store.CreateSession(hash, role, "", 12*time.Hour)
	case role == "platform":
		err = s.store.CreateAdminTenantSession(hash, tenantID, version, 12*time.Hour)
	default:
		err = s.store.CreateTenantSession(hash, tenantID, version, 12*time.Hour)
	}
	if err == nil {
		err = s.store.DescribeSession(hash, s.loginSource(r), r.UserAgent(), restricted, verified)
	}
	var name string
	if err == nil {
		_, _, name, err = s.store.LookupSession(hash)
	}
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName, Value: raw, Path: "/", MaxAge: 12 * 3600,
		HttpOnly: true, Secure: s.secureRequest(r), SameSite: http.SameSiteStrictMode,
	})
	a := sessionIdentity(role, tenantID, name)
	a.info.Restricted = restricted
	s.handleMe(w, r, a)
}

func (s *Server) handlePassword(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		Old           string `json:"old"`
		New           string `json:"new"`
		LogoutDevices bool   `json:"logoutDevices"`
	}
	if !decodeStrictJSON(w, r, &in, "请填写原密码和新密码") {
		return
	}
	id, _ := a.identity()
	if id == "" {
		writeErr(w, http.StatusBadRequest, "管理密钥登录没有可修改的密码")
		return
	}
	// The old password is a guess like any other. The session names the user.
	key := "password:" + id
	wait, err := s.store.Hit(key, 5, 15*time.Minute)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if wait > 0 {
		tooMany(w, wait)
		return
	}
	if err = s.store.ChangePassword(id, a.session, in.Old, in.New); err != nil {
		var c *store.CodedError
		if !errors.As(err, &c) || c.Code != "wrong_password" {
			_ = s.store.Unhit(key)
		}
		writeStoreErr(w, err)
		return
	}
	_ = s.store.Unhit(key)
	left := 0
	if in.LogoutDevices {
		left = s.revokeAllDevices(id, "tenant:"+id, "用户修改密码并退出全部电脑")
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "devicesLeft": left})
}

// revokeAllDevices signs out every computer and returns how many it could not.
func (s *Server) revokeAllDevices(tenant, actor, reason string) int {
	ids, err := s.store.ListTenantActiveDevices(tenant)
	if err != nil {
		return -1
	}
	left := 0
	for _, id := range ids {
		if err := s.revokeDevice(id, "", reason, actor); err != nil {
			left++
		}
	}
	return left
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request, a authCtx) {
	id, _ := a.identity()
	if id == "" {
		writeJSON(w, http.StatusOK, map[string]any{"sessions": []any{}, "events": []any{}})
		return
	}
	sessions, events, err := s.store.AuthOverview(id, a.session)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": sessions, "events": events})
}

func (s *Server) handleEndSessions(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		Devices bool `json:"devices"`
	}
	if !decodeStrictJSON(w, r, &in, "请选择要退出的范围") {
		return
	}
	id, _ := a.identity()
	if id == "" {
		writeErr(w, http.StatusBadRequest, "管理密钥登录没有其他会话")
		return
	}
	if err := s.store.EndOtherSessions(id, a.session); err != nil {
		writeStoreErr(w, err)
		return
	}
	left := 0
	if in.Devices {
		left = s.revokeAllDevices(id, "tenant:"+id, "用户退出全部电脑")
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "devicesLeft": left})
}

// handleVerify proves the person again: the two-step code, or the key for a
// session that was opened with the key.
func (s *Server) handleVerify(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		Code string `json:"code"`
		Key  string `json:"key"`
	}
	if !decodeStrictJSON(w, r, &in, "请输入两步验证码") {
		return
	}
	limit := "verify:" + a.session
	wait, err := s.store.Hit(limit, 5, 5*time.Minute)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if wait > 0 {
		tooMany(w, wait)
		return
	}
	if a.selfTenantID == "" {
		if !s.isAdminKey(in.Key) {
			writeCode(w, http.StatusForbidden, "key_invalid", "管理密钥无效")
			return
		}
	} else if wait, err = s.store.CheckTOTP(a.selfTenantID, in.Code); wait > 0 {
		tooMany(w, wait)
		return
	} else if err != nil {
		writeStoreErr(w, err)
		return
	}
	if err = s.store.VerifySession(a.session); err != nil {
		writeStoreErr(w, err)
		return
	}
	_ = s.store.Unhit(limit)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleTOTPStart(w http.ResponseWriter, r *http.Request, a authCtx) {
	if a.info.Restricted != store.RestrictTOTP && !s.fresh(w, a) {
		return
	}
	if a.selfTenantID == "" {
		writeErr(w, http.StatusBadRequest, "请使用管理员账号登录后设置两步验证")
		return
	}
	seed, err := s.store.StartTOTP(a.selfTenantID, a.session)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	uri := "otpauth://totp/" + url.PathEscape("Oliver ACCTS:"+a.selfTenantName) + "?" + url.Values{"secret": {seed}, "issuer": {"Oliver ACCTS"}}.Encode()
	writeJSON(w, http.StatusOK, map[string]string{"secret": seed, "uri": uri})
}

func (s *Server) handleTOTPConfirm(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		Code string `json:"code"`
	}
	if !decodeStrictJSON(w, r, &in, "请输入两步验证码") {
		return
	}
	if a.info.Restricted != store.RestrictTOTP && !s.fresh(w, a) {
		return
	}
	if a.selfTenantID == "" {
		writeErr(w, http.StatusBadRequest, "请使用管理员账号登录后设置两步验证")
		return
	}
	limit := "verify:" + a.session
	if wait, err := s.store.Hit(limit, 5, 5*time.Minute); err != nil {
		writeStoreErr(w, err)
		return
	} else if wait > 0 {
		tooMany(w, wait)
		return
	}
	if err := s.store.ConfirmTOTP(a.selfTenantID, a.session, in.Code); err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleResetPassword(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		LogoutDevices bool `json:"logoutDevices"`
	}
	if !decodeStrictJSON(w, r, &in, "请确认是否同时退出全部电脑") {
		return
	}
	id := r.PathValue("id")
	temp, err := s.store.ResetPassword(id, a.actor())
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	left := 0
	if in.LogoutDevices {
		left = s.revokeAllDevices(id, a.actor(), "管理员重置密码")
	}
	writeJSON(w, http.StatusOK, map[string]any{"password": temp, "validHours": 24, "devicesLeft": left})
}

func (s *Server) handleResetTOTP(w http.ResponseWriter, r *http.Request, a authCtx) {
	if err := s.store.ChangeAdministrator(r.PathValue("id"), "reset", a.actor()); err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleAlerts(w http.ResponseWriter, r *http.Request, _ authCtx) {
	list, err := s.store.Alerts(200)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"alerts": list})
}

func (s *Server) handleAlertsSeen(w http.ResponseWriter, r *http.Request, _ authCtx) {
	var in struct {
		UpTo int64 `json:"upTo"`
	}
	if !decodeStrictJSON(w, r, &in, "请刷新告警列表") {
		return
	}
	if err := s.store.MarkAlertsSeen(in.UpTo); err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
