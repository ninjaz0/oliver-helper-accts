package server

import (
	"context"
	"log"
	"net/http"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/badges"
)

// One consumer, independent of ingest, home and shop. A cancelled batch
// leaves the previous snapshot intact. The next pass retries failed tenants.
func (s *Server) RunBadges(ctx context.Context) {
	if s.usageStore == nil {
		return
	}
	timer := time.NewTimer(0)
	defer timer.Stop()
	after := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-s.badgeWake:
		}
		ids, err := s.store.BadgeBatch(ctx, after)
		if err != nil && ctx.Err() == nil {
			log.Print("读取待更新徽章失败")
		}
		for _, id := range ids {
			if ctx.Err() != nil {
				return
			}
			task, cancel := context.WithTimeout(ctx, 3*time.Second)
			days, err := s.usageStore.BadgeDays(task, id, s.store.Now())
			if err == nil {
				err = s.store.SaveBadges(task, id, badges.Usage(days))
			}
			cancel()
			if err != nil && ctx.Err() == nil {
				log.Print("更新徽章失败，下轮重试")
			}
			after = id
		}
		if len(ids) > 0 {
			timer.Reset(time.Second)
		} else {
			after = ""
			timer.Reset(15 * time.Second)
		}
	}
}

func (s *Server) wakeBadges() {
	select {
	case s.badgeWake <- struct{}{}:
	default:
	}
}

func (s *Server) registerBadgeRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/admin/badges", s.requireAuth(true, s.handleBadgeMode))
	mux.HandleFunc("PUT /api/admin/badges", s.requireAuth(true, s.handleBadgeMode))
	mux.HandleFunc("GET /api/badges", s.requireAuth(false, s.handleBadges))
	mux.HandleFunc("POST /api/badges/claim", s.requireAuth(false, s.handleBadges))
	mux.HandleFunc("PUT /api/badges/notifications", s.requireAuth(false, s.handleBadges))
}

func (s *Server) handleBadgeMode(w http.ResponseWriter, r *http.Request, a authCtx) {
	var body struct {
		Mode string `json:"mode"`
	}
	var err error
	if r.Method == http.MethodPut {
		if !decodeJSON(w, r, &body, 1024) {
			return
		}
		err = s.store.SetBadgeMode(body.Mode, a.actor())
		if err == nil {
			s.wakeBadges()
		}
	} else {
		body.Mode, err = s.store.BadgeMode()
	}
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, body)
}

func (s *Server) handleBadges(w http.ResponseWriter, r *http.Request, a authCtx) {
	if a.role != "tenant" || a.tenantID == "" || r.URL.Query().Has("tenantId") {
		writeErr(w, 403, "只能查看本人的徽章")
		return
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		album, err := s.store.Badges(a.tenantID)
		if err != nil {
			writeStoreErr(w, err)
			return
		}
		if album.Enabled && !album.Ready {
			if s.usageStore == nil {
				writeErr(w, 503, "暂时无法加载徽章")
				return
			}
			s.wakeBadges()
		}
		writeJSON(w, 200, album)
		return
	}
	var body struct {
		Notify *bool `json:"notify"`
	}
	if r.Method == http.MethodPut {
		if !decodeJSON(w, r, &body, 1024) {
			return
		}
		if body.Notify == nil {
			writeErr(w, 400, "请选择是否提醒")
			return
		}
	}
	ids, err := s.store.UpdateBadgeNotifications(a.tenantID, body.Notify)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ids": ids})
}
