package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/budget"
)

// Only two fixed public GETs. Neither the admin request nor any installation,
// credential, account or usage data is forwarded to the public sources.
func publicBudgetData(ctx context.Context, client *http.Client, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json, text/plain")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("公开数据请求返回 HTTP %d", resp.StatusCode)
	}
	const limit = 2 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if len(body) > limit {
		return nil, errors.New("公开数据响应过大")
	}
	return body, nil
}

var errRadarBusy = errors.New("周额度正在刷新或刚刚刷新过，请稍后重试")

type priceConflict struct {
	Required int `json:"required"`
	Public   int `json:"public"`
}

func (e *priceConflict) Error() string {
	return fmt.Sprintf("周额度要求价表 v%d，公开价表为 v%d", e.Required, e.Public)
}

func (s *Server) refreshRadar(ctx context.Context) error {
	if !s.radarMu.TryLock() {
		return errRadarBusy
	}
	defer s.radarMu.Unlock()
	if time.Since(s.radarAttempt) < 30*time.Second {
		return errRadarBusy
	}
	s.radarAttempt = time.Now()
	body, err := publicBudgetData(ctx, s.radarClient, budget.RadarURL)
	if err != nil {
		return err
	}
	r, err := budget.ParseRadar(body, s.store.Now())
	if err != nil {
		return err
	}
	var version int
	for _, q := range r.Quotes {
		version = max(version, q.PriceVersion)
	}
	cached, err := s.store.BudgetPrices(version)
	if err != nil {
		return err
	}
	var book *budget.PriceBook
	if cached == nil {
		raw, err := publicBudgetData(ctx, s.radarClient, budget.PriceURL)
		if err != nil {
			return err
		}
		book, err = budget.ParsePrices(raw)
		if err != nil {
			return err
		}
		if book.Version != version {
			return &priceConflict{Required: version, Public: book.Version}
		}
	}
	if err := s.store.SaveBudgetRadar(r, book); err != nil {
		return err
	}
	s.signalBudget()
	return nil
}

func (s *Server) RunBudgetRadar(ctx context.Context) {
	if !s.usageOn || s.usageStore == nil {
		return
	}
	for ctx.Err() == nil {
		delay := 30 * time.Minute
		if err := s.refreshRadar(ctx); err != nil && ctx.Err() == nil && !errors.Is(err, errRadarBusy) {
			log.Printf("CodexRadar 周额度刷新失败，保留尚有效的读数: %v", err)
			delay = 5 * time.Minute
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

func (s *Server) handleRadarRefresh(w http.ResponseWriter, r *http.Request, a authCtx) {
	if !s.usageOn || s.usageStore == nil {
		writeErr(w, 503, "用量采集未启用")
		return
	}
	if err := s.refreshRadar(r.Context()); err != nil {
		if errors.Is(err, errRadarBusy) {
			writeErr(w, 429, err.Error())
			return
		}
		var conflict *priceConflict
		if errors.As(err, &conflict) {
			writeJSON(w, 502, map[string]any{"code": "price_version_conflict", "error": conflict.Error(), "details": conflict})
			return
		}
		log.Printf("手动刷新 CodexRadar 周额度失败: %v", err)
		writeErr(w, 502, "暂时无法核对 CodexRadar 周额度和价表，已保留原有数据")
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}
