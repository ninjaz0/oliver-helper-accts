package server

import (
	"net/http"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func (s *Server) registerTeamRoutes(mux *http.ServeMux, user func(func(http.ResponseWriter, *http.Request, authCtx)) http.HandlerFunc) {
	// For somebody who has a link and no account yet.
	mux.HandleFunc("POST /api/team/look", s.handleTeamCover)

	mux.HandleFunc("GET /api/shop/teams", user(s.handleTeams))
	mux.HandleFunc("POST /api/shop/teams", user(s.handleTeamJoin))
	mux.HandleFunc("POST /api/shop/teams/look", user(s.handleTeamLook))
	mux.HandleFunc("POST /api/shop/teams/{id}/leave", user(s.handleTeamLeave))

	mux.HandleFunc("GET /api/admin/shop/teams", s.requireAuth(true, s.handleTeamAdmin))
	mux.HandleFunc("GET /api/admin/shop/teams/list", s.requireAuth(true, s.handleTeamList))
	mux.HandleFunc("PUT /api/admin/shop/teams/open", s.requireFresh(s.handleTeamsOpen))
	mux.HandleFunc("PUT /api/admin/shop/teams/offers/{id}", s.requireFresh(s.handleTeamOffer))
	mux.HandleFunc("POST /api/admin/shop/teams/{id}/end", s.requireFresh(s.handleTeamEnd))
}

// teamGuess looks for a team under the limits for wrong codes, see guess.
func (s *Server) teamGuess(w http.ResponseWriter, r *http.Request, tenant string) {
	var in struct {
		Code string `json:"code"`
	}
	if !decodeStrictJSON(w, r, &in, "拼团链接不对，请让朋友重新发一次") {
		return
	}
	known, err := s.store.TeamsKnown()
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	s.guess(w, []string{"invite:" + s.loginSource(r)}, known, tenant, func() (any, error) {
		if tenant == "" {
			return s.store.CoverOfTeam(in.Code)
		}
		return s.store.LookTeam(tenant, in.Code)
	})
}

func (s *Server) handleTeamCover(w http.ResponseWriter, r *http.Request) { s.teamGuess(w, r, "") }

func (s *Server) handleTeamLook(w http.ResponseWriter, r *http.Request, a authCtx) {
	s.teamGuess(w, r, a.tenantID)
}

func (s *Server) handleTeams(w http.ResponseWriter, _ *http.Request, a authCtx) {
	list, err := s.store.Teams(a.tenantID)
	reply(w, map[string]any{"teams": list}, err)
}

// handleTeamJoin pays for a place from the balance: in the team with this code, or in
// a new one. Paying with Alipay goes through handleTopupCreate.
func (s *Server) handleTeamJoin(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		ProductID string          `json:"productId"`
		Code      string          `json:"code"`
		Offer     int64           `json:"offer"`
		Price     int64           `json:"price"`
		Idem      string          `json:"idem"`
		Seen      *store.SeenShop `json:"seen"`
	}
	if !decodeStrictJSON(w, r, &in, "请重新选择商品") {
		return
	}
	if !s.admit(w, "下单过于频繁，请稍后再试", usageQuota{"order:" + a.tenantID, 10, time.Minute}) {
		return
	}
	buy := &store.OrderRequest{ProductID: in.ProductID, Price: in.Price, Seen: in.Seen, Team: &store.TeamClaim{Code: in.Code, Offer: in.Offer}}
	v, err := s.checkout(r.Context(), store.Buyer{Tenant: a.tenantID}, store.Checkout{Idem: in.Idem, Buy: buy})
	if err == nil && v.Team == nil {
		err = errPaymentArrived
	}
	reply(w, v.Team, err)
}

func (s *Server) handleTeamLeave(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		Seat string `json:"seat"`
	}
	if !decodeStrictJSON(w, r, &in, "请刷新页面") {
		return
	}
	reply(w, map[string]bool{"ok": true}, s.store.LeaveTeam(r.PathValue("id"), in.Seat, a.tenantID))
}

// ---------- for the administrator ----------

func (s *Server) handleTeamAdmin(w http.ResponseWriter, _ *http.Request, _ authCtx) {
	v, err := s.store.TeamAdmin()
	reply(w, v, err)
}

func (s *Server) handleTeamList(w http.ResponseWriter, r *http.Request, _ authCtx) {
	before, limit := pageArgs(r)
	list, err := s.store.TeamList(r.URL.Query().Get("status"), before, limit)
	reply(w, map[string]any{"teams": list}, err)
}

func (s *Server) handleTeamsOpen(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		Open    *int64 `json:"open"`
		Version *int64 `json:"version"`
	}
	if !decodeStrictJSON(w, r, &in, "请选择对谁开放") || !complete(w, in.Open != nil && in.Version != nil) {
		return
	}
	reply(w, map[string]bool{"ok": true}, s.store.OpenTeams(*in.Open, *in.Version, a.actor()))
}

func (s *Server) handleTeamOffer(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		Active  *bool  `json:"active"`
		Price   *int64 `json:"price"`
		Need    *int64 `json:"need"`
		Hours   *int64 `json:"hours"`
		Total   *int64 `json:"total"`
		Version *int64 `json:"version"`
	}
	if !decodeStrictJSON(w, r, &in, "请检查拼团设置") || !complete(w, in.Active != nil && in.Price != nil && in.Need != nil && in.Hours != nil && in.Total != nil && in.Version != nil) {
		return
	}
	err := s.store.SaveTeamOffer(r.PathValue("id"), store.TeamOfferInput{Active: *in.Active, Price: *in.Price, Need: *in.Need, Hours: *in.Hours, Total: *in.Total}, *in.Version, a.actor())
	reply(w, map[string]bool{"ok": true}, err)
}

func (s *Server) handleTeamEnd(w http.ResponseWriter, r *http.Request, a authCtx) {
	reply(w, map[string]bool{"ok": true}, s.store.EndTeam(r.PathValue("id"), a.actor()))
}
