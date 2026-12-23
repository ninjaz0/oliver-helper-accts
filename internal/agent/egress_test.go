package agent

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/egress"
)

const simHost = "accts.test"

// simCert is valid for the main site and both entries, also in the year 2000,
// where the clock of a synctest bubble starts.
var simCert = sync.OnceValues(func() (tls.Certificate, *x509.CertPool) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Date(1990, 1, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:     time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC),
		DNSNames:     []string{simHost, "v4." + simHost, "v6." + simHost, "xn--fiqs8s." + simHost},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		panic(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		panic(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
})

// egressSim is an ACCTS server in memory and the computer that talks to it.
// It writes down every request it receives, with the time in seconds.
type egressSim struct {
	t      *testing.T
	begun  time.Time
	conns  chan net.Conn
	closed chan struct{}
	wake   chan struct{}
	lock   chan struct{}

	mu       sync.Mutex
	seen     []string
	logs     []string
	answers  []bool
	crashes  []string
	dials    []string
	sessions int
	tickets  map[string]string // ticket -> "session family"
	token    string            // who is signed in, "" = nobody
	skew     time.Duration     // error of the wall clock
	freeze   time.Duration     // suspends the process once
	broken   string            // where to panic
	onlyV4   bool              // one entry, on the main site itself

	// Overrides. dialing may take its time, return a connection or an error.
	// The others return true when they have answered.
	dialing func(ctx context.Context, host string) (net.Conn, error)
	asked   func(w http.ResponseWriter, resume string) bool
	sampled func(w http.ResponseWriter, r *http.Request, fam string, round int64) bool
}

func runEgressSim(t *testing.T, test func(s *egressSim)) {
	cert, _ := simCert() // not on the clock of the bubble
	synctest.Test(t, func(t *testing.T) {
		s := &egressSim{t: t, begun: time.Now(), conns: make(chan net.Conn), closed: make(chan struct{}),
			wake: make(chan struct{}, 1), lock: make(chan struct{}, 1), tickets: map[string]string{}}
		srv := &http.Server{Handler: s, ErrorLog: log.New(io.Discard, "", 0)}
		served := make(chan struct{})
		go func() {
			defer close(served)
			// Tickets for session resumption would need a pipe with a buffer.
			_ = srv.Serve(tls.NewListener(s, &tls.Config{Certificates: []tls.Certificate{cert}, SessionTicketsDisabled: true}))
		}()
		t.Cleanup(func() {
			srv.Close()
			<-served
		})
		test(s)
	})
}

func (s *egressSim) Accept() (net.Conn, error) {
	select {
	case c := <-s.conns:
		return c, nil
	case <-s.closed:
		return nil, net.ErrClosed
	}
}
func (s *egressSim) Close() error   { close(s.closed); return nil }
func (s *egressSim) Addr() net.Addr { return &net.TCPAddr{} }

func (s *egressSim) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, _ := net.SplitHostPort(addr)
	s.mu.Lock()
	s.dials = append(s.dials, network+" "+host)
	hook := s.dialing
	s.mu.Unlock()
	if hook != nil {
		if c, err := hook(ctx, host); c != nil || err != nil {
			return c, err
		}
	}
	client, server := net.Pipe()
	select {
	case s.conns <- server:
		return client, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *egressSim) note(format string, args ...any) {
	at := strconv.FormatFloat(time.Since(s.begun).Seconds(), 'f', -1, 64)
	s.set(func() { s.seen = append(s.seen, at+" "+fmt.Sprintf(format, args...)) })
}

// set changes the simulation while it runs.
func (s *egressSim) set(change func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change()
}

func (s *egressSim) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	asked, sampled := s.asked, s.sampled
	s.mu.Unlock()
	auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	switch r.Method + " " + r.Host + r.URL.String() {
	case "POST " + simHost + egress.SessionPath:
		var body egress.SessionRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.note("ask %s %s", auth, body.Session)
		if asked == nil || !asked(w, body.Session) {
			s.answer(w, body.Session)
		}
	case "POST " + simHost + egress.EndPath:
		var body egress.EndRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.note("end %s %s", auth, body.Session)
	case "POST v4." + simHost + egress.ObservePath, "POST v6." + simHost + egress.ObservePath, "POST " + simHost + egress.ObservePath:
		var body egress.ObserveRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		fam, _, _ := strings.Cut(r.Host, ".")
		if r.Host == simHost {
			fam = "v4"
		}
		if r.ProtoMajor != 1 || !r.Close || len(r.Cookies()) > 0 || len(r.TLS.PeerCertificates) > 0 {
			s.t.Errorf("unexpected request: %v %v", r.Proto, r.Header)
		}
		s.mu.Lock()
		session, ok := strings.CutSuffix(s.tickets[auth], " "+fam)
		s.mu.Unlock()
		switch {
		case !ok:
			s.note("- %s %d", fam, body.RoundSeq)
			refuse(w, http.StatusUnauthorized, egress.CodeTicket)
		default:
			s.note("%s %s %d", session, fam, body.RoundSeq)
			if sampled == nil || !sampled(w, r, fam, body.RoundSeq) {
				w.WriteHeader(http.StatusNoContent)
			}
		}
	default:
		s.t.Errorf("unexpected request: %s %s%s", r.Method, r.Host, r.URL)
	}
}

func refuse(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(egress.Refusal{Code: code})
}

// answer issues tickets like the real server does.
func (s *egressSim) answer(w http.ResponseWriter, resume string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if resume == "" {
		s.sessions++
		resume = "s" + strconv.Itoa(s.sessions)
	}
	out := egress.SessionResponse{Enabled: true, Session: resume, RenewAfterMs: (8 * time.Minute).Milliseconds()}
	for _, fam := range egress.Families {
		name, ticket := fam.Network("v"), rand.Text()
		origin := "https://" + name + "." + simHost
		if s.onlyV4 {
			origin = "https://" + simHost
			if fam == egress.V6 {
				continue
			}
		}
		s.tickets[ticket] = resume + " " + name
		out.Entries = append(out.Entries, egress.Entry{Family: fam, Origin: origin, Ticket: ticket})
	}
	_ = json.NewEncoder(w).Encode(out)
}

