package server

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	status "github.com/ninjaz0/oliver-helper-accts/internal/openaistatus"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

type banner struct {
	ID          string    `json:"id"`
	Revision    int64     `json:"revision"`
	Kind        string    `json:"kind"`
	Level       string    `json:"level"`
	Text        string    `json:"text"`
	Compact     string    `json:"compactText"`
	Action      string    `json:"action"`
	Dismissible bool      `json:"dismissible"`
	Expires     time.Time `json:"expiresAt"`
}
type bannerState struct {
	AnnouncementsVersion string           `json:"announcementsVersion,omitempty"`
	HasAnnouncements     bool             `json:"hasAnnouncements,omitempty"`
	MoreAnnouncements    int              `json:"moreAnnouncements,omitempty"`
	Banners              []banner         `json:"banners,omitempty"`
	OpenAIStatus         *status.Incident `json:"openaiStatus,omitempty"`
}

// One worker, one immutable snapshot per successful read. Neither upstream
// requests nor settings writes hold the lock used by state readers.
type incidentMonitor struct {
	mu         sync.Mutex
	write      sync.Mutex
	settings   store.StatusSettings
	result     status.Result
	problem    string
	next       time.Time
	failures   int
	generation int
	wake       chan struct{}
	client     *http.Client
}

func newIncidentMonitor(st *store.Store, rec *ErrorRecorder) *incidentMonitor {
	cfg, err := st.StatusSettings()
	if err != nil {
		rec.Record(context.Background(), "error", "openai_status", "读取故障提醒设置失败", nil)
		cfg = store.StatusSettings{Audience: "off"}
	}
	return &incidentMonitor{settings: cfg, client: status.Client(), wake: make(chan struct{}, 1)}
}

func (m *incidentMonitor) visible(now time.Time) (*status.Incident, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg := m.settings
	if cfg.Audience != "all" && cfg.Audience != "insiders" {
		return nil, "off"
	}
	if v := cfg.Manual; v != nil && now.Before(v.Expires) {
		text := "管理员提醒，" + v.Text
		return &status.Incident{ID: v.ID, Scope: v.Scope, Components: []string{}, Level: v.Level, Source: "manual", Text: text, Compact: text, Updated: v.Updated, Expires: v.Expires}, cfg.Audience
	}
	for _, v := range m.result.Incidents {
		if now.Before(v.Expires) && !slices.Contains(cfg.Hidden, v.ID) {
			return &v, cfg.Audience
		}
	}
	return nil, cfg.Audience
}

func (s *Server) bannersFor(tenant string) bannerState {
	var out bannerState
	if tenant == "" {
		return out
	}
	out = s.incidentBanner(tenant)
	// An optional notice must never block account state or suppress an incident.
	summary, err := s.store.AnnouncementSummary(tenant)
	if err != nil {
		return out
	}
	if summary.ReceiptErr != nil {
		now := s.store.Now().Unix()
		if last := s.lastReceiptLog.Load(); now-last >= 60 && s.lastReceiptLog.CompareAndSwap(last, now) {
			s.ReportProblem("announcements", "记录公告送达失败")
		}
	}
	out.HasAnnouncements = summary.History
	out.AnnouncementsVersion = summary.Version
	if a := summary.Current; a != nil {
		out.MoreAnnouncements = summary.Unread - 1
		out.Banners = append(out.Banners, banner{ID: a.ID, Revision: a.Revision, Kind: "announcement", Level: a.Level, Text: a.Title, Compact: a.Title, Action: "detail", Dismissible: true, Expires: a.ExpiresAt})
	}
	return out
}

func (s *Server) incidentBanner(tenant string) bannerState {
	var out bannerState
	v, audience := s.incidents.visible(s.store.Now())
	if v == nil {
		return out
	}
	if audience == "insiders" {
		if ok, err := s.store.IsInsider(tenant); err != nil || !ok {
			return out
		}
	}
	out.OpenAIStatus = v
	out.Banners = append(out.Banners, banner{ID: v.ID, Revision: v.Updated.UnixMilli(), Kind: "incident", Level: v.Level, Text: v.Text, Compact: v.Compact, Action: "openai_status", Expires: v.Expires})
	return out
}

const statusInterval = time.Minute

