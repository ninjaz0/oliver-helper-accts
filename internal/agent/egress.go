package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/egress"
)

// Exit address observation, see docs/egress-ip. While this program runs and a
// user is signed in, every five seconds one request per address family lets
// the ACCTS entry see where this computer connects from. The program neither
// learns nor sends an address, and nothing here touches the login, hosting or
// any other business state.

const (
	egressAskTimeout = 10 * time.Second
	egressEndTimeout = 1500 * time.Millisecond
	// egressTick bounds how long a wake-up from sleep goes unnoticed.
	egressTick = time.Second
	// egressLockRetry: another process with this data directory still observes.
	egressLockRetry = 500 * time.Millisecond
	// How long to wait after an answer that will not change soon.
	egressDenied    = 5 * time.Minute
	egressOff       = 10 * time.Minute
	egressOldServer = 30 * time.Minute
)

// egressLogin is the signed-in device that observations belong to.
type egressLogin struct {
	server string
	token  string          // password login, or
	cert   tls.Certificate // an enrolled certificate
	roots  *x509.CertPool  // nil = the system's
	// key changes with anything that connections depend on, also when the
	// same user signs in again or the server's CA is replaced.
	key [sha256.Size]byte
}

func loadEgressLogin(server, caPath string, insecure bool, tokenPath, identityPath string) (egressLogin, bool) {
	if _, err := ValidateServerURL(server, insecure); err != nil {
		return egressLogin{}, false
	}
	l := egressLogin{server: strings.TrimSuffix(server, "/")}
	var secret []byte
	if raw, err := readRegularFile(tokenPath); err == nil && len(bytes.TrimSpace(raw)) > 0 {
		secret = bytes.TrimSpace(raw)
		l.token = string(secret)
	} else if l.cert, _, err = LoadOrCreateIdentity(identityPath, false); err == nil {
		secret = l.cert.Certificate[0]
	} else {
		return egressLogin{}, false
	}
	var ca []byte
	if caPath != "" {
		var err error
		if ca, err = os.ReadFile(caPath); err == nil {
			l.roots, err = parseRoots(ca)
		}
		if err != nil {
			return egressLogin{}, false
		}
	}
	l.key = sha256.Sum256(bytes.Join([][]byte{[]byte(l.server), secret, ca}, []byte{0}))
	return l, true
}

// client talks to the main site with the device credentials.
func (l egressLogin) client() *http.Client {
	if l.token != "" {
		return bearerClient(l.token, l.roots)
	}
	return mtlsClient(l.cert, l.roots)
}

// egressCollector observes for whoever is signed in.
type egressCollector struct {
	// login returns who that is. It is asked again before anything is sent,
	// and every few seconds in any case.
	login func() (egressLogin, bool)
	// wake says that the answer may have changed.
	wake <-chan struct{}
	// lock keeps other processes with the same data directory from observing
	// at the same time.
	lock  func() (release func(), err error)
	log   func(text string)
	crash func(detail string)
	// answer keeps whether the server observes, see EgressObserved.
	answer func(server string, on bool)

	// Replaced in tests.
	client func(egressLogin) *http.Client
	dial   func(ctx context.Context, network, addr string) (net.Conn, error)
	proxy  func(*http.Request) (*url.URL, error)
	wall   func() time.Time

	said string // the latest log line
	ends sync.WaitGroup
}

func newEgressCollector(dir string, login func() (egressLogin, bool), wake <-chan struct{}) *egressCollector {
	return &egressCollector{
		login: login,
		wake:  wake,
		lock: func() (func(), error) {
			release, err := acquireFileLock(filepath.Join(dir, "egress.lock"))
			if errors.Is(err, os.ErrInvalid) {
				return func() {}, nil // no file locks on this platform
			}
			return release, err
		},
		log:    func(text string) { _ = ProcessLog(dir, "agent").Line("INFO", "egress", text) },
		crash:  func(detail string) { RecordCrash(dir, "agent", "recovered_panic", 0, detail) },
		answer: func(server string, on bool) { keepEgressAnswer(dir, server, on) },
		client: egressLogin.client,
		dial:   (&net.Dialer{}).DialContext,
		proxy:  systemProxyFunc,
		wall:   time.Now,
	}
}

// egressOnFile names the server whose latest answer was that it observes.
// The observer may be the Core, a service or a helper of the desktop shell, and
// all of them share the data directory with the windows.
const egressOnFile = "egress-on"

