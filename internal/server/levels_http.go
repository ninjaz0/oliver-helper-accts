package server

import (
	"net/http"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func (s *Server) handleLevelSeen(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		Rank int `json:"rank"`
	}
	if !decodeStrictJSON(w, r, &in, "请刷新页面") {
		return
	}
	reply(w, map[string]bool{"ok": true}, s.store.SeenLevel(a.tenantID, in.Rank))
}

func (s *Server) handleLevels(w http.ResponseWriter, _ *http.Request, _ authCtx) {
	v, err := s.store.Levels()
	reply(w, v, err)
}

func (s *Server) handleLevelsOpen(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		Open int64 `json:"open"`
	}
	if !decodeStrictJSON(w, r, &in, "请选择对谁开放") {
		return
	}
	reply(w, map[string]bool{"ok": true}, s.store.OpenLevels(in.Open, a.actor()))
}

func (s *Server) handleLevelsSave(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		Levels  []store.Level `json:"levels"`
		Version int64         `json:"version"`
		// Keep leaves everybody the level they have.
		Keep bool `json:"keep"`
	}
	if !decodeStrictJSON(w, r, &in, "请检查等级") {
		return
	}
	reply(w, map[string]bool{"ok": true}, s.store.SaveLevels(in.Levels, in.Version, in.Keep, a.actor()))
}

func (s *Server) handleLevelPrices(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		store.LevelPricing
		Levels int64 `json:"levels"` // the version of LevelAdmin
	}
	if !decodeStrictJSON(w, r, &in, "请检查会员价") {
		return
	}
	in.ID = r.PathValue("id")
	reply(w, map[string]bool{"ok": true}, s.store.SaveLevelPrices(in.LevelPricing, in.Levels, a.actor()))
}

func (s *Server) handleUserLevel(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		AtLeast int `json:"atLeast"`
	}
	if !decodeStrictJSON(w, r, &in, "请选择等级") {
		return
	}
	reply(w, map[string]bool{"ok": true}, s.store.SetUserLevel(r.PathValue("id"), in.AtLeast, a.actor()))
}
