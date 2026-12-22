package server

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"runtime/debug"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/egress"
	"github.com/ninjaz0/oliver-helper-accts/internal/geoip"
)

const (
	egressCheckEvery   = 5 * time.Minute
	egressCheckTimeout = 5 * time.Second
	// egressFresh is how long a sample or a fault says something about now.
	egressFresh = time.Minute
	// egressForged is a documentation address that the self-check claims to
	// come from. It must never survive the reverse proxy.
	egressForged = "192.0.2.1"
)

// egressHealth says whether the entries work. It combines what real reports
// show with a regular request of this server to its own entries. It explains
// an unknown address, and never changes what is recorded.
type egressHealth struct {
	now func() time.Time // tests only

	mu     sync.Mutex
	family map[egress.Family]*egressEntryHealth
	checks map[string]*egressCheck
}

type egressEntryHealth struct {
	arrived  time.Time // latest recorded sample
	faulty   time.Time // latest report whose source the entry failed to pass on
	fault    string
	checked  time.Time
	problem  string // result of the latest self-check
	reported string // the problem that administrators were told last
	// unreachable means only that this server could not get through. A host
	// behind NAT may be unable to reach its own public address, and agents may
	// trust a private CA that this host does not.
	unreachable bool
}

// egressCheck is one self-check under way.
type egressCheck struct {
	entry   egressEntry
	reached bool
	problem string
}

func (h *egressHealth) clock() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

// of returns the state of one family. The caller holds the lock.
func (h *egressHealth) of(fam egress.Family) *egressEntryHealth {
	if h.family == nil {
		h.family = map[egress.Family]*egressEntryHealth{}
	}
	f := h.family[fam]
	if f == nil {
		f = &egressEntryHealth{}
		h.family[fam] = f
	}
	return f
}

func (h *egressHealth) arrived(fam egress.Family) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.of(fam).arrived = h.clock()
}

func (h *egressHealth) misconfigured(fam egress.Family, reason string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	f := h.of(fam)
	f.faulty, f.fault = h.clock(), reason
}

// state is "ok", "problem" with a reason, or "unknown" before the first check.
func (h *egressHealth) state(fam egress.Family) (state, reason string, checked time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	f, now := h.of(fam), h.clock()
	works := f.works(now)
	switch {
	case !works && !f.faulty.IsZero() && now.Sub(f.faulty) < egressFresh:
		return "problem", f.fault, f.faulty
	case f.problem != "" && !(works && f.unreachable):
		return "problem", f.problem, f.checked
	case works || !f.checked.IsZero():
		return "ok", "", f.checked
	}
	return "unknown", "", time.Time{}
}

// works reports whether a sample arrived lately.
func (f *egressEntryHealth) works(now time.Time) bool {
	return !f.arrived.IsZero() && now.Sub(f.arrived) < egressFresh
}

func (h *egressHealth) begin(entry egressEntry) (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	nonce := hex.EncodeToString(raw[:])
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.checks == nil {
		h.checks = map[string]*egressCheck{}
	}
	h.checks[nonce] = &egressCheck{entry: entry}
	return nonce, nil
}

func (h *egressHealth) finish(nonce string) egressCheck {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.checks[nonce]
	delete(h.checks, nonce)
	return *c
}

// handleEgressCheck answers this server's own request. The result stays in
// memory, so an outsider learns nothing here.
func (s *Server) handleEgressCheck(w http.ResponseWriter, r *http.Request) {
	if e := s.egress; e != nil {
		e.health.mu.Lock()
		c := e.health.checks[r.URL.Query().Get("nonce")]
		if c != nil && !c.reached {
			c.reached, c.problem = true, e.identifies(r, c.entry)
			e.health.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		e.health.mu.Unlock()
	}
	writeErr(w, http.StatusNotFound, "页面不存在")
}

// identifies names what is wrong with how entry passed on a request.
func (e *egressServer) identifies(r *http.Request, entry egressEntry) string {
	if !entry.serves(r.Host) {
		return "反向代理没有保留入口域名"
	}
	addr, err := e.cfg.Source.addr(r)
	switch {
	case err != nil:
		return err.Error()
	case addr.Unmap() == netip.MustParseAddr(egressForged):
		return "反向代理没有覆盖客户端自带的来源请求头"
	case addr.Unmap().Is4() != (entry.family == egress.V4):
		return "入口收到的来源属于另一地址族"
	}
	return ""
}

// checkEgressEntry connects to entry the way an agent would.
func (e *egressServer) checkEgressEntry(ctx context.Context, entry egressEntry) (problem string, unreachable bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, egressCheckTimeout)
	defer cancel()
	u, err := url.Parse(entry.origin)
	if err != nil {
		return "观测入口地址无效", false, err
	}
	if problem, unreachable, err := e.checkEgressName(ctx, entry, u.Hostname()); problem != "" {
		return problem, unreachable, err
	}
	nonce, err := e.health.begin(entry)
	if err != nil {
		return "自检未能完成", true, err
	}
	var dialer net.Dialer
	transport := &http.Transport{
		DisableKeepAlives: true,
		TLSClientConfig:   e.checkTLS,
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, entry.family.Network("tcp"), addr)
		},
	}
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, entry.origin+egress.CheckPath+"?nonce="+nonce, nil)
	if err == nil {
		if e.cfg.Source.Header != "" {
			req.Header.Set(e.cfg.Source.Header, egressForged)
		}
		var resp *http.Response
		if resp, err = client.Do(req); err == nil {
			resp.Body.Close()
			err = fmt.Errorf("HTTP %d", resp.StatusCode)
		}
	}
	result := e.health.finish(nonce)
	var transportErr *url.Error
	var certErr *tls.CertificateVerificationError
	switch {
	case result.problem != "":
		return result.problem, false, errors.New("source not identified")
	case result.reached:
		return "", false, nil
	case errors.As(err, &certErr):
		return "入口证书无效", true, err
	case errors.As(err, &transportErr):
		return "服务器无法连接此入口", true, err
	}
	return "入口没有把观测请求转发到本服务", false, err
}