// EgressObserved reports whether server observes the exit addresses of the
// device at dir. It is false until the server has said so.
func EgressObserved(dir, server string) bool {
	raw, err := os.ReadFile(filepath.Join(dir, egressOnFile))
	return err == nil && server != "" && string(raw) == strings.TrimRight(server, "/")
}

// A failure is made good by the next answer, a few minutes later.
func keepEgressAnswer(dir, server string, on bool) {
	path := filepath.Join(dir, egressOnFile)
	switch {
	case !on:
		_ = os.Remove(path)
	case !EgressObserved(dir, server):
		_ = atomicWriteFile(path, []byte(strings.TrimRight(server, "/")), 0o600)
	}
}

// contain keeps a mistake in here from ending the process, which may be
// hosting an account. Deferred only.
func (e *egressCollector) contain() {
	if v := recover(); v != nil {
		e.crash(fmt.Sprint(v) + "\n" + string(debug.Stack()))
	}
}

// run observes until ctx ends. When it returns, nothing is sent any more.
func (e *egressCollector) run(ctx context.Context) {
	defer e.ends.Wait()
	defer e.contain()
	for ctx.Err() == nil {
		wait := egress.Interval
		if who, ok := e.login(); ok {
			if release, err := e.lock(); err == nil {
				e.observe(ctx, who, release)
				continue
			}
			wait = egressLockRetry
		}
		select {
		case <-ctx.Done():
		case <-e.wake:
		case <-time.After(wait):
		}
	}
}

// say logs what changed. No line names an address: errors of package net
// contain the one of this computer.
func (e *egressCollector) say(text string) {
	if text != e.said {
		e.said = text
		e.log(text)
	}
}

// observe works for one login until it changes or ctx ends.
func (e *egressCollector) observe(ctx context.Context, who egressLogin, release func()) {
	r := &egressRun{egressCollector: e, who: who, site: e.client(who), resume: tls.NewLRUClientSessionCache(4), done: make(chan func())}
	r.parent, r.stop = context.WithCancel(ctx)
	r.ctx, r.cancel = context.WithCancel(r.parent)
	defer r.finish(release)

	r.last, r.lastWall = time.Now(), e.wall().Round(0)
	r.askAt = r.last
	timer := time.NewTimer(0)
	defer timer.Stop()
	looked := r.last
	for woken := false; ; {
		now := time.Now()
		if r.slept(now) {
			// The connections are dead and the rounds no longer fit the time
			// that has passed. Start with a new round 1 right away.
			r.reset()
			r.askAt = now
		}
		ask := !r.asking && !now.Before(r.askAt) && !now.Before(r.limited)
		round := r.session != "" && !now.Before(r.next)
		if ask || round || woken || now.Sub(looked) >= egress.Interval {
			looked = now
			if current, ok := e.login(); !ok || current.key != who.key {
				return
			}
		}
		if ask {
			r.ask()
		}
		if round {
			r.round(now)
		}
		wait := egressTick
		if !r.asking {
			wait = min(wait, max(r.askAt.Sub(now), r.limited.Sub(now)))
		}
		if r.session != "" {
			wait = min(wait, r.next.Sub(now))
		}
		timer.Reset(wait)
		woken = false
		select {
		case <-ctx.Done():
			return
		case <-e.wake:
			woken = true
		case apply := <-r.done:
			apply()
		case <-timer.C:
		}
	}
}

// egressRun is the work for one login. Only the loop in observe touches it.
// Requests run beside it and hand back what to do with their result.
type egressRun struct {
	*egressCollector
	who    egressLogin
	site   *http.Client
	resume tls.ClientSessionCache

	parent context.Context
	stop   context.CancelFunc
	work   sync.WaitGroup
	done   chan func()

	// ctx covers the requests of the current session. epoch changes with it,
	// so that a late result is not applied to the next one.
	ctx    context.Context
	cancel context.CancelFunc
	epoch  int

	session  string
	entries  map[egress.Family]egress.Entry
	families [len(egress.Families)]egressFamily

	start, sent, next time.Time // of round 1, the latest round, the next round
	seq               int64     // the latest round

	askAt   time.Time
	limited time.Time // no negotiation before this, by order of the server
	asking  bool
	misses  int // negotiations without an answer in a row

	last, lastWall time.Time
}

