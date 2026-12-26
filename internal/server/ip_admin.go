package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/cleanip"
	"github.com/ninjaz0/oliver-helper-accts/internal/egressstore"
	"github.com/ninjaz0/oliver-helper-accts/internal/ipwatch"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// What administrators, users and clients see of the rules about addresses.
// Whole addresses only go to administrators, and every look leaves a record.

func (s *Server) registerIPRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/admin/ip/overview", s.requireAuth(true, s.handleIPOverview))
	mux.HandleFunc("GET /api/admin/ip/changes", s.requireAuth(true, s.handleIPChanges))
	mux.HandleFunc("GET /api/admin/ip/address", s.requireAuth(true, s.handleIPAddress))
	mux.HandleFunc("GET /api/admin/ip/raw", s.requireAuth(true, s.handleIPRaw))
	mux.HandleFunc("POST /api/admin/ip/lookup", s.requireAuth(true, s.handleIPLookup))
	mux.HandleFunc("POST /api/admin/ip/rules/preview", s.requireAuth(true, s.handleIPRules))
	mux.HandleFunc("PUT /api/admin/ip/rules", s.requireAuth(true, s.handleIPRules))
	mux.HandleFunc("POST /api/admin/ip/confirm", s.requireAuth(true, s.handleIPConfirm))
	mux.HandleFunc("PUT /api/admin/ip/passes/{tenant}", s.requireAuth(true, s.handleIPPass))
	mux.HandleFunc("DELETE /api/admin/ip/passes/{tenant}", s.requireAuth(true, s.handleIPPass))
	mux.HandleFunc("POST /api/ip/continue", s.requireAuth(false, s.handleIPContinue))
}

// ipLookupBrief is the part of an answer that fits into a list.
type ipLookupBrief struct {
	Score *int   `json:"score,omitempty"`
	Grade string `json:"grade,omitempty"`
	Type  string `json:"type,omitempty"`
	AI    *int   `json:"ai,omitempty"`
	At    string `json:"at"`
}

func briefLookup(l *egressstore.Lookup) *ipLookupBrief {
	if l == nil {
		return nil
	}
	return &ipLookupBrief{Score: l.Score, Grade: l.Grade, Type: ipTypeName(l.Type), AI: l.AI, At: egressTime(l.At)}
}

type ipHoldView struct {
	Rule  string `json:"rule"`
	Text  string `json:"text"`
	Since string `json:"since"`
}

type ipComputerView struct {
	ID       string           `json:"id"`
	TenantID string           `json:"tenantId"`
	Tenant   string           `json:"tenant"`
	Name     string           `json:"name"`
	OS       string           `json:"os,omitempty"`
	Hosting  bool             `json:"hosting,omitempty"`
	Account  string           `json:"account,omitempty"`
	EndsAt   string           `json:"endsAt,omitempty"`
	IP       string           `json:"ip,omitempty"`
	Place    *egressPlaceView `json:"place,omitempty"`
	Country  string           `json:"country,omitempty"`
	Since    string           `json:"since,omitempty"`
	Seen     string           `json:"seen,omitempty"`
	Fresh    bool             `json:"fresh,omitempty"`
	Lookup   *ipLookupBrief   `json:"lookup,omitempty"`
	Asking   bool             `json:"asking,omitempty"`
	Nature   string           `json:"nature,omitempty"`
	Soon     bool             `json:"soon,omitempty"`
	Switches int              `json:"switches"`
	// Rules are those that paused it, or would. Texts say so in words.
	Rules []string     `json:"rules,omitempty"`
	Held  []ipHoldView `json:"held,omitempty"`
	Would []string     `json:"would,omitempty"`
	// Cleaning: it is paused, but still has the login.
	Cleaning bool     `json:"cleaning,omitempty"`
	Limited  bool     `json:"limited,omitempty"`
	OwnLogin bool     `json:"ownLogin,omitempty"`
	Waived   string   `json:"waived,omitempty"`
	Pass     bool     `json:"pass,omitempty"`
	PassEnds string   `json:"passEnds,omitempty"`
	Unsure   string   `json:"unsure,omitempty"`
	Moved    bool     `json:"moved,omitempty"`
	Shares   []string `json:"shares,omitempty"`
	Silent   bool     `json:"silent,omitempty"`
}

