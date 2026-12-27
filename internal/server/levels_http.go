package server

import (
	"net/http"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func (s *Server) handleLevelSeen(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		Rank *int `json:"rank"`
	}
	if !decodeStrictJSON(w, r, &in, "请刷新页面") || !complete(w, in.Rank != nil) {
		return
	}
	reply(w, map[string]bool{"ok": true}, s.store.SeenLevel(a.tenantID, *in.Rank))
}

func (s *Server) handleLevels(w http.ResponseWriter, _ *http.Request, _ authCtx) {
	v, err := s.store.Levels()
	reply(w, v, err)
}

// complete refuses a request that leaves something out. A price or a switch that
// is not mentioned must never count as 0.
func complete(w http.ResponseWriter, there bool) bool {
	if !there {
		writeErr(w, http.StatusBadRequest, "请求不完整，请刷新页面后重试")
	}
	return there
}

func (s *Server) handleLevelsOpen(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		Open    *int64 `json:"open"`
		Version *int64 `json:"version"` // of LevelAdmin, as in the others
	}
	if !decodeStrictJSON(w, r, &in, "请选择对谁开放") || !complete(w, in.Open != nil && in.Version != nil) {
		return
	}
	reply(w, map[string]bool{"ok": true}, s.store.OpenLevels(*in.Open, *in.Version, a.actor()))
}

func (s *Server) handleLevelsSave(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		Levels []struct {
			Rank  *int    `json:"rank"`
			Name  *string `json:"name"`
			Spent *int64  `json:"spent"`
		} `json:"levels"`
		Version *int64 `json:"version"`
		// Keep leaves everybody the level they have.
		Keep *bool `json:"keep"`
	}
	if !decodeStrictJSON(w, r, &in, "请检查等级") || !complete(w, in.Version != nil && in.Keep != nil) {
		return
	}
	var levels []store.Level
	for _, l := range in.Levels {
		if !complete(w, l.Rank != nil && l.Name != nil && l.Spent != nil) {
			return
		}
		levels = append(levels, store.Level{Rank: *l.Rank, Name: *l.Name, Spent: *l.Spent})
	}
	reply(w, map[string]bool{"ok": true}, s.store.SaveLevels(levels, *in.Version, *in.Keep, a.actor()))
}

func (s *Server) handleLevelPrices(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		Version *int64   `json:"version"` // of the product
		Prices  []*int64 `json:"prices"`  // one for each level, 0 for none
		Floor   *int64   `json:"floor"`   // 0 for none
		Levels  *int64   `json:"levels"`  // the version of LevelAdmin
	}
	if !decodeStrictJSON(w, r, &in, "请检查会员价") {
		return
	}
	p := store.LevelPricing{ID: r.PathValue("id")}
	if !complete(w, in.Version != nil && in.Floor != nil && in.Levels != nil && len(in.Prices) == len(p.Prices)) {
		return
	}
	for i, price := range in.Prices {
		if !complete(w, price != nil) {
			return
		}
		p.Prices[i] = *price
	}
	p.Version, p.Floor = *in.Version, *in.Floor
	reply(w, map[string]bool{"ok": true}, s.store.SaveLevelPrices(p, *in.Levels, a.actor()))
}

func (s *Server) handleUserLevel(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		AtLeast *int   `json:"atLeast"`
		Version *int64 `json:"version"`
	}
	if !decodeStrictJSON(w, r, &in, "请选择等级") || !complete(w, in.AtLeast != nil && in.Version != nil) {
		return
	}
	reply(w, map[string]bool{"ok": true}, s.store.SetUserLevel(r.PathValue("id"), *in.AtLeast, *in.Version, a.actor()))
}