func (s *egressSim) signIn(token string) {
	s.set(func() { s.token = token })
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// start runs a collector on the simulated computer until stop is called.
func (s *egressSim) start() (stop func()) {
	_, roots := simCert()
	e := &egressCollector{
		wake: s.wake,
		login: func() (egressLogin, bool) {
			s.mu.Lock()
			token, freeze, broken := s.token, s.freeze, s.broken
			s.freeze = 0
			s.mu.Unlock()
			if broken == "loop" {
				panic("in the loop")
			}
			time.Sleep(freeze)
			return egressLogin{server: "https://" + simHost, token: token, roots: roots, key: sha256.Sum256([]byte(token))}, token != ""
		},
		lock: func() (func(), error) {
			select {
			case s.lock <- struct{}{}:
				return func() { <-s.lock }, nil
			default:
				return nil, errors.New("held")
			}
		},
		log:   func(text string) { s.set(func() { s.logs = append(s.logs, text) }) },
		answer: func(server string, on bool) { s.set(func() { s.answers = append(s.answers, on) }) },
		crash: func(detail string) { s.set(func() { s.crashes = append(s.crashes, detail) }) },
		client: func(l egressLogin) *http.Client {
			hc := l.client()
			tr := hc.Transport.(*bearerRoundTripper).base.(*http.Transport)
			tr.Proxy, tr.DialContext = nil, s.dial
			return hc
		},
		dial: s.dial,
		proxy: func(*http.Request) (*url.URL, error) {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.broken == "request" {
				panic("in a request")
			}
			return nil, nil
		},
		wall: func() time.Time {
			s.mu.Lock()
			defer s.mu.Unlock()
			return time.Now().Add(s.skew)
		},
	}
	ctx, cancel := context.WithCancel(s.t.Context())
	done := make(chan struct{})
	go func() { defer close(done); e.run(ctx) }()
	stop = sync.OnceFunc(func() { cancel(); <-done })
	s.t.Cleanup(stop)
	return stop
}

// after lets sec seconds pass and returns the requests of that time. IPv4
// comes first within a round, although both run at the same time.
func (s *egressSim) after(sec float64) []string {
	time.Sleep(time.Duration(sec * float64(time.Second)))
	synctest.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	got := s.seen
	s.seen = nil
	return inOrder(got)
}

func inOrder(lines []string) []string {
	for i := 1; i < len(lines); i++ {
		if a, b := lines[i-1], lines[i]; a != b && strings.Replace(a, " v6 ", " v4 ", 1) == b {
			lines[i-1], lines[i] = b, a
		}
	}
	return lines
}

func (s *egressSim) want(sec float64, want ...string) {
	s.t.Helper()
	if got := s.after(sec); !slices.Equal(got, want) {
		s.t.Fatalf("requests\n got  %s\n want %s", strings.Join(got, " | "), strings.Join(want, " | "))
	}
}

// wantAnyOrder is for requests that overtake each other.
func (s *egressSim) wantAnyOrder(sec float64, want ...string) {
	s.t.Helper()
	got := s.after(sec)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		s.t.Fatalf("requests\n got  %s\n want %s", strings.Join(got, " | "), strings.Join(want, " | "))
	}
}

// rounds lists both families of n rounds, five seconds apart.
func rounds(from float64, session string, first, n int) (out []string) {
	for i := range n {
		at := strconv.FormatFloat(from+float64(5*i), 'f', -1, 64)
		for _, fam := range []string{"v4", "v6"} {
			out = append(out, fmt.Sprintf("%s %s %s %d", at, session, fam, first+i))
		}
	}
	return out
}

func matching(lines []string, part string) (out []string) {
	for _, line := range lines {
		if strings.Contains(line, part) {
			out = append(out, line)
		}
	}
	return inOrder(out)
}

// Acceptance 1 and 5: nothing before the sign-in and after the sign-out, the
// first round right after the sign-in, and never a ticket of the user before.
func TestEgressFollowsTheLogin(t *testing.T) {
	runEgressSim(t, func(s *egressSim) {
		stop := s.start()
		s.want(33)
		s.signIn("anna")
		s.want(6, append([]string{"33 ask anna "}, rounds(33, "s1", 1, 2)...)...)
		s.signIn("")
		s.want(60, "39 end anna s1")
		s.signIn("anna")
		s.want(3, append([]string{"99 ask anna "}, rounds(99, "s2", 1, 1)...)...)

		// IPv6 of the first user is still on its way when the second signs in.
		s.set(func() {
			s.dialing = func(ctx context.Context, host string) (net.Conn, error) {
				if host == "v6."+simHost {
					time.Sleep(time.Second) // ignores the cancellation
				}
				return nil, nil
			}
		})
		time.Sleep(2500 * time.Millisecond)
		s.signIn("berta")
		s.wantAnyOrder(2, "104 s2 v4 2", "104.5 end anna s2", "104.5 ask berta ", "104.5 s3 v4 1", "105.5 s3 v6 1")
		stop()
		s.want(60, "106.5 end berta s3")
	})
}

// Acceptance 8, 12 and 16: a new connection per family every five seconds,
// however long the other family takes, and at most one at a time.
func TestEgressKeepsItsPace(t *testing.T) {
	for _, stuck := range []string{"dial", "handshake", "answer"} {
		t.Run(stuck, func(t *testing.T) {
			runEgressSim(t, func(s *egressSim) {
				var open, most int
				s.dialing = func(ctx context.Context, host string) (net.Conn, error) {
					switch {
					case host == "v4."+simHost:
						time.Sleep(2 * time.Second)
					case host != "v6."+simHost || stuck == "answer":
					case stuck == "handshake":
						client, server := net.Pipe()
						go io.Copy(io.Discard, server)
						return client, nil
					default:
						s.set(func() { open++; most = max(most, open) })
						defer s.set(func() { open-- })
						<-ctx.Done()
						return nil, ctx.Err()
					}
					return nil, nil
				}
				s.sampled = func(_ http.ResponseWriter, r *http.Request, fam string, _ int64) bool {
					if fam == "v6" {
						<-r.Context().Done()
					}
					return false
				}
				s.token = "anna"
				s.start()
				got := s.after(59)
				var want []string
				for i := range 12 {
					want = append(want, fmt.Sprintf("%d s1 v4 %d", 5*i+2, i+1))
				}
				if v4 := matching(got, "v4"); !slices.Equal(v4, want) {
					t.Fatalf("IPv4\n got  %v\n want %v", v4, want)
				}
				if v6 := matching(got, "v6"); (len(v6) == 12) != (stuck == "answer") || len(matching(got, "ask")) != 1 {
					t.Fatal("requests", got)
				}
				if n4, n6 := len(matching(s.dials, "tcp4 v4."+simHost)), len(matching(s.dials, "tcp6 v6."+simHost)); n4 != 12 || n6 != 12 || most > 1 {
					t.Fatal("connections", n4, n6, most)
				}
			})
		})
	}
}

