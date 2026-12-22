package server

import (
	"net/http"
	"strconv"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func (s *Server) handleAccountDeletionPreview(w http.ResponseWriter, r *http.Request, _ authCtx) {
	w.Header().Set("Cache-Control", "no-store")
	result, err := s.store.PreviewAccountDeletion(r.PathValue("id"))
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleAccountDeletion(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in store.DeletionInput
	if !decodeStrictJSON(w, r, &in, "请重新预览并确认删除信息") {
		return
	}
	result, err := s.store.ConfirmAccountDeletion(r.PathValue("id"), platformActor(a), in)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if !result.Replayed {
		s.afterDeletion(result.ID)
		s.notifyDeletion(result)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleDeletedAccounts(w http.ResponseWriter, r *http.Request, _ authCtx) {
	w.Header().Set("Cache-Control", "no-store")
	query := r.URL.Query()
	offset, limit := 0, 25
	var err error
	if query.Has("offset") {
		offset, err = strconv.Atoi(query.Get("offset"))
	}
	if err == nil && query.Has("limit") {
		limit, err = strconv.Atoi(query.Get("limit"))
	}
	if err != nil || offset < 0 || limit < 1 || limit > 100 {
		writeErr(w, http.StatusBadRequest, "页码或每页数量无效")
		return
	}
	filter := query.Get("attention")
	if filter != "" && filter != "0" && filter != "1" {
		writeErr(w, http.StatusBadRequest, "筛选条件无效")
		return
	}
	page, err := s.store.ListAccountDeletions(offset, limit, filter == "1")
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) afterDeletion(id string) {
	s.flows.cancelAccount(id)
	if s.coord != nil {
		s.coord.WakeRevocations()
	}
}

// Messages contain no admin-only explanation. A standby-only change must
// never close the unrelated login the device is actually using.
func (s *Server) notifyDeletion(r store.AccountDeletion) {
	if s.hub == nil {
		return
	}
	for _, u := range r.Users {
		for _, d := range u.Devices {
			switch d.Status {
			case store.GrantStatusActive, store.GrantStatusReturning:
				kind := "wipe"
				if d.Kind == store.GrantLease && d.Cleanup == "awaiting_return" {
					kind = "lease_return"
				}
				s.hub.Send(d.ID, hub.ServerMessage{Type: kind, GrantID: d.GrantID, AccountID: r.ID, Reason: "此账号已被管理员移除"})
			case store.GrantStatusStandby:
				s.hub.Send(d.ID, hub.ServerMessage{Type: "grants_updated"})
			}
		}
		if s.coord != nil && (r.Kind == store.UserKindExclusive || u.Bound) {
			s.coord.NotifyTenantDevices(u.TenantID)
		}
	}
}