type ipOverview struct {
	Problem    string        `json:"problem,omitempty"`
	ServerTime string        `json:"serverTime"`
	Rules      store.IPRules `json:"rules"`
	// Resting says why a rule is not applied right now.
	Resting   map[string]string `json:"resting,omitempty"`
	Computers []ipComputerView  `json:"computers"`
	Used      int               `json:"used"`
	Quota     int               `json:"quota"`
	Lookups   string            `json:"lookups,omitempty"`
	Geo       *egressGeoView    `json:"geo,omitempty"`
}

func (s *Server) ipComputerView(c *ipComputer, rules store.IPRules) ipComputerView {
	v := ipComputerView{ID: c.ID, TenantID: c.TenantID, Tenant: c.TenantName, Name: c.Name, OS: c.OS, Hosting: c.Hosting, Account: c.Account, EndsAt: store.FormatTime(c.EndsAt),
		Country: c.ISO, Fresh: c.Fresh, Lookup: briefLookup(c.Lookup), Asking: c.Asking, Soon: c.Soon, Switches: c.Switches, Rules: c.Would, Limited: c.Limited, OwnLogin: c.OwnLogin,
		Waived: store.FormatTime(c.WaivedAt), Unsure: c.Unsure, Moved: c.Moved, Shares: c.Shares, Silent: c.Silent}
	if c.Addr.IsValid() {
		v.IP, v.Place, v.Since, v.Seen = c.Addr.String(), egressPlaceOf(c.Place.Place), egressTime(c.Since), egressTime(c.Seen)
	}
	if c.Lookup != nil {
		v.Nature = c.Lookup.Nature
	}
	if c.Unsure != "sources" && c.Unsure != "file" && c.Unsure != "crowd" {
		v.Unsure = ""
	}
	if c.Pass != nil {
		v.Pass, v.PassEnds = true, store.FormatTime(c.Pass.Until)
	}
	for _, h := range c.Holds {
		v.Held = append(v.Held, ipHoldView{Rule: h.Rule, Text: h.Reason(rules.Line), Since: store.FormatTime(h.HeldAt)})
		v.Cleaning = v.Cleaning || !(c.Local == "clean" && c.LocalAt > h.HeldAt)
	}
	for _, rule := range c.Would {
		if c.heldFor(rule) == nil {
			v.Would = append(v.Would, ipReason(c, rule, rules))
		}
	}
	return v
}

// ipReason says in words why a rule applies to a computer.
func ipReason(c *ipComputer, rule string, rules store.IPRules) string {
	h := store.IPHold{Rule: rule, Country: c.ISO, Place: c.Place.Place.Country}
	return h.Reason(rules.Line)
}

func (s *Server) handleIPOverview(w http.ResponseWriter, r *http.Request, a authCtx) {
	w.Header().Set("Cache-Control", "private, no-store")
	rules, err := s.store.IPRules()
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	rules.Confirmed, rules.ConfirmedAt = nil, 0
	out := ipOverview{ServerTime: egressTime(s.store.Now()), Rules: rules, Computers: []ipComputerView{}, Quota: s.ip.cfg.Quota}
	if out.Problem = s.egress.problem(); out.Problem != "" {
		writeJSON(w, http.StatusOK, out)
		return
	}
	if !s.recordEgressView(w, r, a, egressView{action: "egress.view_overview"}) {
		return
	}
	out.Geo = s.egress.geoView()
	i := s.ip
	i.mu.Lock()
	computers, resting := i.now, i.problems
	out.Used, out.Lookups = i.used, i.lookupState(s.store.Now())
	i.mu.Unlock()
	if len(resting) > 0 {
		out.Resting = resting
	}
	// A look replaces these as a whole and never changes them later.
	for _, id := range slices.Sorted(maps.Keys(computers)) {
		out.Computers = append(out.Computers, s.ipComputerView(computers[id], rules))
	}
	writeJSON(w, http.StatusOK, out)
}