// The deployment without IPv6: one request per round, to the main site, still
// with a ticket and on a connection of its own.
func TestEgressWithOneFamily(t *testing.T) {
	runEgressSim(t, func(s *egressSim) {
		s.token, s.onlyV4 = "anna", true
		stop := s.start()
		s.want(11, "0 ask anna ", "0 s1 v4 1", "5 s1 v4 2", "10 s1 v4 3")
		s.mu.Lock()
		dials := slices.Clone(s.dials)
		s.mu.Unlock()
		if !slices.Equal(dials, []string{"tcp " + simHost, "tcp4 " + simHost, "tcp4 " + simHost, "tcp4 " + simHost}) {
			t.Fatal("connections", dials)
		}
		s.after(470)
		stop()
		s.mu.Lock()
		defer s.mu.Unlock()
		if !slices.Equal(s.logs, []string{"出口观测已开始", "出口观测：IPv4 正常", "出口观测已停止"}) {
			t.Fatal(s.logs)
		}
	})
}

// Without IPv6, on this computer or at the server, nothing is ever accepted
// for it. That must not make the sessions for IPv4 start over more slowly.
func TestEgressStartsOverAtOnceWithOneFamily(t *testing.T) {
	for _, where := range []string{"computer", "server"} {
		t.Run(where, func(t *testing.T) {
			runEgressSim(t, func(s *egressSim) {
				s.token, s.onlyV4 = "anna", where == "server"
				s.dialing = func(_ context.Context, host string) (net.Conn, error) {
					if host == "v6."+simHost {
						return nil, errors.New("network is unreachable")
					}
					return nil, nil
				}
				s.sampled = func(w http.ResponseWriter, _ *http.Request, _ string, round int64) bool {
					if round%3 != 0 {
						return false
					}
					refuse(w, http.StatusConflict, egress.CodeResync)
					return true
				}
				s.start()
				// Rounds 1, 2 and 3 of every session, the third becomes the first
				// of the next one.
				if got := matching(s.after(3599), " v4 1"); len(got) != 360 {
					t.Fatal(len(got), "sessions in an hour, want 360")
				}
			})
		})
	}
}

// Acceptance 17: one round after waking up, none for the time asleep. The
// clock was changed meanwhile, too.
func TestEgressAfterSleep(t *testing.T) {
	for _, kind := range []string{"clock stands still", "clock runs on", "clock set back"} {
		t.Run(kind, func(t *testing.T) {
			runEgressSim(t, func(s *egressSim) {
				s.token = "anna"
				s.start()
				s.want(11, append([]string{"0 ask anna "}, rounds(0, "s1", 1, 3)...)...)
				switch kind {
				case "clock stands still": // macOS and Linux
					s.set(func() { s.skew = time.Minute })
					s.want(9, append([]string{"12 ask anna "}, rounds(12, "s2", 1, 2)...)...)
				case "clock set back":
					s.set(func() { s.skew = -time.Hour })
					s.want(9, append([]string{"12 ask anna "}, rounds(12, "s2", 1, 2)...)...)
				case "clock runs on": // Windows
					s.set(func() { s.freeze = time.Minute }) // from second 15 on
					s.want(70, append([]string{"76 ask anna "}, rounds(76, "s2", 1, 2)...)...)
				}
			})
		})
	}
}

// A pause shorter than the limit for sleep skips rounds, it does not catch up.
func TestEgressSkipsMissedRounds(t *testing.T) {
	runEgressSim(t, func(s *egressSim) {
		s.token = "anna"
		s.start()
		s.want(1, append([]string{"0 ask anna "}, rounds(0, "s1", 1, 1)...)...)
		s.set(func() { s.freeze = 9 * time.Second }) // from second 5 on
		s.want(20, rounds(15, "s1", 4, 2)...)
	})
}

// Acceptance 17: an explicit limit pauses that family alone.
func TestEgressHonoursRateLimits(t *testing.T) {
	runEgressSim(t, func(s *egressSim) {
		s.token = "anna"
		s.sampled = func(w http.ResponseWriter, _ *http.Request, fam string, round int64) bool {
			if fam != "v6" || round != 2 {
				return false
			}
			w.Header().Set("Retry-After", "20")
			refuse(w, http.StatusTooManyRequests, "")
			return true
		}
		s.start()
		got := s.after(36)
		if v6 := matching(got, "v6"); !slices.Equal(v6, []string{"0 s1 v6 1", "5 s1 v6 2", "25 s1 v6 6", "30 s1 v6 7", "35 s1 v6 8"}) {
			t.Fatal("IPv6", v6)
		}
		if v4 := matching(got, "v4"); len(v4) != 8 || len(matching(got, "ask")) != 1 {
			t.Fatal("IPv4", got)
		}
	})
}

