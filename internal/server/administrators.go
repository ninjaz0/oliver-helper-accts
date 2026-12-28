package server

import (
	"encoding/binary"
	"net/http"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func (s *Server) registerAdministratorRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/auth/console", s.consoleOptions)
	mux.HandleFunc("POST /api/auth/passkey/options", s.discoverPasskey)
	mux.HandleFunc("POST /api/auth/passkey/login", s.loginPasskey)
	mux.HandleFunc("GET /api/admin/methods", s.requireAuth(true, s.methods))
	mux.HandleFunc("POST /api/admin/passkeys/{purpose}/options", s.requireAuth(true, s.keyOptions))
	mux.HandleFunc("POST /api/admin/passkeys/{purpose}/finish", s.requireAuth(true, s.keyFinish))
	mux.HandleFunc("POST /api/admin/passkeys/edit", s.requireFresh(s.editPasskey))
	mux.HandleFunc("GET /api/admin/administrators", s.requireAuth(true, s.listAdministrators))
	mux.HandleFunc("POST /api/admin/administrators", s.requireFresh(s.createAdministrator))
	mux.HandleFunc("POST /api/admin/administrators/{id}/{action}", s.requireFresh(s.changeAdministrator))
}

func (s *Server) consoleOptions(w http.ResponseWriter, r *http.Request) {
	ready, err := s.store.HasAdministrator()
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	rp, _ := s.relyingParty(r)
	writeJSON(w, 200, map[string]any{"bootstrap": !ready, "origin": rp.Origin})
}
func (s *Server) listAdministrators(w http.ResponseWriter, r *http.Request, a authCtx) {
	list, err := s.store.Administrators()
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	former, err := s.store.FormerAdministrators()
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"items": list, "former": former})
}
func (s *Server) createAdministrator(w http.ResponseWriter, r *http.Request, a authCtx) {
	var body struct{ Name, Username string }
	if !decodeStrictJSON(w, r, &body, "请填写名字和账号") {
		return
	}
	id, password, err := s.store.CreateAdministrator(body.Name, body.Username, a.actor())
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"id": id, "password": password, "validHours": 24})
}
func (s *Server) changeAdministrator(w http.ResponseWriter, r *http.Request, a authCtx) {
	id, action := r.PathValue("id"), r.PathValue("action")
	if action == "resume" {
		password, err := s.store.ResumeAdministrator(id, a.actor())
		if err != nil {
			writeStoreErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"password": password, "validHours": 24})
		return
	}
	change, err := s.store.ChangeAdministratorWithSync(id, action, a.actor())
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if action == "reset" {
		writeJSON(w, 200, map[string]bool{"ok": true})
		return
	}
	s.finishTenantChange(w, id, change.Devices, change.Suspended)
}

func (s *Server) ownMethods(w http.ResponseWriter, a authCtx) (store.LoginMethods, bool) {
	if a.selfTenantID == "" {
		writeErr(w, 403, "请使用管理员账号登录")
		return store.LoginMethods{}, false
	}
	m, err := s.store.LoginMethods(a.selfTenantID)
	if err != nil {
		writeStoreErr(w, err)
		return m, false
	}
	return m, true
}
func (s *Server) methods(w http.ResponseWriter, r *http.Request, a authCtx) {
	if m, ok := s.ownMethods(w, a); ok {
		writeJSON(w, 200, m)
	}
}
func (s *Server) editPasskey(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		ID, Label string
		Remove    bool
	}
	if !decodeStrictJSON(w, r, &in, "请选择通行密钥") {
		return
	}
	if err := s.store.EditPasskey(a.selfTenantID, a.session, in.ID, in.Label, in.Remove); err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) keyLimit(w http.ResponseWriter, key string, n int64) bool {
	wait, err := s.store.Hit(key, n, 5*time.Minute)
	if err != nil {
		writeStoreErr(w, err)
		return false
	}
	if wait > 0 {
		tooMany(w, wait)
		return false
	}
	return true
}