// checkEgressName verifies the published records. A name reserved for one
// family must not carry the other one, or proxies may pick the wrong family.
func (e *egressServer) checkEgressName(ctx context.Context, entry egressEntry, host string) (problem string, unreachable bool, err error) {
	if _, err := netip.ParseAddr(host); err == nil || host == "localhost" {
		return "", false, nil
	}
	lookup := e.lookup
	if lookup == nil {
		lookup = net.DefaultResolver.LookupNetIP
	}
	has := func(fam egress.Family) (bool, error) {
		addrs, err := lookup(ctx, fam.Network("ip"), host)
		var dns *net.DNSError
		if errors.As(err, &dns) && dns.IsNotFound {
			return false, nil
		}
		return len(addrs) > 0, err
	}
	record, other := "A", egress.V6
	if entry.family == egress.V6 {
		record, other = "AAAA", egress.V4
	}
	found, err := has(entry.family)
	if err != nil {
		return "入口域名解析失败", true, err
	}
	if !found {
		return "入口域名没有 " + record + " 记录", false, fmt.Errorf("no %s record", record)
	}
	for _, sibling := range e.entries {
		if sibling.family != entry.family && sibling.host == entry.host {
			return "", false, nil // One name serves both families.
		}
	}
	if found, err := has(other); err == nil && found {
		return "入口域名同时发布了另一地址族的记录", false, errors.New("name carries both address families")
	}
	return "", false, nil
}

// Transport errors may contain the request URL, nonce and peer address.
// Only constant descriptions of the failure may go into either log.
func egressCheckDiagnostic(problem string, err error) string {
	if problem != "服务器无法连接此入口" {
		return problem
	}
	var dns *net.DNSError
	var network net.Error
	var op *net.OpError
	var record tls.RecordHeaderError
	switch {
	case errors.As(err, &dns):
		return problem + "（域名解析失败）"
	case errors.As(err, &network) && network.Timeout():
		return problem + "（请求超时）"
	case errors.As(err, &record):
		return problem + "（TLS 握手失败）"
	case errors.As(err, &op) && op.Op == "dial":
		return problem + "（TCP 连接失败）"
	}
	return problem
}

// checkEgressEntries runs all self-checks and reports newly found problems.
func (s *Server) checkEgressEntries(ctx context.Context) {
	e := s.egress
	var wg sync.WaitGroup
	for _, entry := range e.entries {
		wg.Go(func() {
			defer s.containEgress()
			problem, unreachable, err := e.checkEgressEntry(ctx, entry)
			if ctx.Err() != nil {
				return
			}
			diagnostic := egressCheckDiagnostic(problem, err)
			e.health.mu.Lock()
			f := e.health.of(entry.family)
			first, previouslyUnreachable := f.checked.IsZero(), f.unreachable
			f.checked, f.problem, f.unreachable = e.health.clock(), problem, unreachable
			samplesOnly := unreachable && f.works(f.checked)
			if samplesOnly {
				problem = "" // It is this server that cannot get through.
			}
			changed := f.reported != problem
			f.reported = problem
			e.health.mu.Unlock()
			switch {
			case changed && problem != "":
				msg := entry.family.String() + " 观测入口异常: " + diagnostic
				log.Print(msg)
				s.errors.Record(ctx, "error", "egress", msg, nil)
			case samplesOnly && (!previouslyUnreachable || changed):
				log.Printf("%s 观测入口最近一分钟收到有效样本，自检未通过，%s", entry.family, diagnostic)
			case changed:
				log.Printf("%s 观测入口恢复正常", entry.family)
			case diagnostic == "" && (first || previouslyUnreachable):
				log.Printf("%s 观测入口自检通过", entry.family)
			}
		})
	}
	wg.Wait()
}

// regionProblem says what an administrator should do about the region file.
func regionProblem(st geoip.Status) string {
	switch {
	case st.Problem != "" && st.Loaded:
		return "新的地区库不可用，继续使用 " + st.Version + ": " + st.Problem
	case st.Problem != "":
		return "出口 IP 的地区未知: " + st.Problem
	case st.Stale:
		return "地区库 " + st.Version + " 已过期，请安装新版本"
	}
	return ""
}

// containEgress records a panic of this optional background work, which must
// not end the server. Deferred only.
func (s *Server) containEgress() {
	if v := recover(); v != nil {
		log.Printf("出口观测后台任务异常: %v", v)
		s.errors.RecordPanic("egress", v, debug.Stack(), nil)
	}
}

// RunEgress looks after exit address observation until ctx ends.
func (s *Server) RunEgress(ctx context.Context) {
	defer s.containEgress()
	e := s.egress
	if e == nil {
		return
	}
	minute := time.NewTicker(time.Minute)
	defer minute.Stop()
	// The first check waits for the listeners.
	check := time.NewTimer(5 * time.Second)
	defer check.Stop()
	region := regionProblem(e.cfg.Geo.Status())
	for {
		select {
		case <-ctx.Done():
			return
		case <-minute.C:
			s.flushEgressViews(false)
			if now := regionProblem(e.cfg.Geo.Status()); now != region {
				if region = now; now != "" {
					log.Print(now)
					s.ReportProblem("egress", now)
				}
			}
		case <-check.C:
			if e.collecting() {
				s.checkEgressEntries(ctx)
			}
			check.Reset(egressCheckEvery)
		}
	}
}