// Acceptance 6: tickets are renewed ahead of time and the rounds go on.
func TestEgressRenewsItsTickets(t *testing.T) {
	runEgressSim(t, func(s *egressSim) {
		s.token = "anna"
		s.start()
		got := s.after(1201)
		if asks := matching(got, "ask"); !slices.Equal(asks, []string{"0 ask anna ", "480 ask anna s1", "960 ask anna s1"}) {
			t.Fatal(asks)
		}
		if !slices.Equal(matching(got, " s1 v"), rounds(0, "s1", 1, 241)) {
			t.Fatal("rounds were interrupted")
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if !slices.Equal(s.logs, []string{"出口观测已开始", "出口观测：IPv4 正常，IPv6 正常"}) {
			t.Fatal(s.logs)
		}
	})
}

// A server that restarted has forgotten the tickets but not the session. The
// round is repeated with new ones, so the history shows no gap.
func TestEgressServerRestart(t *testing.T) {
	runEgressSim(t, func(s *egressSim) {
		s.token = "anna"
		s.start()
		s.after(7)
		s.set(func() { clear(s.tickets) })
		s.wantAnyOrder(10, append([]string{"10 - v4 3", "10 - v6 3", "10 ask anna s1"}, append(rounds(10, "s1", 3, 1), rounds(15, "s1", 4, 1)...)...)...)

		// Its database is gone as well: it answers with another session.
		s.set(func() {
			clear(s.tickets)
			s.asked = func(w http.ResponseWriter, _ string) bool { s.answer(w, ""); return true }
		})
		// Both families start over, also the one whose request with the old
		// ticket was still under way.
		if got := s.after(10); !slices.Equal(matching(got, " s2 "), rounds(20, "s2", 1, 2)) || !slices.Equal(matching(got, "ask"), []string{"20 ask anna s1"}) {
			t.Fatal("requests", got)
		}
	})
}

// An entry that never accepts its ticket must not cause a stream of requests
// to the main site, nor disturb the other family.
func TestEgressBrokenEntry(t *testing.T) {
	for _, kind := range []string{"refused", "resync"} {
		t.Run(kind, func(t *testing.T) {
			runEgressSim(t, func(s *egressSim) {
				s.token = "anna"
				s.sampled = func(w http.ResponseWriter, _ *http.Request, fam string, _ int64) bool {
					if fam == "v4" && kind == "refused" {
						return false
					}
					if kind == "refused" {
						refuse(w, http.StatusUnauthorized, egress.CodeTicket)
					} else {
						refuse(w, http.StatusConflict, egress.CodeResync)
					}
					return true
				}
				s.start()
				got := s.after(3599)
				asks := matching(got, "ask")
				if len(asks) < 10 || len(asks) > 17 {
					t.Fatal(len(asks), "negotiations in an hour", asks)
				}
				if v4 := len(matching(got, "v4")); kind == "refused" && v4 != 720 {
					t.Fatal(v4, "IPv4 rounds")
				}
			})
		})
	}
}

// Servers that do not take part are asked rarely, and no entry is contacted.
func TestEgressServerDoesNotTakePart(t *testing.T) {
	for _, c := range []struct {
		name     string
		answer   func(w http.ResponseWriter)
		min, max float64 // minutes until the next question
		log      string
	}{
		{"old", func(w http.ResponseWriter) { w.WriteHeader(404) }, 27, 33, "服务器版本不支持出口观测"},
		{"web page", func(w http.ResponseWriter) { io.WriteString(w, "<html>") }, 27, 33, "服务器版本不支持出口观测"},
		{"off", func(w http.ResponseWriter) { io.WriteString(w, `{"enabled":false,"retryAfterMs":600000}`) }, 9, 11, "服务器没有启用出口观测"},
		{"revoked", func(w http.ResponseWriter) { w.WriteHeader(401) }, 4.5, 5.5, "服务器拒绝为本设备观测出口"},
		{"suspended", func(w http.ResponseWriter) { w.WriteHeader(403) }, 4.5, 5.5, "服务器拒绝为本设备观测出口"},
		{"limited", func(w http.ResponseWriter) { w.Header().Set("Retry-After", "90"); w.WriteHeader(429) }, 1.5, 1.5, ""},
		{"untrusted", func(w http.ResponseWriter) {
			_ = json.NewEncoder(w).Encode(egress.SessionResponse{Enabled: true, Session: "x", Entries: []egress.Entry{
				{Family: 4, Origin: "https://v4.other.test", Ticket: "t"}, {Family: 6, Origin: "https://v4." + simHost, Ticket: "t"},
			}})
		}, 9, 11, "服务器给出的观测入口不受信任"},
		{"redirect", func(w http.ResponseWriter) {
			w.Header().Set("Location", "https://other.test/")
			w.WriteHeader(307)
		}, 0.07, 0.1, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			runEgressSim(t, func(s *egressSim) {
				s.token = "anna"
				s.asked = func(w http.ResponseWriter, _ string) bool { c.answer(w); return true }
				s.start()
				s.after(1)
				got := s.after(c.max*60 + 1)
				if len(got) == 0 {
					t.Fatal("never asked again")
				}
				var sec float64
				if fmt.Sscanf(got[0], "%g ask anna", &sec); sec < c.min*60 || sec > c.max*60 {
					t.Fatal("asked again after", got[0])
				}
				s.mu.Lock()
				defer s.mu.Unlock()
				if got := strings.Join(s.logs, ","); got != c.log {
					t.Fatal("log", got)
				}
				// Only a clear no counts as one, and nothing here is a yes.
				if no := c.name == "old" || c.name == "off"; slices.Contains(s.answers, true) || no != slices.Contains(s.answers, false) {
					t.Fatal("answers", s.answers)
				}
				for _, d := range s.dials {
					if d != "tcp "+simHost {
						t.Fatal("contacted", d)
					}
				}
			})
		})
	}
}

// Redirects by an entry are not followed either.
func TestEgressEntryCannotRedirect(t *testing.T) {
	runEgressSim(t, func(s *egressSim) {
		s.token = "anna"
		s.sampled = func(w http.ResponseWriter, _ *http.Request, _ string, _ int64) bool {
			w.Header().Set("Location", "https://other.test/")
			w.WriteHeader(307)
			return true
		}
		s.start()
		s.want(6, append([]string{"0 ask anna "}, rounds(0, "s1", 1, 2)...)...)
		if n := len(s.dials); n != 5 {
			t.Fatal("contacted", s.dials)
		}
	})
}

// An outage is over as soon as the network is back, with the session and the
// round numbers that fit the time.
func TestEgressOutage(t *testing.T) {
	runEgressSim(t, func(s *egressSim) {
		s.token = "anna"
		down := func(context.Context, string) (net.Conn, error) { return nil, errors.New("network is unreachable") }
		s.dialing = down
		s.start()
		s.after(20)
		if n := len(s.dials); n < 4 || n > 7 {
			t.Fatal(n, "attempts in 20 seconds")
		}
		s.set(func() { s.dialing = nil })
		got := s.after(10)
		var sec float64
		if fmt.Sscanf(got[0], "%g ask", &sec); sec > 25 || len(matching(got, " s1 ")) < 2 {
			t.Fatal("not resumed", got)
		}
		s.set(func() { s.dialing = down })
		s.want(60)
		s.set(func() { s.dialing = nil })
		got = s.after(5)
		want := int((time.Since(s.begun).Seconds()-sec)/5) + 1
		if len(got) != 2 || !strings.HasSuffix(got[0], fmt.Sprintf(" s1 v4 %d", want)) {
			t.Fatal("after an outage", got, want)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if slices.ContainsFunc(s.logs, func(l string) bool { return strings.Contains(l, "network") }) {
			t.Fatal("logged an error text", s.logs)
		}
	})
}

// Acceptance 4: the next process waits for the one before it, takes over in
// time for the next round, and the one before neither writes nor ends any
// session but its own afterwards.
func TestEgressHandover(t *testing.T) {
	runEgressSim(t, func(s *egressSim) {
		s.token = "anna"
		stop := s.start()
		s.after(1)
		second := s.start()
		if got := matching(s.after(11), "ask"); len(got) != 0 {
			t.Fatal("two collectors at once", got)
		}
		stop()
		got := s.after(5)
		if asks := matching(got, "ask"); len(asks) != 1 || len(matching(got, " s2 ")) != 2 {
			t.Fatal("not taken over", got)
		}
		var sec float64
		if fmt.Sscanf(matching(got, "ask")[0], "%g", &sec); sec > 12.5 {
			t.Fatal("taken over late", got)
		}
		second()
		s.want(60, strconv.FormatFloat(17, 'f', -1, 64)+" end anna s2")
	})
}

// The helper of a Mac is not told about a login that an older background
// service handles. It must not wait out what the server said to the one before.
func TestEgressNoticesALoginByItself(t *testing.T) {
	runEgressSim(t, func(s *egressSim) {
		s.token = "anna"
		s.asked = func(w http.ResponseWriter, _ string) bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.token == "berta" {
				return false
			}
			w.WriteHeader(http.StatusUnauthorized)
			return true
		}
		s.start()
		s.want(32, "0 ask anna ")
		s.set(func() { s.token = "berta" })
		got := s.after(6)
		if len(matching(got, "ask berta")) != 1 || len(matching(got, " s1 v4 1")) != 1 {
			t.Fatal("still waiting for the login before", got)
		}
		s.set(func() { s.token = "" })
		s.after(6)
		s.want(600)
	})
}