type egressFamily struct {
	busy    bool
	pause   time.Time // set by an explicit rate limit
	refused int64     // the round whose ticket the entry did not accept
	// How often the ticket was refused, and how often the session had to
	// start over, since the last accepted sample.
	strikes, resyncs int

	good, total int // since the last summary
	trouble     string
}

// slept notices that the computer was asleep, the process suspended or the
// clock changed. The monotonic clock stands still during sleep on macOS and
// Linux, but not on Windows.
func (r *egressRun) slept(now time.Time) bool {
	wall := r.wall().Round(0)
	passed := now.Sub(r.last)
	jump := wall.Sub(r.lastWall) - passed
	r.last, r.lastWall = now, wall
	return passed > 2*egress.Interval || jump.Abs() > egress.Budget
}

// reset forgets the session and cancels everything under way.
func (r *egressRun) reset() {
	r.cancel()
	r.ctx, r.cancel = context.WithCancel(r.parent)
	r.epoch++
	r.session, r.entries, r.asking = "", nil, false
	for i := range r.families {
		r.families[i].refused = 0
	}
}

func (r *egressRun) spawn(request func() (apply func()), onPanic func()) {
	r.work.Go(func() {
		done := false
		defer func() {
			if !done && onPanic != nil {
				select {
				case r.done <- onPanic:
				case <-r.parent.Done():
				}
			}
		}()
		defer r.contain()
		apply := request()
		done = true
		select {
		case r.done <- apply:
		case <-r.parent.Done():
		}
	})
}

// ask starts a session on the main site, or renews its tickets while the
// rounds go on.
func (r *egressRun) ask() {
	r.asking = true
	ctx, epoch, session := r.ctx, r.epoch, r.session
	finish := func(res egress.SessionResponse, got egressReply) {
		if epoch == r.epoch {
			r.asking = false
			r.answered(res, got)
		}
	}
	r.spawn(func() func() {
		var res egress.SessionResponse
		got := r.post(ctx, egress.SessionPath, egress.SessionRequest{Session: session}, &res)
		return func() { finish(res, got) }
	}, func() {
		finish(egress.SessionResponse{}, egressReply{err: errors.New("egress ask panic")})
	})
}

func (r *egressRun) answered(res egress.SessionResponse, got egressReply) {
	now := time.Now()
	if got.status == http.StatusOK && res.Enabled && res.Session != "" {
		entries := map[egress.Family]egress.Entry{}
		for _, entry := range res.Entries {
			if entry.Ticket != "" && egress.TrustedEntry(r.who.server, entry.Origin, entry.Family) {
				entries[entry.Family] = entry
			}
		}
		if len(entries) == 0 {
			r.pause(egressOff, "服务器给出的观测入口不受信任")
			return
		}
		r.misses = 0
		r.answer(r.who.server, true)
		if res.Session == r.session {
			r.summarize()
		} else {
			r.reset()
			r.session, r.start, r.next, r.seq = res.Session, now, now, 0
			r.say("出口观测已开始")
		}
		r.entries = entries
		renew := time.Duration(res.RenewAfterMs) * time.Millisecond
		r.askAt = now.Add(min(max(renew, time.Minute), egress.TicketTTL-time.Minute))
		// A server that restarted has forgotten the tickets. Repeat the round
		// they were refused in, there is still time.
		for i := range r.families {
			if f := &r.families[i]; r.seq > 0 && f.refused == r.seq {
				r.report(i)
			}
		}
		return
	}
	switch got.status {
	case http.StatusOK:
		if got.err == nil && !res.Enabled {
			wait := time.Duration(res.RetryAfterMs) * time.Millisecond
			r.answer(r.who.server, false)
			r.pause(min(max(wait, time.Minute), time.Hour), "服务器没有启用出口观测")
			return
		}
		r.pause(egressOldServer, "服务器版本不支持出口观测")
	case http.StatusNotFound, http.StatusMethodNotAllowed:
		r.answer(r.who.server, false)
		r.pause(egressOldServer, "服务器版本不支持出口观测")
	case http.StatusUnauthorized, http.StatusForbidden:
		r.pause(egressDenied, "服务器拒绝为本设备观测出口")
	case http.StatusTooManyRequests:
		r.limited = now.Add(got.retry)
	case 0:
		// Nobody answered. Asking costs no more than a round, and the network
		// may be back any moment.
		r.askAt = now.Add(min(time.Second<<min(r.misses, 3), egress.Interval))
		r.misses++
	default:
		r.askAt = now.Add(spread(egress.Interval << min(r.misses, 4)))
		r.misses++
	}
}