// handleIPRules changes the rules, or shows who that would affect. A computer
// is only paused by a change of the rules if the administrator has seen it in
// the list, so the list must be the present one.
func (s *Server) handleIPRules(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		store.IPRules
		Confirm []string `json:"confirm"`
	}
	if !decodeStrictJSON(w, r, &in, "请检查规则") {
		return
	}
	list, err := s.previewIP(r.Context(), in.IPRules)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if r.Method == http.MethodPost {
		if !s.recordIPList(w, r, a) {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"computers": list})
		return
	}
	want := make([]string, 0, len(list))
	for _, c := range list {
		want = append(want, c.ID)
	}
	slices.Sort(in.Confirm)
	if !slices.Equal(in.Confirm, want) {
		if s.recordIPList(w, r, a) {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "会停用的电脑有变化，请重新确认", "code": "ip_list_changed", "computers": list})
		}
		return
	}
	rules, free, err := s.store.SetIPRules(in.IPRules, in.Confirm, a.actor())
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	s.freeIP(free, nil)
	s.ip.nudge()
	rules.Confirmed, rules.ConfirmedAt = nil, 0
	writeJSON(w, http.StatusOK, rules)
}

func (s *Server) recordIPList(w http.ResponseWriter, r *http.Request, a authCtx) bool {
	return s.egress.problem() != "" || s.recordEgressView(w, r, a, egressView{action: "egress.view_overview"})
}

// previewIP lists the computers that rules would pause within minutes, and that
// are not paused yet.
func (s *Server) previewIP(ctx context.Context, rules store.IPRules) ([]ipComputerView, error) {
	out := []ipComputerView{}
	if err := rules.Check(); err != nil {
		return nil, err
	}
	if rules.Region != store.IPPause && rules.Score != store.IPPause || !s.egress.collecting() {
		return out, nil
	}
	// Relaxing a rule must not depend on a fresh preview of the other one.
	was, err := s.store.IPRules()
	if err != nil {
		return nil, err
	}
	newRegions := rules.Region == store.IPPause && (was.Region != store.IPPause || slices.ContainsFunc(rules.Countries, func(iso string) bool { return !was.Listed(iso) }))
	newScores := rules.Score == store.IPPause && (was.Score != store.IPPause || rules.Line > was.Line)
	if !newRegions && !newScores {
		return out, nil
	}
	ctx, cancel := context.WithTimeout(ctx, egressReadDeadline)
	defer cancel()
	now := s.store.Now()
	seen, err := s.gatherIP(ctx, now)
	if err != nil {
		return nil, err
	}
	j, computers := s.judgeIP(seen, now, rules)
	blocked := s.ipBlocked(now)
	for _, id := range slices.Sorted(maps.Keys(computers)) {
		c := computers[id]
		if !c.eligible() || c.OwnLogin || !c.Fresh || len(c.Holds) > 0 {
			continue
		}
		if rules.Region == store.IPPause && blocked[store.IPRegion] == "" && c.Region.Now == ipwatch.Hit {
			c.Would = append(c.Would, store.IPRegion)
		}
		if rules.Score == store.IPPause && !j.scoreUnavailable && blocked[store.IPScore] == "" && c.Score.Now == ipwatch.Hit && c.WaivedAt == 0 {
			c.Would = append(c.Would, store.IPScore)
		}
		if len(c.Would) > 0 {
			out = append(out, s.ipComputerView(c, rules))
		}
	}
	return out, nil
}

