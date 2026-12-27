package server

import (
	"net/http"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func (s *Server) handleInviteSeen(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		Kind  *string `json:"kind"`
		Steps []int   `json:"steps"`
	}
	if !decodeStrictJSON(w, r, &in, "请刷新页面") || !complete(w, in.Kind != nil && len(in.Steps) > 0) {
		return
	}
	reply(w, map[string]bool{"ok": true}, s.store.SeenInvite(a.tenantID, *in.Kind, in.Steps))
}

func (s *Server) handleInviteGoals(w http.ResponseWriter, _ *http.Request, _ authCtx) {
	v, err := s.store.InviteGoals()
	reply(w, v, err)
}

// inviteGoalBody has to say everything. Only a 0 that is there empties a step.
type inviteGoalBody struct {
	Open  *int64 `json:"open"`
	Min   *int64 `json:"min"`
	Steps []struct {
		Need   *int64 `json:"need"`
		Amount *int64 `json:"amount"`
	} `json:"steps"`
	Version *int64 `json:"version"` // of InviteAdmin
}

func (b inviteGoalBody) input() (in store.InviteGoalInput, there bool) {
	if b.Open == nil || b.Min == nil || b.Version == nil || len(b.Steps) != len(in.Steps) {
		return in, false
	}
	in.Open, in.Min = *b.Open, *b.Min
	for i, step := range b.Steps {
		if step.Need == nil || step.Amount == nil {
			return in, false
		}
		in.Steps[i] = store.InviteStep{Need: *step.Need, Amount: *step.Amount}
	}
	return in, true
}

// handleInviteGoalTry says what saving would pay at once. It changes nothing, so it
// needs no fresh sign-in.
func (s *Server) handleInviteGoalTry(w http.ResponseWriter, r *http.Request, _ authCtx) {
	var body inviteGoalBody
	if !decodeStrictJSON(w, r, &body, "请检查邀请奖励") {
		return
	}
	in, there := body.input()
	if !complete(w, there) {
		return
	}
	due, err := s.store.TryInviteGoal(in, *body.Version)
	reply(w, due, err)
}

func (s *Server) handleInviteGoalSave(w http.ResponseWriter, r *http.Request, a authCtx) {
	var body struct {
		inviteGoalBody
		// What the administrator has seen that this pays at once.
		Due *struct {
			People *int64 `json:"people"`
			Amount *int64 `json:"amount"`
		} `json:"due"`
	}
	if !decodeStrictJSON(w, r, &body, "请检查邀请奖励") {
		return
	}
	in, there := body.input()
	if !complete(w, there && body.Due != nil && body.Due.People != nil && body.Due.Amount != nil) {
		return
	}
	reply(w, map[string]bool{"ok": true}, s.store.SaveInviteGoal(in, *body.Version, store.InviteDue{People: *body.Due.People, Amount: *body.Due.Amount}, a.actor()))
}
