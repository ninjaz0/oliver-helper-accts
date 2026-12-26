package server

import (
	"net/http"
	"strconv"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func (s *Server) handleAdminAnnouncements(w http.ResponseWriter, r *http.Request, a authCtx) {
	if r.Method == http.MethodPost {
		var in struct {
			Action string `json:"action"`
			store.AnnouncementInput
		}
		if !decodeJSON(w, r, &in, 32768) {
			return
		}
		if in.Action != "withdraw" && !s.fresh(w, a) {
			return
		}
		if err := s.store.ChangeAnnouncement(in.Action, in.AnnouncementInput, a.actor()); err != nil {
			writeStoreErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
		return
	}
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	rows, err := s.store.AdminAnnouncements(max(0, offset))
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"items": rows[:min(50, len(rows))], "more": len(rows) > 50, "serverTime": s.store.Now().UTC()})
}

func (s *Server) handleAnnouncements(w http.ResponseWriter, r *http.Request, a authCtx) {
	if a.tenantID == "" {
		writeStoreErr(w, store.ErrForbidden)
		return
	}
	s.recipientAnnouncements(w, r, a.tenantID)
}

func (s *Server) handleDeviceAnnouncements(w http.ResponseWriter, r *http.Request) {
	dev, ok := s.requireDevice(w, r)
	if !ok {
		return
	}
	s.recipientAnnouncements(w, r, dev.TenantID)
}

func (s *Server) recipientAnnouncements(w http.ResponseWriter, r *http.Request, tenant string) {
	if r.Method == http.MethodPost {
		var in struct {
			ID       string `json:"id"`
			Revision int64  `json:"revision"`
		}
		if !decodeJSON(w, r, &in, 1024) {
			return
		}
		if err := s.store.ReadAnnouncement(tenant, in.ID, in.Revision); err != nil {
			writeStoreErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
		return
	}
	id := r.URL.Query().Get("id")
	rows, err := s.store.ReceivedAnnouncements(tenant, id)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if id != "" && len(rows) == 0 {
		writeStoreErr(w, store.ErrNotFound)
		return
	}
	writeJSON(w, 200, map[string]any{"items": rows, "serverTime": s.store.Now().UTC()})
}