// pause gives up the session for now.
func (r *egressRun) pause(wait time.Duration, why string) {
	r.reset()
	r.askAt = time.Now().Add(spread(wait))
	r.say(why)
}

// round sends one request per family. Its number follows from the time, so
// missed rounds are skipped and never caught up on.
func (r *egressRun) round(now time.Time) {
	r.seq = max(r.seq, int64((now.Sub(r.start)+egress.Interval/2)/egress.Interval)) + 1
	r.sent, r.next = now, r.start.Add(time.Duration(r.seq)*egress.Interval)
	for i := range r.families {
		r.report(i)
	}
}

func (r *egressRun) report(i int) {
	f := &r.families[i]
	entry, ok := r.entries[egress.Families[i]]
	now, deadline := time.Now(), r.sent.Add(egress.Budget)
	if !ok || f.busy || now.Before(f.pause) || !now.Before(deadline) {
		return
	}
	f.busy, f.refused = true, 0
	f.total++
	ctx, epoch, seq := r.ctx, r.epoch, r.seq
	finish := func(got egressReply) {
		f.busy = false
		if epoch == r.epoch {
			r.reported(i, entry, seq, got)
		} else if r.seq > 0 {
			// It kept the first round of the next session waiting.
			r.report(i)
		}
	}
	r.spawn(func() func() {
		ctx, cancel := context.WithDeadline(ctx, deadline)
		defer cancel()
		got := r.send(ctx, entry, seq)
		return func() { finish(got) }
	}, func() {
		f.strikes++
		// Back off after a panic so a persistent fault does not flood crash
		// logs every 5 seconds, while still self-healing in the same process.
		f.pause = time.Now().Add(min(egress.Interval<<min(f.strikes+1, 6), egress.TicketTTL))
		finish(egressReply{err: errors.New("egress sample panic")})
	})
}

func (r *egressRun) reported(i int, entry egress.Entry, seq int64, got egressReply) {
	f, now := &r.families[i], time.Now()
	if got.status == http.StatusNoContent {
		f.good++
		f.strikes, f.resyncs = 0, 0
		return
	}
	f.trouble = got.trouble()
	switch {
	case got.status == http.StatusTooManyRequests:
		f.pause = now.Add(got.retry)
	case got.status == http.StatusConflict && got.code == egress.CodeResync:
		// The session is over for both families, whichever heard of it first.
		for i := range r.families {
			r.families[i].resyncs++
		}
		r.reset()
		r.askAt = now.Add(egressBackoff(f.resyncs))
	case got.status == http.StatusUnauthorized && entry.Ticket != r.entries[entry.Family].Ticket:
		// Renewed while this was under way.
		if seq == r.seq {
			r.report(i)
		}
	case got.status == http.StatusUnauthorized:
		// answered repeats the round if there still is time.
		f.refused = seq
		f.strikes++
		if !r.asking {
			r.askAt = earlier(r.askAt, now.Add(egressBackoff(f.strikes)))
		}
	}
}

func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// egressBackoff returns how long to wait before asking for new tickets early:
// not at all after the first refusal, then longer and longer.
func egressBackoff(refusals int) time.Duration {
	if refusals <= 1 {
		return 0
	}
	return spread(min(egress.Interval<<min(refusals-2, 10), egress.TicketTTL))
}

// finish ends the session. Whoever holds the lock next may already start,
// its session replaces this one.
func (r *egressRun) finish(release func()) {
	r.stop()
	r.work.Wait()
	release()
	r.summarize()
	if r.session == "" {
		r.site.CloseIdleConnections()
		return
	}
	r.say("出口观测已停止")
	r.ends.Go(func() {
		defer r.contain()
		ctx, cancel := context.WithTimeout(context.Background(), egressEndTimeout)
		defer cancel()
		r.post(ctx, egress.EndPath, egress.EndRequest{Session: r.session}, nil)
	})
}

func (r *egressRun) summarize() {
	var parts []string
	for i, fam := range egress.Families {
		f := &r.families[i]
		switch {
		case f.total == 0:
			continue
		case 2*f.good >= f.total:
			parts = append(parts, fam.String()+" 正常")
		default:
			parts = append(parts, fam.String()+" 无有效样本（"+f.trouble+"）")
		}
		f.good, f.total = 0, 0
	}
	if len(parts) > 0 {
		r.say("出口观测：" + strings.Join(parts, "，"))
	}
}