func (s *Server) RunOpenAIStatus(ctx context.Context) {
	m := s.incidents
	defer m.client.CloseIdleConnections()
	for ctx.Err() == nil {
		d := s.pollStatus(ctx)
		select {
		case <-ctx.Done():
			return
		case <-m.wake:
		case <-time.After(d):
		}
	}
}

func (s *Server) pollStatus(ctx context.Context) time.Duration {
	m := s.incidents
	now := s.store.Now().UTC()
	m.mu.Lock()
	if m.settings.Audience != "all" && m.settings.Audience != "insiders" {
		m.mu.Unlock()
		return 24 * time.Hour
	}
	if wait := m.next.Sub(now); wait > 0 {
		m.mu.Unlock()
		return wait
	}
	gen := m.generation
	m.mu.Unlock()
	result, err := status.Fetch(ctx, m.client, now)
	m.write.Lock()
	defer m.write.Unlock()
	now = s.store.Now().UTC()
	m.mu.Lock()
	// Disabling and re-enabling during a read must not revive its result.
	if gen != m.generation || ctx.Err() != nil {
		m.mu.Unlock()
		return 0
	}
	m.next = now.Add(statusInterval)
	if err != nil {
		m.failures = min(m.failures+1, 5)
		m.next = now.Add(max(result.RetryDelay, min(15*time.Minute, statusInterval<<(m.failures-1))))
		if result.RetryAfter.After(m.next) {
			m.next = result.RetryAfter
		}
	} else {
		m.failures = 0
	}
	wait := m.next.Sub(now)
	c, resolved := m.settings, result.Resolved
	problem := ""
	if err != nil {
		problem = err.Error()
		if problem != m.problem {
			s.ReportProblem("openai_status", problem)
		}
		result = status.Result{Checked: now}
	}
	m.result, m.problem = result, problem
	m.mu.Unlock()

	// The worker and the admin share the write lock, never the read lock
	// during a database write. A reopened incident can be shown again.
	hidden := slices.DeleteFunc(slices.Clone(c.Hidden), func(id string) bool { return slices.Contains(resolved, id) })
	if len(hidden) != len(c.Hidden) {
		c.Hidden = hidden
		c.Revision++
		if err := s.store.SaveStatusSettings(c, "system", "官方故障已解决，取消隐藏"); err != nil {
			s.ReportProblem("openai_status", "更新已解决故障的隐藏记录失败")
		} else {
			m.mu.Lock()
			m.settings = c
			m.mu.Unlock()
		}
	}
	return wait
}

type incidentAdmin struct {
	Revision int64                 `json:"revision"`
	Audience string                `json:"audience"`
	Manual   *store.ManualIncident `json:"manual,omitempty"`
	Official *status.Incident      `json:"official,omitempty"`
	Hidden   bool                  `json:"hidden,omitempty"`
	Checked  time.Time             `json:"checkedAt"`
	Next     time.Time             `json:"nextAt"`
	Problem  string                `json:"problem,omitempty"`
}

func (m *incidentMonitor) admin(now time.Time) incidentAdmin {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.settings
	out := incidentAdmin{Revision: c.Revision, Audience: c.Audience, Problem: m.problem, Checked: m.result.Checked, Next: m.next}
	if c.Manual != nil && now.Before(c.Manual.Expires) {
		out.Manual = c.Manual
	}
	if c.Audience == "off" {
		return out
	}
	for _, v := range m.result.Incidents {
		if !now.Before(v.Expires) {
			continue
		}
		hidden := slices.Contains(c.Hidden, v.ID)
		if out.Official == nil || !hidden {
			out.Official = &v
			out.Hidden = hidden
		}
		if !hidden {
			break
		}
	}
	if out.Problem == "" && !out.Checked.IsZero() && (!now.Before(m.result.Until) || len(m.result.Incidents) > 0 && out.Official == nil) {
		out.Problem = "OpenAI 状态页数据已过期"
	}
	return out
}

type incidentChange struct {
	Revision *int64 `json:"revision"`
	Action   string `json:"action"`
	Audience string `json:"audience"`
	Scope    string `json:"scope"`
	Level    string `json:"level"`
	Text     string `json:"text"`
	Minutes  int    `json:"minutes"`
	ID       string `json:"id"`
}

