package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/egress"
	"github.com/ninjaz0/oliver-helper-accts/internal/egressstore"
	"github.com/ninjaz0/oliver-helper-accts/internal/geoip"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// Current and history are the only way full exit addresses leave the server.
// They are limited to platform sessions, never cached, and leave an audit
// record that views lists.

const (
	egressReadDeadline = 5 * time.Second
	egressPageSize     = 20
	egressMaxID        = 64
	egressViewsListed  = 200
)

type egressPlaceView struct {
	Country string `json:"country,omitempty"`
	Region  string `json:"region,omitempty"`
	City    string `json:"city,omitempty"`
	Version string `json:"version,omitempty"`
}

type egressFamilyView struct {
	Family egress.Family `json:"family"`
	// State is one of the states of egressstore, or "unconfigured" without an
	// entry, or "never" if this device has not reported since it signed in.
	State string `json:"state"`
	// Record is the open record in the history.
	Record    int64            `json:"record,omitempty"`
	IP        string           `json:"ip,omitempty"`
	Place     *egressPlaceView `json:"place,omitempty"`
	FirstSeen string           `json:"firstSeen,omitempty"`
	LastSeen  string           `json:"lastSeen,omitempty"`
	Since     string           `json:"since,omitempty"`
}

type egressDeviceView struct {
	ID       string             `json:"id"`
	TenantID string             `json:"tenantId"`
	Name     string             `json:"name"`
	OS       string             `json:"os,omitempty"`
	Active   bool               `json:"active"`
	Families []egressFamilyView `json:"families,omitempty"`
}

type egressEntryView struct {
	Family    egress.Family `json:"family"`
	State     string        `json:"state"`
	Reason    string        `json:"reason,omitempty"`
	CheckedAt string        `json:"checkedAt,omitempty"`
}

type egressGeoView struct {
	Loaded  bool   `json:"loaded"`
	Version string `json:"version,omitempty"`
	Stale   bool   `json:"stale,omitempty"`
	Problem string `json:"problem,omitempty"`
}

type egressCurrentView struct {
	// Problem is set while nothing at all can be recorded.
	Problem    string             `json:"problem,omitempty"`
	ServerTime string             `json:"serverTime"`
	Revision   int64              `json:"revision,omitempty"`
	Entries    []egressEntryView  `json:"entries,omitempty"`
	Geo        *egressGeoView     `json:"geo,omitempty"`
	Devices    []egressDeviceView `json:"devices,omitempty"`
	// Past lists signed-out devices of the user that still have records.
	Past []egressDeviceView `json:"past,omitempty"`
}

type egressRecordView struct {
	ID         int64         `json:"id"`
	DeviceID   string        `json:"deviceId"`
	DeviceName string        `json:"deviceName"`
	Family     egress.Family `json:"family"`
	Kind       string        `json:"kind"` // "address" or "gap"
	Event      string        `json:"event"`
	Open       bool          `json:"open,omitempty"`
	Start      string        `json:"start"`
	// StartedBeforeWindow: Start is where the window begins, not the first
	// observation.
	StartedBeforeWindow bool              `json:"startedBeforeWindow,omitempty"`
	End                 string            `json:"end,omitempty"`
	IP                  string            `json:"ip,omitempty"`
	Place               *egressPlaceView  `json:"place,omitempty"`
	Country             string            `json:"country,omitempty"` // as the region file has it now
	Before              *egressBeforeView `json:"before,omitempty"`
	// Lookup is what was known about the address then.
	Lookup *ipLookupBrief `json:"lookup,omitempty"`
}

type egressBeforeView struct {
	IP       string           `json:"ip"`
	Place    *egressPlaceView `json:"place,omitempty"`
	LastSeen string           `json:"lastSeen"`
}

type egressHistoryView struct {
	Records   []egressRecordView `json:"records"`
	Next      string             `json:"next,omitempty"`
	Total     int                `json:"total"`
	TotalMore bool               `json:"totalMore,omitempty"`
	Revision  int64              `json:"revision,omitempty"`
	From      string             `json:"from"`
	AsOf      string             `json:"asOf"`
}

func egressTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

func egressPlaceOf(p geoip.Place) *egressPlaceView {
	if p.Country == "" && p.Region == "" && p.City == "" {
		return nil
	}
	return &egressPlaceView{Country: p.Country, Region: p.Region, City: p.City, Version: p.Version}
}

// egressReadable answers for a server that has nothing to show.
func (s *Server) egressReadable(w http.ResponseWriter) bool {
	w.Header().Set("Cache-Control", "private, no-store")
	problem := s.egress.problem()
	if problem != "" {
		writeJSON(w, http.StatusOK, egressCurrentView{Problem: problem, ServerTime: egressTime(s.store.Now())})
	}
	return problem == ""
}