// One family that is always refused must not slow down the other one, whose
// session has to start over once.
func TestEgressFamiliesBackOffIndependently(t *testing.T) {
	runEgressSim(t, func(s *egressSim) {
		s.token = "anna"
		resync := true
		s.sampled = func(w http.ResponseWriter, _ *http.Request, fam string, round int64) bool {
			switch {
			case fam == "v6":
				refuse(w, http.StatusUnauthorized, egress.CodeTicket)
			case round == 120 && resync:
				resync = false
				refuse(w, http.StatusConflict, egress.CodeResync)
			default:
				return false
			}
			return true
		}
		s.start()
		s.after(594)
		if got := matching(s.after(60), " s2 v4 "); len(got) != 12 {
			t.Fatal(len(got), "IPv4 rounds in the minute after starting over", got)
		}
	})
}

// An answer that breaks off says nothing about the version of the server.
func TestEgressAnswerCutOff(t *testing.T) {
	runEgressSim(t, func(s *egressSim) {
		s.token = "anna"
		cut := func(at float64) func(http.ResponseWriter, string) bool {
			return func(w http.ResponseWriter, _ string) bool {
				if time.Since(s.begun).Seconds() > at {
					return false
				}
				w.Header().Set("Content-Length", "500")
				_, _ = io.WriteString(w, `{"enabled":true,"session":"s`)
				w.(http.Flusher).Flush()
				panic(http.ErrAbortHandler)
			}
		}
		s.asked = cut(0.5)
		s.start()
		s.want(4, append([]string{"0 ask anna ", "1 ask anna "}, rounds(1, "s1", 1, 1)...)...)

		// The same while renewing: the tickets at hand are still good.
		s.set(func() { s.asked = cut(490) })
		got := s.after(600)
		if v4 := matching(got, " s1 v4 "); len(v4) != 120 || len(matching(got, "ask")) < 3 {
			t.Fatal(len(v4), "IPv4 rounds in ten minutes", matching(got, "ask"))
		}
	})
}

// Acceptance 17: the limit on negotiations holds, whatever else happens.
func TestEgressNegotiationLimitHolds(t *testing.T) {
	limited := func(w http.ResponseWriter, _ string) bool {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
		return true
	}
	t.Run("refused tickets", func(t *testing.T) {
		runEgressSim(t, func(s *egressSim) {
			s.token = "anna"
			s.start()
			s.after(7)
			s.set(func() { clear(s.tickets); s.asked = limited })
			if asks := matching(s.after(62), "ask"); !slices.Equal(asks, []string{"10 ask anna s1"}) {
				t.Fatal(asks)
			}
			s.set(func() { s.asked = nil })
			got := s.after(5)
			if asks := matching(got, "ask"); !slices.Equal(asks, []string{"70 ask anna s1"}) || len(matching(got, " s1 v4 ")) != 1 {
				t.Fatal("not resumed", got)
			}
		})
	})
	t.Run("changed clock", func(t *testing.T) {
		runEgressSim(t, func(s *egressSim) {
			s.token, s.asked = "anna", limited
			s.start()
			s.want(3, "0 ask anna ")
			s.set(func() { s.skew = -time.Hour; s.asked = nil })
			s.want(56)
			s.want(2, append([]string{"60 ask anna "}, rounds(60, "s1", 1, 1)...)...)
		})
	})
}

// Whatever goes wrong in here, the process that also hosts accounts goes on,
// and the next one can observe.
func TestEgressContainsPanics(t *testing.T) {
	for _, where := range []string{"loop", "request"} {
		t.Run(where, func(t *testing.T) {
			runEgressSim(t, func(s *egressSim) {
				s.token = "anna"
				stop := s.start()
				s.after(1)
				s.set(func() { s.broken = where })
				s.after(20)
				s.mu.Lock()
				crashes := len(s.crashes)
				s.broken = ""
				s.mu.Unlock()
				if crashes == 0 || crashes > 2 {
					t.Fatal(crashes, "crash records")
				}
				if where == "request" {
					// Same-process self-healing: clearing the fault must resume sampling after backoff without restarting.
					if got := s.after(30); len(matching(got, " v4 ")) == 0 || len(matching(got, " v6 ")) == 0 {
						t.Fatal("collector did not self-heal after request panic", got)
					}
				}
				stop()
				s.after(1)
				s.start()
				if got := s.after(1); len(matching(got, " v4 1")) != 1 || len(matching(got, " v6 1")) != 1 {
					t.Fatal("no fresh start", got)
				}
			})
		})
	}
}

// The end of the program waits for its last request, but not for long.
func TestEgressExitWithoutNetwork(t *testing.T) {
	runEgressSim(t, func(s *egressSim) {
		s.token = "anna"
		stop := s.start()
		s.after(7)
		s.set(func() {
			s.dialing = func(ctx context.Context, _ string) (net.Conn, error) { <-ctx.Done(); return nil, ctx.Err() }
		})
		s.after(4) // two requests are stuck now
		before := time.Now()
		stop()
		if d := time.Since(before); d > egressEndTimeout {
			t.Fatal("exit took", d)
		}
	})
}

// entryServer is an entry on a loopback address of one family. It answers
// with 204 and remembers where the connection came from.
type entryServer struct {
	*httptest.Server
	mu    sync.Mutex
	peers []string
}