func (s *Server) handleOpenAIStatus(w http.ResponseWriter, r *http.Request, a authCtx) {
	if r.Method == http.MethodPost {
		var in incidentChange
		if !decodeJSON(w, r, &in, 2048) {
			return
		}
		if in.Action == "publish" && !s.fresh(w, a) {
			return
		}
		if err := s.changeIncident(in, a.actor()); err != nil {
			writeStoreErr(w, err)
			return
		}
	}
	writeJSON(w, 200, s.incidents.admin(s.store.Now()))
}

func (s *Server) changeIncident(in incidentChange, actor string) error {
	m := s.incidents
	m.write.Lock()
	defer m.write.Unlock()
	now := s.store.Now().UTC()
	m.mu.Lock()
	c := m.settings
	m.mu.Unlock()
	current := m.admin(now)
	conflict := fmt.Errorf("%w: 提醒已变化，请刷新后重试", store.ErrConflict)
	if in.Revision == nil || *in.Revision != c.Revision {
		return conflict
	}
	c.Hidden = slices.Clone(c.Hidden)
	if c.Manual != nil && !now.Before(c.Manual.Expires) {
		c.Manual = nil
	}
	var detail string
	switch in.Action {
	case "audience":
		label := map[string]string{"off": "关闭", "insiders": "内测用户", "all": "所有人"}[in.Audience]
		if label == "" {
			return store.ErrInvalid
		}
		c.Audience = in.Audience
		if c.Audience == "off" {
			c.Manual = nil
		}
		detail = "故障提醒范围改为" + label
	case "publish":
		if c.Audience == "off" {
			return fmt.Errorf("%w: 请先开启故障提醒", store.ErrInvalid)
		}
		if !slices.Contains([]string{"chatgpt_login", "codex"}, in.Scope) || !slices.Contains([]string{"degraded", "outage"}, in.Level) {
			return store.ErrInvalid
		}
		if in.ID != "" && (c.Manual == nil || c.Manual.ID != in.ID) {
			return conflict
		}
		var expires time.Time
		switch {
		case c.Manual != nil && in.Minutes == 0:
			expires = c.Manual.Expires
			detail = "修改手动故障提醒，保留结束时间"
		case slices.Contains([]int{15, 30, 60, 120, 240}, in.Minutes):
			expires = now.Add(time.Duration(in.Minutes) * time.Minute)
			detail = fmt.Sprintf("手动发布故障提醒，显示 %d 分钟", in.Minutes)
		default:
			return store.ErrInvalid
		}
		msg := strings.TrimSpace(in.Text)
		if msg == "" || utf8.RuneCountInString(msg) > 40 || strings.ContainsAny(msg, "\u2028\u2029") || strings.IndexFunc(msg, unicode.IsControl) >= 0 {
			return fmt.Errorf("%w: 请填写一行提醒，最多 40 字", store.ErrInvalid)
		}
		c.Manual = &store.ManualIncident{ID: store.NewID("incident"), Level: in.Level, Scope: in.Scope, Text: msg, Updated: now, Expires: expires}
	case "end":
		if c.Manual == nil || c.Manual.ID != in.ID {
			return conflict
		}
		c.Manual = nil
		detail = "提前结束手动提醒"
	case "hide", "restore":
		if current.Official == nil || in.ID != current.Official.ID || current.Hidden != (in.Action == "restore") {
			return conflict
		}
		if in.Action == "hide" {
			c.Hidden = append(c.Hidden, in.ID)
			detail = "隐藏本次官方故障"
		} else {
			c.Hidden = slices.DeleteFunc(c.Hidden, func(id string) bool { return id == in.ID })
			detail = "重新显示本次官方故障"
		}
	default:
		return store.ErrInvalid
	}
	c.Revision++
	if err := s.store.SaveStatusSettings(c, actor, detail); err != nil {
		return err
	}
	m.mu.Lock()
	m.settings = c
	if c.Audience == "off" {
		m.generation++
		m.next = time.Time{}
		m.failures = 0
		m.result = status.Result{}
		m.problem = ""
	}
	m.mu.Unlock()
	select {
	case m.wake <- struct{}{}:
	default:
	}
	return nil
}