// egressReply is what came of one request.
type egressReply struct {
	status int // 0: no answer
	code   string
	retry  time.Duration
	err    error
}

func (g egressReply) trouble() string {
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var op *net.OpError
	switch {
	case g.status != 0:
		return "HTTP " + strconv.Itoa(g.status)
	case errors.Is(g.err, context.DeadlineExceeded):
		return "超时"
	case errors.As(g.err, &cert):
		return "证书校验失败"
	case errors.As(g.err, &op) && op.Op == "proxyconnect":
		return "代理连接失败"
	case errors.As(g.err, &dns):
		return "解析失败"
	case errors.As(g.err, &op) && op.Op == "dial":
		return "连接失败"
	}
	return "请求失败"
}

// post sends a control request to the main site.
func (r *egressRun) post(ctx context.Context, path string, in, out any) egressReply {
	ctx, cancel := context.WithTimeout(ctx, egressAskTimeout)
	defer cancel()
	// These requests are minutes apart. Keep no connection in between.
	defer r.site.CloseIdleConnections()
	raw, err := json.Marshal(in)
	if err != nil {
		return egressReply{err: err}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.who.server+path, bytes.NewReader(raw))
	if err != nil {
		return egressReply{err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := r.site.Do(req)
	if err != nil {
		return egressReply{err: err}
	}
	defer res.Body.Close()
	got := egressReply{status: res.StatusCode, retry: retryAfter(res.Header)}
	if out != nil && res.StatusCode == http.StatusOK {
		var syntax *json.SyntaxError
		var kind *json.UnmarshalTypeError
		got.err = json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(out)
		if got.err != nil && !errors.As(got.err, &syntax) && !errors.As(got.err, &kind) {
			got.status = 0 // The connection broke off, which is as good as no answer.
		}
	}
	return got
}

func sameOrigin(a, b string) bool {
	u1, err1 := url.Parse(a)
	u2, err2 := url.Parse(b)
	if err1 != nil || err2 != nil || u1.Hostname() == "" || u2.Hostname() == "" {
		return false
	}
	portOf := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		if strings.EqualFold(u.Scheme, "https") {
			return "443"
		}
		return "80"
	}
	h1 := strings.TrimSuffix(strings.ToLower(u1.Hostname()), ".")
	h2 := strings.TrimSuffix(strings.ToLower(u2.Hostname()), ".")
	return strings.EqualFold(u1.Scheme, u2.Scheme) && h1 == h2 && portOf(u1) == portOf(u2)
}

// send makes one observation. The connection is what is being observed, so it
// is always a new one, and it takes the path the main site would be reached
// by: a proxy that fails is not bypassed.
func (r *egressRun) send(ctx context.Context, entry egress.Entry, seq int64) egressReply {
	raw, err := json.Marshal(egress.ObserveRequest{RoundSeq: seq})
	if err != nil {
		return egressReply{err: err}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, entry.Origin+egress.ObservePath, bytes.NewReader(raw))
	if err != nil {
		return egressReply{err: err}
	}
	req.Header.Set("Authorization", "Bearer "+entry.Ticket)
	req.Header.Set("Content-Type", "application/json")
	via, err := r.proxy(req)
	if err != nil {
		return egressReply{err: err}
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: r.who.roots, ClientSessionCache: r.resume}
	// Present the mTLS device certificate ONLY to the exact same origin as the
	// enrolled agent server, never to family subdomains (v4./v6.).
	if r.who.token == "" && len(r.who.cert.Certificate) > 0 && sameOrigin(r.who.server, entry.Origin) {
		tlsCfg.Certificates = []tls.Certificate{r.who.cert}
	}
	tr := &http.Transport{
		Proxy: http.ProxyURL(via),
		DialContext: func(_ context.Context, network, addr string) (conn net.Conn, err error) {
			// A proxy may be reached over either family, only the last leg to
			// the entry counts. The transport would let the dial and the
			// handshake outlive the request, here both end with it.
			if via == nil {
				conn, err = r.dial(ctx, entry.Family.Network("tcp"), addr)
			}
			if via != nil || err != nil && entry.Family == egress.V4 {
				// A network without IPv4 reaches the entry through a gateway
				// that translates, and arrives there with its IPv4 address.
				conn, err = r.dial(ctx, network, addr)
			}
			if err == nil {
				context.AfterFunc(ctx, func() { conn.Close() })
			}
			return conn, err
		},
		TLSClientConfig:        tlsCfg,
		Protocols:              protocols,
		DisableKeepAlives:      true,
		DisableCompression:     true,
		MaxResponseHeaderBytes: 32 << 10,
	}
	if via != nil && strings.EqualFold(via.Scheme, "https") {
		// The transport would use TLSClientConfig for the proxy's own handshake
		// as well. With a proxy it calls this for that leg only, and still
		// uses TLSClientConfig for the entry at the end of the tunnel.
		tr.DialTLSContext = func(_ context.Context, network, addr string) (net.Conn, error) {
			raw, err := tr.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			// addr has an international name in the form certificates use.
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				raw.Close()
				return nil, err
			}
			conn := tls.Client(raw, &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: r.who.roots, ServerName: host})
			if err := conn.HandshakeContext(ctx); err != nil {
				raw.Close()
				return nil, err
			}
			return conn, nil
		}
	}
	// Not through http.Client: no redirects, no cookies.
	res, err := tr.RoundTrip(req)
	if err != nil {
		return egressReply{err: err}
	}
	defer res.Body.Close()
	got := egressReply{status: res.StatusCode, retry: retryAfter(res.Header)}
	var refusal egress.Refusal
	if res.StatusCode >= 400 && json.NewDecoder(io.LimitReader(res.Body, 4<<10)).Decode(&refusal) == nil {
		got.code = refusal.Code
	}
	return got
}