// handleIPConfirm lets computers be paused that wait because there were many.
func (s *Server) handleIPConfirm(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		DeviceIDs []string `json:"deviceIds"`
	}
	if !decodeStrictJSON(w, r, &in, "请选择电脑") {
		return
	}
	if len(in.DeviceIDs) == 0 || len(in.DeviceIDs) > 1000 {
		writeErr(w, http.StatusBadRequest, "请选择电脑")
		return
	}
	if err := s.store.ConfirmIP(in.DeviceIDs, a.actor()); err != nil {
		writeStoreErr(w, err)
		return
	}
	s.ip.nudge()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleIPPass(w http.ResponseWriter, r *http.Request, a authCtx) {
	tenant := r.PathValue("tenant")
	if r.Method == http.MethodDelete {
		if err := s.store.EndIPPass(tenant, a.actor()); err != nil {
			writeStoreErr(w, err)
			return
		}
	} else {
		var in struct {
			Days *int `json:"days"` // 0 for good
		}
		if !decodeStrictJSON(w, r, &in, "请选择放行多久") {
			return
		}
		if in.Days == nil {
			writeErr(w, http.StatusBadRequest, "请选择放行多久")
			return
		}
		free, err := s.store.SetIPPass(tenant, *in.Days, a.actor())
		if err != nil {
			writeStoreErr(w, err)
			return
		}
		s.freeIP(free, nil)
	}
	s.ip.nudge()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleIPChanges returns what happened to one user, for the timeline.
func (s *Server) handleIPChanges(w http.ResponseWriter, r *http.Request, _ authCtx) {
	w.Header().Set("Cache-Control", "private, no-store")
	days, err := strconv.Atoi(r.URL.Query().Get("days"))
	tenant := r.URL.Query().Get("tenantId")
	if err != nil || days < 1 || days > 180 || tenant == "" || len(tenant) > egressMaxID {
		writeErr(w, http.StatusBadRequest, "请指定用户，并检查时间范围")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), egressReadDeadline)
	defer cancel()
	list, err := s.store.IPChanges(ctx, tenant, s.store.Now().Add(-time.Duration(days)*24*time.Hour), 500)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	rules, err := s.store.IPRules()
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	passes, err := s.store.IPPasses()
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if list == nil {
		list = []store.IPChange{}
	}
	out := map[string]any{"changes": list, "countries": rules.Countries, "line": rules.Line}
	if p, ok := passes[tenant]; ok {
		out["pass"], out["passEnds"] = true, store.FormatTime(p.Until)
	}
	writeJSON(w, http.StatusOK, out)
}

type ipUseView struct {
	Tenant string `json:"tenant"`
	Device string `json:"device"`
	From   string `json:"from"`
	To     string `json:"to"`
	Open   bool   `json:"open,omitempty"`
}

// handleIPAddress returns everything about one address.
func (s *Server) handleIPAddress(w http.ResponseWriter, r *http.Request, a authCtx) {
	if !s.egressReadable(w) {
		return
	}
	addr, err := egressstore.ParseAddr(r.URL.Query().Get("ip"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "IP 地址无效")
		return
	}
	if !s.recordEgressView(w, r, a, egressView{action: "egress.view_address", part: addr.String()}) {
		return
	}
	out, err := s.ipAddress(r.Context(), addr)
	if err != nil {
		egressReadFailed(w, "address", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) ipAddress(ctx context.Context, addr netip.Addr) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, egressReadDeadline)
	defer cancel()
	uses, err := s.egress.store.UsersOf(ctx, addr, 50)
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	users := []ipUseView{}
	for _, u := range uses {
		if _, ok := names[u.TenantID]; !ok {
			t, err := s.store.GetTenantAccess(u.TenantID)
			if errors.Is(err, store.ErrNotFound) {
				continue // removed, its records are about to go
			}
			if err != nil {
				return nil, err
			}
			names[u.TenantID] = t.Name
		}
		users = append(users, ipUseView{Tenant: names[u.TenantID], Device: u.DeviceName, From: egressTime(u.Start), To: egressTime(u.End), Open: u.Open})
	}
	out := map[string]any{"ip": addr.String(), "place": egressPlaceOf(s.egress.cfg.Geo.Lookup(addr)), "country": s.egress.cfg.Geo.Country(addr), "users": users}
	if rules, err := s.store.IPRules(); err == nil {
		out["line"] = rules.Line
	}
	answers, err := s.egress.store.Lookups(ctx, addr, 200)
	if err != nil {
		return nil, err
	}
	type point struct {
		ID int64 `json:"id"`
		*ipLookupBrief
	}
	history := []point{}
	for n := range answers {
		history = append(history, point{answers[n].ID, briefLookup(&answers[n])})
	}
	out["history"] = history
	if len(answers) > 0 {
		raw, err := s.egress.store.LookupRaw(ctx, answers[0].ID)
		if err != nil {
			return nil, err
		}
		out["latest"], out["source"], out["at"] = json.RawMessage(raw), answers[0].Source, egressTime(answers[0].At)
	}
	return out, nil
}