// handleEgressCurrent returns the present addresses of one user's devices, or
// of the devices an administrator has on screen.
func (s *Server) handleEgressCurrent(w http.ResponseWriter, r *http.Request, a authCtx) {
	if !s.egressReadable(w) {
		return
	}
	q := r.URL.Query()
	tenantID := q.Get("tenantId")
	ids := strings.FieldsFunc(q.Get("deviceIds"), func(c rune) bool { return c == ',' })
	if tenantID == "" && len(ids) == 0 {
		// There may be no devices yet. Whether anything can be recorded matters
		// even then, and tells nothing about anybody.
		writeJSON(w, http.StatusOK, egressCurrentView{ServerTime: egressTime(s.egress.store.Now()), Entries: s.egress.entryViews(), Geo: s.egress.geoView()})
		return
	}
	if tenantID != "" && len(ids) != 0 || len(ids) > egressstore.MaxDevices || len(tenantID) > egressMaxID {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("请指定一个用户，或 1 到 %d 台设备", egressstore.MaxDevices))
		return
	}
	for _, id := range ids {
		if len(id) > egressMaxID {
			writeErr(w, http.StatusBadRequest, "设备 ID 无效")
			return
		}
	}
	view := egressView{action: "egress.view_list", part: q.Get("deviceIds")}
	if tenantID != "" {
		if !s.egressTenant(w, tenantID) {
			return
		}
		view = egressView{action: "egress.view_current", tenant: tenantID, targetType: "tenant", target: tenantID}
	}
	if !s.recordEgressView(w, r, a, view) {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), egressReadDeadline)
	defer cancel()
	e := s.egress
	// Ask the licensing database first. If it cannot tell which devices may
	// still report, no current address is shown.
	var devices []store.EgressDevice
	var err error
	if tenantID != "" {
		devices, err = s.store.EgressTenantDevices(ctx, tenantID)
	} else {
		devices, err = s.store.EgressDevices(ctx, ids)
	}
	if err != nil {
		egressReadFailed(w, "devices", err)
		return
	}
	known := make([]string, 0, len(devices))
	for _, d := range devices {
		known = append(known, d.ID)
	}
	now := make(map[string]egressstore.DeviceNow, len(known))
	for start := 0; start < len(known); start += egressstore.MaxDevices {
		end := min(start+egressstore.MaxDevices, len(known))
		part, err := e.store.Current(ctx, known[start:end])
		if err != nil {
			egressReadFailed(w, "current", err)
			return
		}
		for id, st := range part {
			now[id] = st
		}
	}
	out := egressCurrentView{ServerTime: egressTime(e.store.Now()), Entries: e.entryViews(), Geo: e.geoView()}
	for _, d := range devices {
		v := egressDeviceView{ID: d.ID, TenantID: d.TenantID, Name: d.Name, OS: d.OS, Active: d.Active}
		state, reported := now[d.ID]
		for _, fam := range egress.Families {
			v.Families = append(v.Families, e.familyView(fam, state.Family[fam], d.Active, reported && state.TenantID == d.TenantID))
		}
		out.Devices = append(out.Devices, v)
	}
	if tenantID != "" {
		past, err := e.store.Devices(ctx, tenantID)
		if err == nil {
			out.Revision, err = e.store.Revision(ctx, tenantID)
		}
		if err != nil {
			egressReadFailed(w, "records", err)
			return
		}
		current := map[string]bool{}
		for _, id := range known {
			current[id] = true
		}
		for _, d := range past {
			if !current[d.ID] {
				out.Past = append(out.Past, egressDeviceView{ID: d.ID, TenantID: tenantID, Name: d.Name, OS: d.OS})
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (e *egressServer) familyView(fam egress.Family, now egressstore.FamilyNow, active, reported bool) egressFamilyView {
	v := egressFamilyView{Family: fam, State: string(now.State), Record: now.Record}
	configured := false
	for _, entry := range e.entries {
		configured = configured || entry.family == fam
	}
	switch {
	case !configured:
		return egressFamilyView{Family: fam, State: "unconfigured"}
	case !reported:
		return egressFamilyView{Family: fam, State: "never"}
	case !active || now.State == "":
		return egressFamilyView{Family: fam, State: string(egressstore.StateStopped)}
	case now.State == egressstore.StateSeen:
		v.IP, v.Place = now.Addr.String(), egressPlaceOf(now.Place)
		v.FirstSeen, v.LastSeen = egressTime(now.First), egressTime(now.Last)
	case now.State == egressstore.StateUnknown:
		v.Since = egressTime(now.Since)
	}
	return v
}

func (e *egressServer) entryViews() []egressEntryView {
	var out []egressEntryView
	for _, fam := range egress.Families {
		v := egressEntryView{Family: fam, State: "unconfigured"}
		for _, entry := range e.entries {
			if entry.family == fam {
				state, reason, checked := e.health.state(fam)
				v.State, v.Reason, v.CheckedAt = state, reason, egressTime(checked)
			}
		}
		out = append(out, v)
	}
	return out
}

func (e *egressServer) geoView() *egressGeoView {
	st := e.cfg.Geo.Status()
	return &egressGeoView{Loaded: st.Loaded, Version: st.Version, Stale: st.Stale, Problem: st.Problem}
}

// handleEgressHistory returns one page of a user's address segments and gaps.
func (s *Server) handleEgressHistory(w http.ResponseWriter, r *http.Request, a authCtx) {
	if !s.egressReadable(w) {
		return
	}
	q := r.URL.Query()
	number := func(name string, fallback int) int {
		if raw := q.Get(name); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil {
				return -1
			}
			return n
		}
		return fallback
	}
	query := egressstore.Query{TenantID: q.Get("tenantId"), DeviceID: q.Get("deviceId"), Family: egress.Family(number("family", 0)),
		Days: number("days", int(egressstore.Retention/(24*time.Hour))), Limit: number("limit", egressPageSize), Cursor: q.Get("cursor")}
	if query.TenantID == "" || len(query.TenantID) > egressMaxID || len(query.DeviceID) > egressMaxID || query.Limit < 1 || query.Limit > egressstore.MaxPage {
		writeErr(w, http.StatusBadRequest, "请指定用户，并检查筛选条件")
		return
	}
	if !s.egressTenant(w, query.TenantID) {
		return
	}
	view := egressView{action: "egress.view_history", tenant: query.TenantID, targetType: "tenant", target: query.TenantID, part: query.Cursor}
	if query.DeviceID != "" {
		view.targetType, view.target = "device", query.DeviceID
	}
	ctx, cancel := context.WithTimeout(r.Context(), egressReadDeadline)
	defer cancel()
	page, err := s.egress.store.History(ctx, query)
	switch {
	case errors.Is(err, egressstore.ErrInvalid), errors.Is(err, egressstore.ErrCursor):
		// Includes a device or a page position of another user.
		view.refused = true
		if s.recordEgressView(w, r, a, view) {
			writeErr(w, http.StatusBadRequest, "筛选条件或翻页位置与该用户不符，请重新查询")
		}
		return
	case errors.Is(err, egressstore.ErrErasing):
		writeErr(w, http.StatusConflict, err.Error())
		return
	case err != nil:
		egressReadFailed(w, "history", err)
		return
	}
	// The address leaves only after the access is on record.
	if !s.recordEgressView(w, r, a, view) {
		return
	}
	var ids []int64
	for _, rec := range page.Records {
		if !rec.Gap {
			ids = append(ids, rec.ID)
		}
	}
	known, err := s.egress.store.LookupsAt(ctx, ids)
	if err != nil {
		egressReadFailed(w, "lookups", err)
		return
	}
	out := egressHistoryView{Records: make([]egressRecordView, 0, len(page.Records)), Next: page.Next, Total: page.Total,
		TotalMore: page.TotalMore, Revision: page.Revision, From: egressTime(page.From), AsOf: egressTime(page.AsOf)}
	for _, rec := range page.Records {
		v := egressRecordView{ID: rec.ID, DeviceID: rec.DeviceID, DeviceName: rec.DeviceName, Family: rec.Family, Kind: "address", Event: string(rec.Event),
			Open: rec.Open, Start: egressTime(rec.Start), StartedBeforeWindow: rec.StartedBefore, End: egressTime(rec.End)}
		if rec.Gap {
			v.Kind = "gap"
		} else {
			v.IP, v.Place, v.Country = rec.Addr.String(), egressPlaceOf(rec.Place), s.egress.cfg.Geo.Country(rec.Addr)
			if l, ok := known[rec.ID]; ok {
				v.Lookup = briefLookup(&l)
			}
		}
		if b := rec.Before; b != nil {
			v.Before = &egressBeforeView{IP: b.Addr.String(), Place: egressPlaceOf(b.Place), LastSeen: egressTime(b.Last)}
		}
		out.Records = append(out.Records, v)
	}
	writeJSON(w, http.StatusOK, out)
}

// egressTenant makes records of a deleted user unreadable at once, before the
// background removal has finished.
func (s *Server) egressTenant(w http.ResponseWriter, tenantID string) bool {
	exists, err := s.store.TenantExists(tenantID)
	if err != nil {
		writeStoreErr(w, err)
		return false
	}
	if !exists {
		writeErr(w, http.StatusNotFound, "用户不存在")
	}
	return exists
}

// handleEgressViews lists who looked at exit addresses. It also answers while
// nothing can be recorded, and never contains an address.
func (s *Server) handleEgressViews(w http.ResponseWriter, r *http.Request, _ authCtx) {
	w.Header().Set("Cache-Control", "private, no-store")
	ctx, cancel := context.WithTimeout(r.Context(), egressReadDeadline)
	defer cancel()
	views, err := s.store.EgressViews(ctx, egressViewsListed)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"views": views})
}