func newEntryServer(t *testing.T, network string) *entryServer {
	addr := map[string]string{"tcp4": "127.0.0.1:0", "tcp6": "[::1]:0"}[network]
	ln, err := net.Listen(network, addr)
	if err != nil {
		t.Skip("no loopback address for", network, err)
	}
	cert, _ := simCert()
	e := &entryServer{}
	e.Server = &httptest.Server{Listener: ln, TLS: &tls.Config{Certificates: []tls.Certificate{cert}}, Config: &http.Server{ErrorLog: log.New(io.Discard, "", 0), Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.peers = append(e.peers, r.Host+" "+r.RemoteAddr)
		w.WriteHeader(http.StatusNoContent)
	})}}
	e.StartTLS()
	t.Cleanup(e.Close)
	return e
}

func (e *entryServer) port() string {
	_, port, _ := net.SplitHostPort(e.Listener.Addr().String())
	return port
}

// realEgress sends one sample over real sockets. Names resolve through hosts,
// "network name" to address, which also shows what was looked up.
func realEgress(t *testing.T, proxy *url.URL, hosts map[string]string, entry egress.Entry) (egressReply, []string) {
	_, roots := simCert()
	var mu sync.Mutex
	var dials []string
	r := &egressRun{who: egressLogin{roots: roots}, resume: tls.NewLRUClientSessionCache(4), egressCollector: &egressCollector{
		proxy: func(*http.Request) (*url.URL, error) { return proxy, nil },
		dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, _ := net.SplitHostPort(addr)
			mu.Lock()
			dials = append(dials, network+" "+host)
			mu.Unlock()
			to, ok := hosts[network+" "+host]
			switch {
			case ok:
				addr = to
			case net.ParseIP(host) == nil:
				return nil, errors.New("no route")
			}
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	}}
	ctx, cancel := context.WithTimeout(t.Context(), egress.Budget)
	defer cancel()
	entry.Ticket = "ticket"
	return r.send(ctx, entry, 1), dials
}

func TestEgressDirectConnectionsUseTheirFamily(t *testing.T) {
	v4, v6 := newEntryServer(t, "tcp4"), newEntryServer(t, "tcp6")
	hosts := map[string]string{"tcp4 v4." + simHost: v4.Listener.Addr().String(), "tcp6 v6." + simHost: v6.Listener.Addr().String()}
	for fam, e := range map[egress.Family]*entryServer{4: v4, 6: v6} {
		host := fam.Network("v") + "." + simHost
		got, dials := realEgress(t, nil, hosts, egress.Entry{Family: fam, Origin: "https://" + host})
		if got.status != http.StatusNoContent || !slices.Equal(dials, []string{fam.Network("tcp") + " " + host}) {
			t.Fatal(fam, got, dials)
		}
		if len(e.peers) != 1 || !strings.HasPrefix(e.peers[0], host+" "+map[egress.Family]string{4: "127.0.0.1:", 6: "[::1]:"}[fam]) {
			t.Fatal(fam, "seen as", e.peers)
		}
	}
}

// Acceptance 10: a network with IPv6 only reaches the IPv4 entry through NAT64.
// Which address that is, is up to the server to see.
func TestEgressBehindATranslatingGateway(t *testing.T) {
	gateway := newEntryServer(t, "tcp6")
	host := "v4." + simHost
	got, dials := realEgress(t, nil, map[string]string{"tcp " + host: gateway.Listener.Addr().String()}, egress.Entry{Family: 4, Origin: "https://" + host})
	if got.status != http.StatusNoContent || !slices.Equal(dials, []string{"tcp4 " + host, "tcp " + host}) {
		t.Fatal(got, dials)
	}
	got, dials = realEgress(t, nil, nil, egress.Entry{Family: 6, Origin: "https://v6." + simHost})
	if got.status != 0 || !slices.Equal(dials, []string{"tcp6 v6." + simHost}) {
		t.Fatal("IPv6 has no such way", got, dials)
	}
}

// proxyServer relays CONNECT or SOCKS5 to the addresses in routes and refuses
// everything else.
func proxyServer(t *testing.T, scheme string, routes map[string]string) (*url.URL, func() []string) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var targets []string
	var work sync.WaitGroup
	t.Cleanup(func() { ln.Close(); work.Wait() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			work.Go(func() {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(10 * time.Second))
				in := bufio.NewReader(c)
				var target string
				granted, denied := "HTTP/1.1 200 OK\r\n\r\n", "HTTP/1.1 502 Bad Gateway\r\n\r\n"
				if scheme == "http" {
					req, err := http.ReadRequest(in)
					if err != nil || req.Method != http.MethodConnect {
						return
					}
					target = req.Host
				} else {
					granted, denied = "\x05\x00\x00\x01\x00\x00\x00\x00\x00\x00", "\x05\x04\x00\x01\x00\x00\x00\x00\x00\x00"
					head := make([]byte, 2)
					if _, err := io.ReadFull(in, head); err != nil {
						return
					}
					_, _ = in.Discard(int(head[1]))
					_, _ = io.WriteString(c, "\x05\x00")
					req := make([]byte, 5)
					if _, err := io.ReadFull(in, req); err != nil || req[3] != 3 {
						return // only names, never an address resolved here
					}
					name := make([]byte, int(req[4])+2)
					if _, err := io.ReadFull(in, name); err != nil {
						return
					}
					n := len(name) - 2
					target = net.JoinHostPort(string(name[:n]), strconv.Itoa(int(name[n])<<8|int(name[n+1])))
				}
				mu.Lock()
				targets = append(targets, target)
				mu.Unlock()
				out, err := net.Dial("tcp", routes[target])
				if routes[target] == "" || err != nil {
					_, _ = io.WriteString(c, denied)
					return
				}
				defer out.Close()
				_, _ = io.WriteString(c, granted)
				work.Go(func() { _, _ = io.Copy(out, in); out.Close() })
				_, _ = io.Copy(c, out)
			})
		}
	}()
	return &url.URL{Scheme: scheme, Host: ln.Addr().String()}, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(targets)
	}
}

// Acceptance 11: a proxy that itself is only reachable over IPv4 may well
// lead to the IPv6 entry. It gets the name, and if it fails, so be it.
func TestEgressGoesThroughTheProxy(t *testing.T) {
	v6 := newEntryServer(t, "tcp6")
	for _, scheme := range []string{"http", "socks5"} {
		proxy, targets := proxyServer(t, scheme, map[string]string{"v6." + simHost + ":443": v6.Listener.Addr().String()})
		got, dials := realEgress(t, proxy, nil, egress.Entry{Family: 6, Origin: "https://v6." + simHost})
		if got.status != http.StatusNoContent || !slices.Equal(dials, []string{"tcp 127.0.0.1"}) || !slices.Equal(targets(), []string{"v6." + simHost + ":443"}) {
			t.Fatal(scheme, got, dials, targets())
		}
		got, dials = realEgress(t, proxy, nil, egress.Entry{Family: 4, Origin: "https://v4." + simHost})
		if got.status != 0 || !slices.Equal(dials, []string{"tcp 127.0.0.1"}) {
			t.Fatal(scheme, "bypassed a proxy that failed", got, dials)
		}
	}
	if len(v6.peers) != 2 {
		t.Fatal(v6.peers)
	}
}

