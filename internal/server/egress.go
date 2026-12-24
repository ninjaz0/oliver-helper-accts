package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	mrand "math/rand/v2"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/egress"
	"github.com/ninjaz0/oliver-helper-accts/internal/egressstore"
	"github.com/ninjaz0/oliver-helper-accts/internal/geoip"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
)

// Exit address observation, see docs/egress-ip. A signed-in agent asks for
// write-only tickets on its usual channel, then reports to one entry per
// address family every five seconds. The address is the one the entry sees.
// Nothing here touches presence, grants, leases or any other business state.

const (
	egressBodyLimit = 512
	// egressDeadline bounds the work on one sample. Later is refused.
	egressDeadline = time.Second
	// egressControlDeadline bounds starting and ending a session.
	egressControlDeadline = 2 * time.Second
	// egressOffRetry is when agents ask again while observation cannot work.
	egressOffRetry = 10 * time.Minute
	// A normal agent needs 12 reports per ticket and minute, and renews its
	// tickets about every eight minutes. Switching the background mode on and
	// off takes three sessions each time.
	egressReportsPerMinute = 30
	egressSessionQuota     = 120
	egressSessionWindow    = 10 * time.Minute
)

// EgressConfig connects exit address observation.
type EgressConfig struct {
	// Store is nil when its database could not be opened.
	Store *egressstore.Store
	// Entries holds the origin each family reports to. A missing family is
	// shown as not configured. Without any, as in local development, nothing is
	// recorded and administrators see that as a problem. There is no switch.
	Entries map[egress.Family]string
	Source  EgressSource
	Geo     *geoip.DB
	// CheckTLS is for tests: what the self-check trusts instead of the
	// certificates of this host.
	CheckTLS *tls.Config
}

// Collects reports whether there is an entry to report to.
func (c *EgressConfig) Collects() bool { return len(c.Entries) > 0 }

// EgressSource says how the entry learns the source address of a request.
type EgressSource struct {
	// Header is written by the reverse proxy in front of this server, which
	// must replace anything the client sent. Without it the TCP peer counts.
	Header string
	// Proxies are the only peers whose Header is believed.
	Proxies []netip.Prefix
}