func (s *Server) newPrompt(w http.ResponseWriter, r *http.Request, purpose string, a authCtx, m store.LoginMethods) map[string]any {
	rp, ok := s.relyingParty(r)
	if !ok {
		writeErr(w, 403, "此网址暂不支持通行密钥")
		return nil
	}
	src := s.loginSource(r)
	bucket := "passkey-options:" + src
	if purpose != "login" {
		bucket = "passkey-member:" + a.selfTenantID
	}
	fallback := purpose == "password" && m.TOTP
	wait, err := s.store.Hit(bucket, 60, 5*time.Minute)
	if err != nil || wait > 0 {
		if !fallback {
			if err != nil {
				writeStoreErr(w, err)
			} else {
				tooMany(w, wait)
			}
		}
		return nil
	}
	v := ceremony{Purpose: purpose, Session: a.session, Tenant: a.selfTenantID, Version: m.Version, Challenge: store.NewSecret(), RP: rp}
	attempt := s.ceremonies.issue(v, s.store.Now())
	if attempt == "" {
		if !fallback {
			tooMany(w, 60)
		}
		return nil
	}
	ids := []string{}
	for _, k := range m.Keys {
		ids = append(ids, k.ID)
	}
	out := map[string]any{"attempt": attempt, "challenge": v.Challenge, "rpId": rp.ID, "ids": ids}
	if purpose == "create" {
		out["user"] = map[string]string{"id": web64.EncodeToString([]byte(a.selfTenantID)), "name": m.Username, "displayName": a.selfTenantName}
	}
	return out
}
func (s *Server) discoverPasskey(w http.ResponseWriter, r *http.Request) {
	if out := s.newPrompt(w, r, "login", authCtx{}, store.LoginMethods{}); out != nil {
		writeJSON(w, 200, out)
	}
}
func (s *Server) canPrompt(w http.ResponseWriter, r *http.Request, a authCtx) bool {
	switch r.PathValue("purpose") {
	case "create":
		if a.info.Restricted != store.RestrictPassword {
			return a.info.Restricted == store.RestrictTOTP || s.fresh(w, a)
		}
	case "verify":
		if a.info.Restricted == "" {
			return true
		}
	}
	writeErr(w, 403, "请先完成登录设置")
	return false
}
func (s *Server) keyOptions(w http.ResponseWriter, r *http.Request, a authCtx) {
	if !s.canPrompt(w, r, a) {
		return
	}
	m, ok := s.ownMethods(w, a)
	if !ok {
		return
	}
	if r.PathValue("purpose") == "create" && len(m.Keys) >= 10 {
		writeErr(w, 409, "已添加 10 个通行密钥，请先删除一个")
		return
	}
	if out := s.newPrompt(w, r, r.PathValue("purpose"), a, m); out != nil {
		writeJSON(w, 200, out)
	}
}
func (s *Server) keyFinish(w http.ResponseWriter, r *http.Request, a authCtx) {
	if !s.canPrompt(w, r, a) {
		return
	}
	s.finishPrompt(w, r, a, r.PathValue("purpose"))
}
func (s *Server) loginPasskey(w http.ResponseWriter, r *http.Request) {
	s.finishPrompt(w, r, authCtx{}, "login")
}
func (s *Server) finishPrompt(w http.ResponseWriter, r *http.Request, a authCtx, purpose string) {
	var in webCredential
	if !decodeStrictJSON(w, r, &in, "请重新使用通行密钥") {
		return
	}
	source := s.loginSource(r)
	limit, n := "passkey-login:"+source, int64(30)
	if purpose != "login" {
		limit, n = "verify:"+a.session, 5
	}
	if !s.keyLimit(w, limit, n) {
		return
	}
	fail := func() { writeCode(w, 403, "passkey_invalid", "通行密钥验证失败，请重试") }
	v, ok := s.ceremonies.take(in.Attempt, s.store.Now())
	rp, valid := s.relyingParty(r)
	if !ok || !valid || v.RP != rp || v.Session != a.session || v.Purpose != purpose && !(purpose == "login" && v.Purpose == "password") || purpose != "login" && (v.Tenant != a.selfTenantID || a.selfTenantID == "") {
		fail()
		return
	}
	auth, client, ok := v.check(in)
	if !ok {
		fail()
		return
	}
	counter := binary.BigEndian.Uint32(auth[33:37])
	if purpose == "create" {
		if err := s.store.AddPasskey(v.Tenant, a.session, in.ID, in.Label, decodeWeb(in.PublicKey), counter); err != nil {
			writeStoreErr(w, err)
			return
		}
		_ = s.store.Unhit(limit)
		writeJSON(w, 200, map[string]bool{"ok": true})
		return
	}
	owner, err := s.store.PasskeyOwner(in.ID)
	if err != nil || !v.verify(in, owner, auth, client) || s.store.UsePasskey(owner, in.ID, counter) != nil {
		fail()
		return
	}
	_ = s.store.Unhit(limit)
	if purpose == "verify" {
		if err = s.store.VerifySession(a.session); err != nil {
			writeStoreErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
		return
	}
	temporary, err := s.store.MustChangePassword(owner.ID)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	restricted := ""
	if temporary {
		restricted = store.RestrictPassword
	}
	if v.Purpose == "password" {
		if err = s.store.LoginSucceeded(owner.Username, source, true); err != nil {
			writeStoreErr(w, err)
			return
		}
	}
	_ = s.store.RecordAuth(owner.Username, "web", true, source, r.UserAgent())
	s.openSession(w, r, "platform", owner.ID, owner.Version, restricted, true)
}