// Acceptance 16: a proxy that takes the connection and then says nothing costs
// no more than the time of the round, and the connection to it is closed.
func TestEgressGivesUpOnASilentProxy(t *testing.T) {
	for _, scheme := range []string{"http", "socks5"} {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		closed := make(chan error, 1)
		go func() {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
			_, err = io.Copy(io.Discard, c)
			closed <- err
		}()
		start := time.Now()
		got, _ := realEgress(t, &url.URL{Scheme: scheme, Host: ln.Addr().String()}, nil, egress.Entry{Family: 4, Origin: "https://v4." + simHost})
		if took := time.Since(start); got.status != 0 || got.trouble() != "超时" || took > egress.Budget+time.Second {
			t.Fatal(scheme, got, got.trouble(), took)
		}
		if err := <-closed; err != nil {
			t.Fatal(scheme, "connection left open:", err)
		}
	}
}

// The certificate must be the entry's, behind a proxy too.
func TestEgressChecksTheEntryCertificate(t *testing.T) {
	v4 := newEntryServer(t, "tcp4")
	host := "v4.accts.example"
	got, _ := realEgress(t, nil, map[string]string{"tcp4 " + host: v4.Listener.Addr().String()}, egress.Entry{Family: 4, Origin: "https://" + host})
	if got.status != 0 || got.trouble() != "证书校验失败" || len(v4.peers) != 0 {
		t.Fatal(got, got.trouble(), v4.peers)
	}
	proxy, _ := proxyServer(t, "http", map[string]string{host + ":443": v4.Listener.Addr().String()})
	got, _ = realEgress(t, proxy, nil, egress.Entry{Family: 4, Origin: "https://" + host})
	if got.status != 0 || got.trouble() != "证书校验失败" || len(v4.peers) != 0 {
		t.Fatal(got, got.trouble(), v4.peers)
	}
}

// Which login is observed for: none without a confirmed device, and another
// one after every change of the credentials.
func TestEgressLoginFollowsCore(t *testing.T) {
	c, _ := newTestCore(t)
	none := func(why string) {
		t.Helper()
		if _, ok := c.egressLogin(); ok {
			t.Fatal("observes", why)
		}
	}
	none("without a login")
	configureLife(t, c, "https://"+simHost)
	first, ok := c.egressLogin()
	if !ok || first.token != "fixture" || first.server != "https://"+simHost {
		t.Fatal(first.server, ok)
	}
	if again, _ := c.egressLogin(); again.key != first.key {
		t.Fatal("key changes by itself")
	}
	writeTestFile(t, c.tokenPath, "another")
	if other, ok := c.egressLogin(); !ok || other.key == first.key {
		t.Fatal("same key for another login")
	}
	for _, state := range []string{"login_required", "revoked", "cert_expired"} {
		c.connectionState = state
		none(state)
	}
	for _, state := range []string{"disconnected", "reconnecting", "online"} {
		c.connectionState = state
		if _, ok := c.egressLogin(); !ok {
			t.Fatal("depends on hosting:", state)
		}
	}
	c.holdEgress(true)
	none("while the login changes")
	c.holdEgress(false)
	c.cfg.DeviceID = ""
	none("without a device")
	c.cfg.DeviceID, c.cfg.ServerURL = "dev", "http://"+simHost
	none("over plain HTTP")
	c.cfg.ServerURL, c.cfg.CAPath = "https://"+simHost, filepath.Join(c.stateDir, "missing.pem")
	none("without the server's CA")
}

// A server with its own CA may replace it under the same path.
func TestEgressLoginFollowsTheCA(t *testing.T) {
	dir := t.TempDir()
	token, ca := filepath.Join(dir, "device-token"), filepath.Join(dir, "ca.pem")
	writeTestFile(t, token, "secret")
	key := func() [sha256.Size]byte {
		t.Helper()
		l, ok := loadEgressLogin("https://"+simHost, ca, false, token, "")
		if !ok || l.roots == nil {
			t.Fatal("no login", ok)
		}
		return l.key
	}
	leaf, _ := simCert()
	first := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf.Certificate[0]})
	writeTestFile(t, ca, string(first))
	before := key()
	if key() != before {
		t.Fatal("changes by itself")
	}
	srv := httptest.NewTLSServer(nil)
	defer srv.Close()
	writeTestFile(t, ca, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})))
	if key() == before {
		t.Fatal("keeps trusting the CA before")
	}
}

// accts-agent run has no Core and signs in with its certificate.
func TestEgressLoginOfTheCommandLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "device.pem")
	if _, ok := loadEgressLogin("https://"+simHost, "", false, "", path); ok {
		t.Fatal("observes without an identity")
	}
	cert, _, err := LoadOrCreateIdentity(path, true)
	if err != nil {
		t.Fatal(err)
	}
	l, ok := loadEgressLogin("https://"+simHost+"/", "", false, "", path)
	if !ok || l.token != "" || l.server != "https://"+simHost {
		t.Fatal(l.server, ok)
	}
	tr, ok := l.client().Transport.(*http.Transport)
	if !ok || len(tr.TLSClientConfig.Certificates) != 1 || !slices.Equal(tr.TLSClientConfig.Certificates[0].Certificate[0], cert.Certificate[0]) {
		t.Fatal("does not present the device certificate")
	}
}