var egressHeaderName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]{0,63}$`)

// ParseEgressSource reads the two settings of the reverse proxy mode. Both
// are empty when agents connect to this server directly.
func ParseEgressSource(header, proxies string) (EgressSource, error) {
	out := EgressSource{Header: strings.TrimSpace(header)}
	for _, raw := range strings.FieldsFunc(proxies, func(r rune) bool { return r == ',' || r == ' ' }) {
		p, err := netip.ParsePrefix(raw)
		if addr, e := netip.ParseAddr(raw); e == nil {
			p, err = addr.Prefix(addr.BitLen())
		}
		if err != nil || p.Bits() == 0 || p.Addr().Is4In6() {
			return EgressSource{}, fmt.Errorf("受信任的代理地址无效: %q", raw)
		}
		out.Proxies = append(out.Proxies, p.Masked())
	}
	if (out.Header == "") != (len(out.Proxies) == 0) {
		return EgressSource{}, errors.New("来源请求头与受信任的代理必须同时指定")
	}
	switch strings.ToLower(out.Header) {
	case "x-forwarded-for", "forwarded":
		return EgressSource{}, errors.New("来源请求头必须由代理覆盖写入且只含一个地址，请使用专用名称")
	}
	if out.Header != "" && !egressHeaderName.MatchString(out.Header) {
		return EgressSource{}, fmt.Errorf("来源请求头名称无效: %q", out.Header)
	}
	return out, nil
}

// ParseEgressEntry checks the origin of one entry, such as https://v4.example.com.
func ParseEgressEntry(raw string) (string, error) {
	raw = strings.TrimSuffix(strings.TrimSpace(raw), "/")
	if !egress.TrustedEntry(raw, raw, egress.V4) {
		return "", errors.New("观测入口必须为 https:// 加域名，不能包含路径、参数或用户信息")
	}
	return strings.ToLower(raw), nil
}

// addr returns where r came from. An error means that the entry is not set up
// correctly. The address of the proxy itself is never used instead.
func (c EgressSource) addr(r *http.Request) (netip.Addr, error) {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}, errors.New("无法识别连接来源")
	}
	if c.Header == "" {
		return peer.Addr(), nil
	}
	trusted := false
	for _, p := range c.Proxies {
		trusted = trusted || p.Contains(peer.Addr().Unmap().WithZone(""))
	}
	if !trusted {
		return netip.Addr{}, errors.New("请求不是由受信任的反向代理转发")
	}
	values := r.Header.Values(c.Header)
	if len(values) == 0 {
		return netip.Addr{}, errors.New("反向代理没有写入来源地址")
	}
	addr, err := netip.ParseAddr(values[0])
	if err != nil || len(values) > 1 {
		return netip.Addr{}, errors.New("反向代理写入的来源地址无效或不唯一")
	}
	return addr, nil
}

type egressEntry struct {
	family               egress.Family
	origin, scheme, host string
}

// serves reports whether a request for host arrived at this entry.
func (e egressEntry) serves(host string) bool { return egressHost(e.scheme, host) == e.host }

func egressHost(scheme, host string) string {
	host = strings.ToLower(host)
	if scheme == "https" {
		host = strings.TrimSuffix(host, ":443")
	} else {
		host = strings.TrimSuffix(host, ":80")
	}
	return strings.TrimSuffix(host, ".")
}

type egressServer struct {
	cfg     EgressConfig
	store   *egressstore.Store
	entries []egressEntry
	tickets egressTickets
	health  egressHealth
	views   egressViews

	// gate separates recording from revocation. Sessions and samples hold it
	// shared from the check of the device until the commit. A revocation takes
	// it exclusively to void the tickets, so nothing that starts later finds
	// one.
	gate sync.RWMutex

	// Replaced in tests of the self-check.
	lookup   func(ctx context.Context, network, host string) ([]netip.Addr, error)
	checkTLS *tls.Config
}

func newEgressServer(cfg *EgressConfig) *egressServer {
	if cfg == nil {
		return nil
	}
	e := &egressServer{cfg: *cfg, store: cfg.Store, checkTLS: cfg.CheckTLS}
	for _, fam := range egress.Families {
		u, err := url.Parse(cfg.Entries[fam])
		if err != nil || u.Host == "" {
			continue
		}
		e.entries = append(e.entries, egressEntry{family: fam, origin: cfg.Entries[fam], scheme: u.Scheme, host: egressHost(u.Scheme, u.Host)})
	}
	return e
}

// problem says why nothing at all can be recorded.
func (e *egressServer) problem() string {
	switch {
	case e == nil || !e.cfg.Collects():
		return "没有配置观测入口，出口 IP 没有在记录"
	case e.store == nil:
		return "观测库无法打开，出口 IP 没有在记录，请查看服务器日志"
	}
	return ""
}

func (e *egressServer) collecting() bool { return e.problem() == "" }

func (e *egressServer) families() []egress.Family {
	var out []egress.Family
	for _, entry := range e.entries {
		out = append(out, entry.family)
	}
	return out
}

// egressTicket allows its holder to report one family of one session at one
// entry. It opens nothing else and reads nothing.
type egressTicket struct {
	session, device, tenant string
	entry                   egressEntry
	expires                 time.Time
	minute                  time.Time
	used                    int
}

type egressDigest = [sha256.Size]byte

// egressTickets keeps the digests of issued tickets in memory only. After a
// restart agents get new ones for the session they already have.
type egressTickets struct {
	now func() time.Time // tests only

	mu  sync.Mutex
	all map[egressDigest]*egressTicket
	// byDevice lists the tickets of a device, oldest first.
	byDevice map[string][]egressDigest
	swept    time.Time
}

func (t *egressTickets) clock() time.Time {
	if t.now != nil {
		return t.now()
	}
	return time.Now()
}

// issue creates one ticket per entry. Tickets of any other session of the
// device become void. Those of the same session stay until they expire, but
// only the latest set, because requests under way may still carry it.
func (t *egressTickets) issue(session, device, tenant string, entries []egressEntry) ([]egress.Entry, error) {
	out := make([]egress.Entry, 0, len(entries))
	for _, entry := range entries {
		var raw [32]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return nil, err
		}
		out = append(out, egress.Entry{Family: entry.family, Origin: entry.origin, Ticket: base64.RawURLEncoding.EncodeToString(raw[:])})
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.clock()
	if t.all == nil {
		t.all, t.byDevice = map[egressDigest]*egressTicket{}, map[string][]egressDigest{}
	}
	if now.Sub(t.swept) >= time.Minute {
		t.swept = now
		t.drop(func(tk *egressTicket) bool { return !now.Before(tk.expires) })
	}
	held := t.byDevice[device]
	fresh := make([]egressDigest, 0, 2*len(entries))
	for i, d := range held {
		if tk := t.all[d]; tk != nil && tk.session == session && i >= len(held)-len(entries) {
			fresh = append(fresh, d)
		} else {
			delete(t.all, d)
		}
	}
	for i, entry := range entries {
		d := sha256.Sum256([]byte(out[i].Ticket))
		t.all[d] = &egressTicket{session: session, device: device, tenant: tenant, entry: entry, expires: now.Add(egress.TicketTTL)}
		fresh = append(fresh, d)
	}
	t.byDevice[device] = fresh
	return out, nil
}

// use looks up a ticket presented at host. A positive wait means the ticket
// was used far more often than an agent needs.
func (t *egressTickets) use(token, host string) (tk egressTicket, wait time.Duration, ok bool) {
	digest := sha256.Sum256([]byte(token))
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.clock()
	p := t.all[digest]
	if p == nil || !now.Before(p.expires) || !p.entry.serves(host) {
		return egressTicket{}, 0, false
	}
	if now.Sub(p.minute) >= time.Minute {
		p.minute, p.used = now, 0
	}
	if p.used >= egressReportsPerMinute {
		return *p, p.minute.Add(time.Minute).Sub(now), true
	}
	p.used++
	return *p, 0, true
}

func (t *egressTickets) revoke(match func(*egressTicket) bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.drop(match)
}

func (t *egressTickets) drop(match func(*egressTicket) bool) {
	for device, held := range t.byDevice {
		kept := held[:0]
		for _, d := range held {
			if tk := t.all[d]; tk != nil && !match(tk) {
				kept = append(kept, d)
			} else {
				delete(t.all, d)
			}
		}
		if len(kept) == 0 {
			delete(t.byDevice, device)
		} else {
			t.byDevice[device] = kept
		}
	}
}

func (s *Server) registerEgressRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST "+egress.ObservePath, s.handleEgressObserve)
	mux.HandleFunc("GET "+egress.CheckPath, s.handleEgressCheck)
	mux.HandleFunc("GET /api/admin/egress/current", s.requireAuth(true, s.handleEgressCurrent))
	mux.HandleFunc("GET /api/admin/egress/history", s.requireAuth(true, s.handleEgressHistory))
	mux.HandleFunc("GET /api/admin/egress/views", s.requireAuth(true, s.handleEgressViews))
}

func refuseEgress(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, egress.Refusal{Error: msg, Code: code})
}

// egressUnavailable reports a failure that is not the agent's fault. The
// recorded message names no address, ticket or device.
func egressUnavailable(w http.ResponseWriter, r *http.Request, what string, err error) {
	if r.Context().Err() != nil {
		// The agent has given up. Nothing was recorded, nobody reads this.
		refuseEgress(w, http.StatusRequestTimeout, egress.CodeUnavailable, "请求已取消")
		return
	}
	if rw, ok := w.(*responseStatus); ok {
		rw.msg = "egress " + what + ": " + oauth.SanitizeError(err)
	}
	refuseEgress(w, http.StatusServiceUnavailable, egress.CodeUnavailable, "出口观测暂不可用，请稍后重试")
}

// handleEgressSession starts a session or renews its tickets.
func (s *Server) handleEgressSession(w http.ResponseWriter, r *http.Request) {
	dev, ok := s.requireDevice(w, r)
	if !ok {
		return
	}
	// A computer that never hosts is only seen here.
	s.sawClient(r, dev.ID)
	var body egress.SessionRequest
	if !decodeJSON(w, r, &body, egressBodyLimit) {
		return
	}
	e := s.egress
	if !e.collecting() {
		writeJSON(w, http.StatusOK, egress.SessionResponse{RetryAfterMs: egressOffRetry.Milliseconds()})
		return
	}
	if !s.admit(w, "出口观测协商过于频繁，请稍后重试", usageQuota{key: "egress/device/" + dev.ID, max: egressSessionQuota, window: egressSessionWindow}) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), egressControlDeadline)
	defer cancel()
	e.gate.RLock()
	defer e.gate.RUnlock()
	may, err := s.store.DeviceMayReport(ctx, dev.ID, dev.TenantID)
	if err != nil {
		egressUnavailable(w, r, "eligibility", err)
		return
	}
	if !may {
		writeErr(w, http.StatusForbidden, "账号已暂停或设备已退出，出口观测已停止")
		return
	}
	id, err := e.store.Begin(ctx, egressstore.Device{ID: dev.ID, TenantID: dev.TenantID, Name: dev.Name, OS: dev.OS}, body.Session, e.families())
	if err != nil {
		egressUnavailable(w, r, "session", err)
		return
	}
	entries, err := e.tickets.issue(id, dev.ID, dev.TenantID, e.entries)
	if err != nil {
		egressUnavailable(w, r, "ticket", err)
		return
	}
	// Spread renewals, so agents that started together do not stay in step.
	renew := egress.TicketTTL - egress.RenewLead - time.Duration(mrand.Int64N(int64(time.Minute)))
	writeJSON(w, http.StatusOK, egress.SessionResponse{Enabled: true, Session: id, RenewAfterMs: renew.Milliseconds(), Entries: entries})
}

// handleEgressEnd is sent when the app exits while the user stays signed in.
func (s *Server) handleEgressEnd(w http.ResponseWriter, r *http.Request) {
	dev, ok := s.requireDevice(w, r)
	if !ok {
		return
	}
	var body egress.EndRequest
	if !decodeJSON(w, r, &body, egressBodyLimit) {
		return
	}
	if body.Session == "" {
		writeErr(w, http.StatusBadRequest, "缺少观测会话")
		return
	}
	if e := s.egress; e != nil && e.store != nil {
		e.void(func(t *egressTicket) bool { return t.device == dev.ID && t.session == body.Session })
		ctx, cancel := context.WithTimeout(r.Context(), egressControlDeadline)
		defer cancel()
		if err := e.store.End(ctx, dev.ID, body.Session); err != nil {
			egressUnavailable(w, r, "end", err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleEgressObserve records the source address of this very request. The
// answer never repeats the address, and 204 is only sent after the commit.
func (s *Server) handleEgressObserve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Origin") != "" {
		writeErr(w, http.StatusForbidden, "Agent 接口不接受浏览器跨域请求")
		return
	}
	e := s.egress
	if !e.collecting() {
		// Tickets from before the restart are void. The agent then asks for a new
		// session and learns when to try again.
		refuseEgress(w, http.StatusUnauthorized, egress.CodeTicket, "观测票无效或已过期")
		return
	}
	at := e.store.Now()
	// Read everything the client sends before taking the gate, so that a slow
	// connection cannot hold up a revocation.
	var body egress.ObserveRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, egressBodyLimit))
	dec.DisallowUnknownFields()
	if dec.Decode(&body) != nil || dec.Decode(new(any)) != io.EOF || body.RoundSeq < 1 {
		writeErr(w, http.StatusBadRequest, "观测请求格式有误")
		return
	}
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	ctx, cancel := context.WithTimeout(r.Context(), egressDeadline)
	defer cancel()

	e.gate.RLock()
	defer e.gate.RUnlock()
	t, wait, ok := e.tickets.use(token, r.Host)
	if !ok {
		refuseEgress(w, http.StatusUnauthorized, egress.CodeTicket, "观测票无效或已过期")
		return
	}
	if wait > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(wait.Seconds())))))
		refuseEgress(w, http.StatusTooManyRequests, "", "出口观测过于频繁，请稍后重试")
		return
	}
	addr, err := e.cfg.Source.addr(r)
	if err != nil {
		e.health.misconfigured(t.entry.family, err.Error())
		egressUnavailable(w, r, "entry "+t.entry.family.String(), err)
		return
	}
	addr, fam, public := egress.Public(addr)
	if !public || fam != t.entry.family {
		refuseEgress(w, http.StatusUnprocessableEntity, egress.CodeSource, "此连接没有可用的公网 "+t.entry.family.String()+" 来源")
		return
	}
	may, err := s.store.DeviceMayReport(ctx, t.device, t.tenant)
	if err != nil {
		egressUnavailable(w, r, "eligibility", err)
		return
	}
	if !may {
		refuseEgress(w, http.StatusUnauthorized, egress.CodeTicket, "设备已退出或账号已暂停")
		return
	}
	verdict, err := e.store.Observe(ctx, egressstore.Sample{DeviceID: t.device, SessionID: t.session, Round: body.RoundSeq, Family: fam, Addr: addr, At: at})
	if errors.Is(err, egressstore.ErrInvalid) {
		writeErr(w, http.StatusBadRequest, "观测请求格式有误")
		return
	}
	if err != nil {
		egressUnavailable(w, r, "record", err)
		return
	}
	switch verdict {
	case egressstore.Recorded, egressstore.Repeated:
		e.health.arrived(fam)
		w.WriteHeader(http.StatusNoContent)
	case egressstore.Late:
		refuseEgress(w, http.StatusConflict, egress.CodeLate, "本轮已结算")
	case egressstore.Resync:
		refuseEgress(w, http.StatusConflict, egress.CodeResync, "轮次与服务器不一致，请重新协商")
	default:
		refuseEgress(w, http.StatusUnauthorized, egress.CodeTicket, "观测会话已结束")
	}
}

// void removes tickets. When it returns, every sample that used one of them
// has either been committed or will be refused.
func (e *egressServer) void(match func(*egressTicket) bool) {
	e.gate.Lock()
	defer e.gate.Unlock()
	e.tickets.revoke(match)
}

// endEgressDevice stops observation of a device that was signed out or
// revoked. The caller has already committed that change.
func (s *Server) endEgressDevice(deviceID string) {
	s.endEgress(func(t *egressTicket) bool { return t.device == deviceID },
		func(ctx context.Context) error { return s.egress.store.End(ctx, deviceID, "") })
}

// endEgressTenant stops observation of all devices of a suspended user.
func (s *Server) endEgressTenant(tenantID string) {
	s.endEgress(func(t *egressTicket) bool { return t.tenant == tenantID },
		func(ctx context.Context) error { return s.egress.store.EndTenant(ctx, tenantID) })
}

// endEgress never fails the business operation it follows. Without tickets
// nothing can be recorded any more, reads check the device again, and the
// store closes the session on its own if that did not work here.
func (s *Server) endEgress(match func(*egressTicket) bool, end func(context.Context) error) {
	if s.egress == nil || s.egress.store == nil {
		return
	}
	s.egress.void(match)
	ctx, cancel := context.WithTimeout(context.Background(), egressControlDeadline)
	defer cancel()
	if err := end(ctx); err != nil {
		log.Printf("结束出口观测会话失败，稍后自动收口: %s", oauth.SanitizeError(err))
	}
}