// retryAfter reads a Retry-After header. It only matters for answers that
// limit the rate, which should have one.
func retryAfter(h http.Header) time.Duration {
	wait := time.Minute
	if n, err := strconv.Atoi(h.Get("Retry-After")); err == nil {
		wait = time.Duration(min(n, 3600)) * time.Second
	} else if at, err := http.ParseTime(h.Get("Retry-After")); err == nil {
		wait = time.Until(at)
	}
	return min(max(wait, egress.Interval), time.Hour)
}

// spread keeps computers that were turned away together from coming back
// together.
func spread(d time.Duration) time.Duration { return d - d/10 + rand.N(d/5+1) }

// egressLogin returns the device to observe for. There is none before the
// first sign-in, after signing out, while either is under way, and while the
// server rejects the credentials.
func (c *Core) egressLogin() (egressLogin, bool) {
	c.mu.Lock()
	cfg, ok := c.cfg, !c.egressHold && c.cfg.DeviceID != "" && c.canAuthenticateUploadLocked()
	c.mu.Unlock()
	if !ok {
		return egressLogin{}, false
	}
	return loadEgressLogin(cfg.ServerURL, cfg.CAPath, cfg.InsecureLocal, c.tokenPath, c.identityPath)
}

// holdEgress pauses observation while the login changes. Afterwards it goes on
// at once for whoever is signed in then.
func (c *Core) holdEgress(hold bool) {
	c.mu.Lock()
	c.egressHold = hold
	c.mu.Unlock()
	c.wakeEgress()
}

func (c *Core) wakeEgress() {
	select {
	case c.egressWake <- struct{}{}:
	default:
	}
}

// ObserveEgress observes for the device that is signed in at dir until ctx
// ends. The desktop shell runs it as a separate process while no Core does. It
// reads the login again before every round and changes nothing.
func ObserveEgress(ctx context.Context, dir, identityPath string) {
	if identityPath == "" {
		identityPath = filepath.Join(dir, "device.pem")
	}
	c := &Core{stateDir: dir, identityPath: identityPath, tokenPath: filepath.Join(dir, "device-token")}
	newEgressCollector(dir, func() (egressLogin, bool) {
		c.mu.Lock()
		err := c.loadConfig()
		c.mu.Unlock()
		if err != nil {
			return egressLogin{}, false
		}
		return c.egressLogin()
	}, nil).run(ctx)
}

// ObserveEgressCLI observes for the enrolled certificate that accts-agent run
// uses, until ctx ends.
func ObserveEgressCLI(ctx context.Context, dir, server, caPath string, insecure bool, identityPath string) {
	newEgressCollector(dir, func() (egressLogin, bool) {
		return loadEgressLogin(server, caPath, insecure, "", identityPath)
	}, nil).run(ctx)
}