func egressReadFailed(w http.ResponseWriter, what string, err error) {
	log.Printf("读取出口观测失败 (%s): %s", what, oauth.SanitizeError(err))
	writeErr(w, http.StatusServiceUnavailable, "出口观测暂不可读，请稍后重试")
}

// egressView is one kind of access: who looked at what, never what was seen.
// part tells pages of a history and lists of devices apart. Looking at another
// one is an access of its own, not a refresh.
type egressView struct {
	action, tenant, targetType, target, part string
	refused                                  bool
}

type egressViewKey struct {
	session string
	egressView
}

// egressRefreshes counts the automatic refreshes that followed a view.
type egressRefreshes struct {
	actor       string
	count       int
	since, last time.Time
}

const (
	// A page that stopped refreshing is written down after egressViewIdle, one
	// that stays open once per egressViewSpan.
	egressViewIdle = 2 * time.Minute
	egressViewSpan = time.Hour
)

// egressViews sums up automatic refreshes, so that an open page leaves one
// record per session and target instead of one every five seconds.
type egressViews struct {
	mu   sync.Mutex
	open map[egressViewKey]*egressRefreshes
}

// recordEgressView writes the audit record of an access. Refreshes are counted
// instead, provided the same session has already left a record for the same
// target. Without a record there is no access.
func (s *Server) recordEgressView(w http.ResponseWriter, r *http.Request, a authCtx, v egressView) bool {
	e, now := s.egress, s.store.Now()
	key := egressViewKey{session: a.session, egressView: v}
	if r.URL.Query().Get("poll") == "1" && !v.refused {
		e.views.mu.Lock()
		p := e.views.open[key]
		if p != nil {
			p.count++
			p.last = now
		}
		e.views.mu.Unlock()
		if p != nil {
			return true
		}
	}
	detail := "成功"
	if v.refused {
		detail = "已拒绝"
	}
	if err := s.store.RecordAudit(v.tenant, a.actor(), v.action, v.targetType, v.target, detail); err != nil {
		writeStoreErr(w, err)
		return false
	}
	if !v.refused {
		e.views.mu.Lock()
		if e.views.open == nil {
			e.views.open = map[egressViewKey]*egressRefreshes{}
		}
		if e.views.open[key] == nil {
			e.views.open[key] = &egressRefreshes{actor: a.actor(), since: now}
		}
		e.views.open[key].last = now
		e.views.mu.Unlock()
	}
	return true
}