// handleIPRaw returns one answer as it came.
func (s *Server) handleIPRaw(w http.ResponseWriter, r *http.Request, a authCtx) {
	if !s.egressReadable(w) {
		return
	}
	id, err := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "查询记录无效")
		return
	}
	if !s.recordEgressView(w, r, a, egressView{action: "egress.view_address", part: "raw"}) {
		return
	}
	raw, err := s.egress.store.LookupRaw(r.Context(), id)
	if errors.Is(err, egressstore.ErrInvalid) {
		writeErr(w, http.StatusNotFound, "这次查询的记录已过期")
		return
	}
	if err != nil {
		egressReadFailed(w, "raw", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"raw": json.RawMessage(raw)})
}

// handleIPLookup asks about an address again, by hand. Only one that a computer
// has used: this is not a way to look up others.
func (s *Server) handleIPLookup(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		IP string `json:"ip"`
	}
	if !decodeStrictJSON(w, r, &in, "IP 地址无效") {
		return
	}
	if !s.egressReadable(w) {
		return
	}
	addr, err := egressstore.ParseAddr(strings.TrimSpace(in.IP))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "IP 地址无效")
		return
	}
	if !s.admit(w, "查询过于频繁，请稍后再试", usageQuota{"ip-lookup:" + a.actor(), 10, time.Minute}) {
		return
	}
	uses, err := s.egress.store.UsersOf(r.Context(), addr, 1)
	if err != nil {
		egressReadFailed(w, "address", err)
		return
	}
	if len(uses) == 0 {
		writeErr(w, http.StatusNotFound, "没有电脑用过这个 IP")
		return
	}
	// The answer is kept even if the page is closed meanwhile.
	if _, err = s.lookUpIP(context.WithoutCancel(r.Context()), addr); err != nil {
		msg := "查询失败，请稍后重试"
		if errors.Is(err, cleanip.ErrQuota) || errors.Is(err, cleanip.ErrKey) {
			msg = strings.SplitN(err.Error(), ":", 2)[0]
		}
		writeErr(w, http.StatusBadGateway, msg)
		return
	}
	out, err := s.ipAddress(r.Context(), addr)
	if err != nil {
		egressReadFailed(w, "address", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------- users and clients ----------

// ipPauseView tells the user of a computer why it is paused and what to do.
type ipPauseView struct {
	Rule string `json:"rule"`
	Text string `json:"text"`
	// Restart: this client does not go on by itself while ChatGPT runs.
	Restart bool   `json:"restart,omitempty"`
	Since   string `json:"since"`
	// The rest is for going on in spite of a low score, where that is allowed.
	CanContinue bool   `json:"canContinue,omitempty"`
	Title       string `json:"title,omitempty"`
	Notice      string `json:"notice,omitempty"`
	CardID      string `json:"cardId,omitempty"`
	HeldAt      int64  `json:"heldAt,omitempty"`
	Line        int    `json:"line,omitempty"` // the one that Notice names
	// Signin: nothing is paused, a sign-in to CardID was refused.
	Signin bool `json:"signin,omitempty"`
}

// ipLine is the lowest score that is accepted, or 0 if the rules cannot be
// read. A pause is in force without them, and its user has to hear about it.
func (s *Server) ipLine() int {
	rules, err := s.store.IPRules()
	if err != nil {
		log.Printf("读取 IP 规则失败，停用原因不含及格线: %s", oauth.SanitizeError(err))
		return 0
	}
	return rules.Line
}

func ipPauseOf(holds []store.IPHold, line int, card, os string) ipPauseView {
	h := holds[0]
	for _, other := range holds {
		if other.Rule == store.IPRegion {
			h = other // only another address helps, whatever the score
		}
	}
	reason := h.Reason(line)
	if h.Rule == store.IPScore {
		// The address may have another score by now.
		reason = fmt.Sprintf("停用时 IP 评分 %d", h.Score)
		if line > 0 {
			reason += fmt.Sprintf("，低于 %d", line)
		}
	}
	v := ipPauseView{Rule: h.Rule, Text: reason + "。" + h.Remedy() + "后自动恢复", Restart: os == "windows", Since: store.FormatTime(h.HeldAt)}
	if h.Rule == store.IPScore && card != "" && line > 0 {
		title, notice, _ := strings.Cut(store.IPNotice(h.Score, line), "。")
		v.CanContinue, v.Title, v.Notice, v.CardID, v.HeldAt, v.Line = true, title, notice, card, h.HeldAt, line
	}
	return v
}

// ipPausesOf returns the paused computers of a user, without any address.
func (s *Server) ipPausesOf(ctx context.Context, tenant string) (map[string]ipPauseView, error) {
	holds, err := s.store.IPHolds()
	if err != nil {
		return nil, err
	}
	holds = append(holds, s.heldBackIP()...)
	by := map[string][]store.IPHold{}
	for _, h := range holds {
		if h.TenantID == tenant {
			by[h.DeviceID] = append(by[h.DeviceID], h)
		}
	}
	if len(by) == 0 {
		return nil, nil
	}
	line := s.ipLine()
	out := map[string]ipPauseView{}
	for id, held := range by {
		d, err := s.store.IPDevice(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out[id] = ipPauseOf(held, line, d.CardID, d.OS)
	}
	return out, nil
}

// Lookup labels are external text. Ignore any field containing an address.
var ipAddressLabel = regexp.MustCompile(`([0-9]{1,3}\.){3}[0-9]{1,3}|:`)

func ipCustomerLabel(value string) string {
	if ipAddressLabel.MatchString(value) {
		return ""
	}
	return value
}

// ipQuality is what a user learns about the address of a computer of theirs. It
// never has the address itself.
type ipQuality struct {
	Place string `json:"place,omitempty"`
	Score *int   `json:"score,omitempty"`
	Grade string `json:"grade,omitempty"`
	Type  string `json:"type,omitempty"`
	Low   bool   `json:"low,omitempty"`
	// Asking: there is no score yet, but one will come. Soon: within seconds.
	Asking bool `json:"asking,omitempty"`
	Soon   bool `json:"soon,omitempty"`
}

func ipQualityOf(c *ipComputer, line int) ipQuality {
	v := ipQuality{Place: ipCustomerLabel(ipPlaceText(c)), Asking: c.Asking, Soon: c.Soon}
	if l := c.Lookup; l != nil {
		v.Score, v.Grade, v.Type = l.Score, ipCustomerLabel(l.Grade), ipCustomerLabel(ipTypeName(l.Type))
		v.Low = l.Score != nil && *l.Score < line
	}
	return v
}

// reporting tells whether c still reports. Without looks what the last one
// found stays, so its age counts as well, by the clock that dates the samples.
func (s *Server) reporting(c *ipComputer) bool {
	return c != nil && c.Fresh && s.egress.store.Now().Sub(c.Seen) <= ipwatch.Gap+ipTick
}

// ipQualitiesOf returns that for the computers of a user that report now. It is
// only to be looked at, so the page does without it if the rules are unreadable.
func (s *Server) ipQualitiesOf(tenant string) map[string]ipQuality {
	s.ip.mu.Lock()
	now := s.ip.now // a look replaces it as a whole
	s.ip.mu.Unlock()
	var out map[string]ipQuality
	line := 0
	for id, c := range now {
		if c.TenantID != tenant || !s.reporting(c) {
			continue
		}
		if out == nil {
			rules, err := s.store.IPRules()
			if err != nil {
				log.Printf("读取 IP 规则失败，首页不显示评分: %s", oauth.SanitizeError(err))
				return nil
			}
			out, line = map[string]ipQuality{}, rules.Line
		}
		out[id] = ipQualityOf(c, line)
	}
	return out
}

// addAgentIP tells a client about its address. Clients that know nothing of
// this leave it alone.
func (s *Server) addAgentIP(resp map[string]any, r *http.Request, dev store.Device) error {
	if err := s.store.SetIPClient(dev.ID, hasFeature(r, featureIPPause)); err != nil {
		return err
	}
	s.ip.mu.Lock()
	c := s.ip.now[dev.ID]
	s.ip.mu.Unlock()
	line := s.ipLine()
	if line > 0 && s.reporting(c) {
		resp["ip"] = ipQualityOf(c, line)
	}
	if v := s.ipSigninOf(r.Context(), dev); v != nil {
		resp["ipSignin"] = v
	}
	held, err := s.store.IPHoldsOf(dev.ID)
	if err != nil {
		return err
	}
	if len(held) == 0 {
		held = slices.DeleteFunc(s.heldBackIP(), func(h store.IPHold) bool { return h.DeviceID != dev.ID })
	}
	if len(held) == 0 {
		return nil
	}
	d, err := s.store.IPDevice(r.Context(), dev.ID)
	if err != nil {
		return err
	}
	resp["ipPause"] = ipPauseOf(held, line, d.CardID, d.OS)
	return nil
}

// ipSigninOf is why a sign-in on this computer is refused, as far as it has tried
// one lately. Clients up to 0.7.2 leave it alone. It is empty if nothing is wrong,
// and nil if that is not known: a client forgets the reason only for the former.
func (s *Server) ipSigninOf(ctx context.Context, dev store.Device) any {
	if v, ok := s.signinAsksOf(dev.TenantID, nil)[dev.ID]; ok {
		return v
	}
	if lately, err := s.store.SigninSince(dev.ID, s.store.Now().Add(-ipSigninTold)); err != nil || !lately {
		return nil
	}
	hold, line, err := s.ipRefusal(ctx, dev)
	switch {
	case err != nil:
		return nil
	case hold != nil:
		return ipRefused(hold, line)
	}
	return struct{}{}
}

// ipSigninTold is for how long after it began a client may want to know how a
// sign-in stands. It gives up after 18 minutes, and shows why for ten more.
const ipSigninTold = 40 * time.Minute

// featureIPPause is what a client says that leaves its own logins alone while
// it is paused.
const featureIPPause = "ip-pause"

// ipPlaceText names the country and the city, or the region without one.
func ipPlaceText(c *ipComputer) string {
	p := c.Place.Place
	city := p.City
	if specialRegion(p.Region) != "" {
		city = p.Region
	} else if c.Lookup != nil && c.Lookup.ISO == c.ISO && c.Lookup.City != "" {
		city = c.Lookup.City
	}
	return strings.TrimSpace(p.Country + " " + city)
}

type ipContinueRequest struct {
	DeviceID string `json:"deviceId"`
	CardID   string `json:"cardId"`
	HeldAt   int64  `json:"heldAt"`
	Line     int    `json:"line,omitempty"`   // not from pages and clients up to 0.7.2
	Signin   bool   `json:"signin,omitempty"` // the answer to a refused sign-in
}

func (s *Server) handleIPContinue(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in ipContinueRequest
	if !decodeStrictJSON(w, r, &in, "请刷新页面后重试") {
		return
	}
	if a.tenantID == "" {
		writeErr(w, http.StatusForbidden, "请由用户本人确认")
		return
	}
	s.continueIP(w, r, in, a.tenantID, a.actor())
}

func (s *Server) handleAgentIPContinue(w http.ResponseWriter, r *http.Request) {
	d, ok := s.requireDeviceWithStatus(w, r, http.StatusForbidden)
	if !ok {
		return
	}
	var in ipContinueRequest
	if !decodeStrictJSON(w, r, &in, "请刷新后重试") {
		return
	}
	in.DeviceID = d.ID
	s.continueIP(w, r, in, d.TenantID, store.DeviceOwner(d.ID))
}

func (s *Server) continueIP(w http.ResponseWriter, r *http.Request, in ipContinueRequest, tenant, actor string) {
	if in.DeviceID == "" || len(in.DeviceID) > egressMaxID || len(in.CardID) > egressMaxID {
		writeErr(w, http.StatusBadRequest, "请刷新后重试")
		return
	}
	defer s.lockDevice(in.DeviceID)()
	if in.Signin {
		if err := s.continueSignin(in, tenant, actor); err != nil {
			writeStoreErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	s.ip.mu.Lock()
	var addr netip.Addr
	if c := s.ip.now[in.DeviceID]; c != nil && c.TenantID == tenant {
		addr = c.Addr
	}
	s.ip.mu.Unlock()
	if err := s.store.ContinueIP(store.IPContinue{DeviceID: in.DeviceID, TenantID: tenant, CardID: in.CardID, HeldAt: in.HeldAt, Line: in.Line, Addr: addr, Actor: actor}); err != nil {
		writeStoreErr(w, err)
		return
	}
	s.pushIP(in.DeviceID)
	s.ip.nudge()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// attention counts the computers that an administrator should look at.
func (i *ipServer) attention() (n int) {
	i.mu.Lock()
	defer i.mu.Unlock()
	for _, c := range i.now {
		if len(c.Holds) > 0 || c.Limited {
			n++
		}
	}
	return n
}