// Regression for Round 2 #8: in mTLS mode, the device client certificate may
// only be presented to the exact same origin as the enrolled agent server,
// never to family subdomains (v4./v6.).
func TestEgressMTLSClientCertRestrictedToSameOrigin(t *testing.T) {
	serverCert, roots := simCert()
	devPath := filepath.Join(t.TempDir(), "device.pem")
	devCert, _, err := LoadOrCreateIdentity(devPath, true)
	if err != nil {
		t.Fatal(err)
	}
	newMTLSProbe := func(t *testing.T) (*httptest.Server, *atomic.Int32) {
		t.Helper()
		var peerCount atomic.Int32
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		srv := &httptest.Server{
			Listener: ln,
			TLS: &tls.Config{
				Certificates: []tls.Certificate{serverCert},
				ClientAuth:   tls.RequestClientCert,
			},
			Config: &http.Server{
				ErrorLog: log.New(io.Discard, "", 0),
				Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.TLS != nil {
						peerCount.Store(int32(len(r.TLS.PeerCertificates)))
					}
					w.WriteHeader(http.StatusNoContent)
				}),
			},
		}
		srv.StartTLS()
		t.Cleanup(srv.Close)
		return srv, &peerCount
	}

	sameSrv, samePeers := newMTLSProbe(t)
	subSrv, subPeers := newMTLSProbe(t)
	_, samePort, _ := net.SplitHostPort(sameSrv.Listener.Addr().String())
	sameOriginURL := "https://" + simHost + ":" + samePort
	subOriginURL := "https://v4." + simHost + ":" + samePort // only the host differs

	hosts := map[string]string{
		"tcp4 " + simHost:    sameSrv.Listener.Addr().String(),
		"tcp4 v4." + simHost: subSrv.Listener.Addr().String(),
	}
	r := &egressRun{
		who:    egressLogin{server: sameOriginURL, cert: devCert, roots: roots},
		resume: tls.NewLRUClientSessionCache(4),
		egressCollector: &egressCollector{
			proxy: func(*http.Request) (*url.URL, error) { return nil, nil },
			dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
				host, _, _ := net.SplitHostPort(addr)
				to, ok := hosts[network+" "+host]
				if !ok {
					return nil, errors.New("unexpected dial: " + network + " " + host)
				}
				return (&net.Dialer{}).DialContext(ctx, network, to)
			},
		},
	}

	ctx, cancel := context.WithTimeout(t.Context(), egress.Budget)
	defer cancel()
	if got := r.send(ctx, egress.Entry{Family: 4, Origin: sameOriginURL, Ticket: "t1"}, 1); got.status != http.StatusNoContent {
		t.Fatalf("same-origin mTLS sample failed: %+v", got)
	}
	if samePeers.Load() != 1 {
		t.Fatalf("same-origin entry received %d client certs, want 1", samePeers.Load())
	}

	if got := r.send(ctx, egress.Entry{Family: 4, Origin: subOriginURL, Ticket: "t2"}, 2); got.status != http.StatusNoContent {
		t.Fatalf("subdomain sample failed: %+v", got)
	}
	if subPeers.Load() != 0 {
		t.Fatalf("v4 subdomain received %d client certs, want 0", subPeers.Load())
	}

	// A proxy that asks for a certificate during its own handshake gets none,
	// the server at the end of the tunnel still does.
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var proxied atomic.Int32
	proxyCerts := make(chan int, 2)
	proxy := &httptest.Server{
		Listener: ln,
		TLS:      &tls.Config{Certificates: []tls.Certificate{serverCert}, ClientAuth: tls.RequestClientCert},
		Config: &http.Server{ErrorLog: log.New(io.Discard, "", 0), Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			proxyCerts <- len(r.TLS.PeerCertificates)
			if r.Method != http.MethodConnect || r.Host != simHost+":"+samePort {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			out, err := net.Dial("tcp", sameSrv.Listener.Addr().String())
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			defer out.Close()
			in, buf, err := http.NewResponseController(w).Hijack()
			if err != nil {
				return
			}
			defer in.Close()
			proxied.Add(1)
			_, _ = io.WriteString(in, "HTTP/1.1 200 OK\r\n\r\n")
			go func() { _, _ = io.Copy(out, buf); out.Close() }()
			_, _ = io.Copy(in, out)
		})},
	}
	proxy.StartTLS()
	defer proxy.Close()
	hosts["tcp "+simHost] = ln.Addr().String()
	r.proxy = func(*http.Request) (*url.URL, error) { return url.Parse("https://" + simHost + ":8443") }
	samePeers.Store(0)
	if got := r.send(ctx, egress.Entry{Family: 4, Origin: sameOriginURL, Ticket: "t3"}, 3); got.status != http.StatusNoContent || proxied.Load() != 1 {
		t.Fatalf("sample through an HTTPS proxy failed: %+v", got)
	}
	if n := <-proxyCerts; n != 0 || samePeers.Load() != 1 {
		t.Fatalf("the proxy received %d client certs, the server %d", n, samePeers.Load())
	}

	// Certificates have an international name in its ASCII form.
	hosts["tcp xn--fiqs8s."+simHost] = ln.Addr().String()
	r.proxy = func(*http.Request) (*url.URL, error) { return url.Parse("https://中国." + simHost + ":8443") }
	if got := r.send(ctx, egress.Entry{Family: 4, Origin: sameOriginURL, Ticket: "t4"}, 4); got.status != http.StatusNoContent || proxied.Load() != 2 {
		t.Fatalf("sample through a proxy with an international name failed: %+v", got)
	}
}

func TestSameOrigin(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"https://accts.test", "https://accts.test:443", true},
		{"https://accts.test", "HTTPS://ACCTS.test.", true},
		{"http://accts.test:80", "http://accts.test", true},
		{"https://accts.test", "https://accts.test:8443", false},
		{"https://accts.test", "http://accts.test", false},
		{"https://accts.test:443", "http://accts.test:443", false},
		{"https://accts.test", "https://v4.accts.test", false},
		{"https://accts.test", "https://v6.accts.test", false},
		{"https://v4.accts.test", "https://accts.test", false},
		{"https://accts.test", "", false},
		{"", "", false},
	} {
		if sameOrigin(tc.a, tc.b) != tc.want {
			t.Errorf("%s and %s", tc.a, tc.b)
		}
	}
}

func TestEgressAnswerIsKept(t *testing.T) {
	runEgressSim(t, func(s *egressSim) {
		s.token = "anna"
		s.start()
		s.after(12)
		s.mu.Lock()
		defer s.mu.Unlock()
		if len(s.answers) == 0 || slices.Contains(s.answers, false) {
			t.Fatal("answers", s.answers)
		}
	})
	dir, site := t.TempDir(), "https://accts.test"
	if EgressObserved(dir, site) || EgressObserved(dir, "") {
		t.Fatal("observed before the server has said so")
	}
	keepEgressAnswer(dir, site, false)
	keepEgressAnswer(dir, site, true)
	keepEgressAnswer(dir, site, true)
	if !EgressObserved(dir, site) || !EgressObserved(dir, site+"/") {
		t.Fatal("not kept")
	}
	if EgressObserved(dir, "https://other.test") || EgressObserved(dir, "") {
		t.Fatal("the answer of one server counts for another")
	}
	keepEgressAnswer(dir, "https://other.test", true)
	if EgressObserved(dir, site) || !EgressObserved(dir, "https://other.test") {
		t.Fatal("the latest answer counts")
	}
	keepEgressAnswer(dir, "https://other.test", false)
	if EgressObserved(dir, "https://other.test") {
		t.Fatal("still observed after observation was turned off")
	}
}