// flushEgressViews writes the pending refresh counts of pages that are no
// longer open or have been open for long, or of all pages at shutdown.
func (s *Server) flushEgressViews(all bool) {
	e := s.egress
	if e == nil {
		return
	}
	now := s.store.Now()
	type due struct {
		key egressViewKey
		egressRefreshes
	}
	var write []due
	e.views.mu.Lock()
	for key, p := range e.views.open {
		idle := all || now.Sub(p.last) >= egressViewIdle
		if !idle && now.Sub(p.since) < egressViewSpan {
			continue
		}
		if p.count > 0 {
			write = append(write, due{key, *p})
		}
		if idle {
			delete(e.views.open, key)
		} else {
			p.count, p.since = 0, now
		}
	}
	e.views.mu.Unlock()
	for _, d := range write {
		sec := int(d.last.Sub(d.since).Seconds())
		detail := fmt.Sprintf("自动刷新 %d 次，历时 %d 分 %d 秒", d.count, sec/60, sec%60)
		if err := s.store.RecordAudit(d.key.tenant, d.actor, d.key.action, d.key.targetType, d.key.target, detail); err != nil {
			log.Printf("记录出口 IP 访问汇总失败: %s", oauth.SanitizeError(err))
			// The next refresh has to leave a record itself, or gets nothing.
			e.views.mu.Lock()
			delete(e.views.open, d.key)
			e.views.mu.Unlock()
		}
	}
}
