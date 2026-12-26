package inbox

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testSeed = "JBSWY3DPEHPK3PXP"
	// SHA-256 of the three parts, worked out with another program.
	testProof = "e73321e5efb8bbf98e3a604f1411db2455c3a9eb56e122dd25b13b110ab3e477"
)

// proofSite is a website of this kind with one mailbox.
type proofSite struct {
	*httptest.Server
	t      *testing.T
	mu     sync.Mutex
	status int
	body   string
	header http.Header
	asked  int
	hold   chan struct{} // answers wait for it, if not nil
}

func newProofSite(t *testing.T) *proofSite {
	s := &proofSite{t: t}
	s.answer(200, `{"status":"pending"}`)
	s.Server = httptest.NewTLSServer(s)
	t.Cleanup(s.Close)
	pause := ProofPause
	ProofPause = 0
	t.Cleanup(func() { ProofPause = pause })
	return s
}

func (s *proofSite) answer(status int, body string, header ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status, s.body, s.header = status, body, http.Header{}
	for i := 0; i < len(header); i += 2 {
		s.header.Set(header[i], header[i+1])
	}
}

func (s *proofSite) code(code string, at time.Time) {
	s.answer(200, `{"status":"available","code":"`+code+`","received_at":"`+at.UTC().Format(time.RFC3339)+`","expires_at":"`+at.Add(15*time.Minute).UTC().Format(time.RFC3339)+`"}`)
}

func (s *proofSite) times() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.asked
}

func (s *proofSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	const item = `{"email":"one@example.test","secret_hash":"` + testProof + `"}`
	want := map[string]string{"/api/mailbox/code": item, "/api/mailbox/match": `{"items":[` + item + `]}`}[r.URL.Path]
	if r.Method != "POST" || want == "" || string(raw) != want || r.Header.Get("Cookie")+r.Header.Get("Referer") != "" {
		s.t.Error("sent", r.Method, r.URL, string(raw))
	}
	s.mu.Lock()
	s.asked++
	status, body, header, hold := s.status, s.body, s.header, s.hold
	s.mu.Unlock()
	if hold != nil {
		<-hold
	}
	for k := range header {
		w.Header().Set(k, header.Get(k))
	}
	w.WriteHeader(status)
	io.WriteString(w, body)
}

func (s *proofSite) box() Box {
	return Box{URL: s.URL, Email: " One@Example.test ", Proof: ProofOf("one@example.test", testSeed)}
}

func (s *proofSite) read() (Mail, error) {
	s.t.Helper()
	m, err := MethodOf(Proof).Read(s.t.Context(), s.Client(), s.box())
	if err != nil {
		for _, secret := range []string{testProof, "example.test", strings.TrimPrefix(s.URL, "https://"), testSeed} {
			if strings.Contains(err.Error(), secret) {
				s.t.Error("an error with", secret)
			}
		}
	}
	return m, err
}

func TestProofHasNothingToGoBackTo(t *testing.T) {
	for _, c := range [][2]string{{"one@example.test", testSeed}, {" One@Example.Test ", testSeed}, {"one@example.test", testSeed + "======"}} {
		if got := ProofOf(c[0], c[1]); got != testProof {
			t.Error(c, got)
		}
	}
	for _, seed := range []string{"", "not a key", "1"} {
		if got := ProofOf("one@example.test", seed); got != "" {
			t.Error(seed, got)
		}
	}
	if s := (Box{URL: "https://codes.example.test", Email: "one@example.test", Proof: testProof}); strings.Contains(s.String()+s.GoString(), "example") {
		t.Error("a box shows what it has")
	}
}

func TestProofSite(t *testing.T) {
	s := newProofSite(t)
	if m, err := s.read(); err != nil || m.Code() != "" {
		t.Fatal("nothing yet", m, err)
	}
	start := time.Now()
	s.code("111111", start.Add(-5*time.Minute))
	before, err := s.read()
	if err != nil || before.Code() != "111111" || before.Since(Mail{}, start) {
		t.Fatal("the code of an earlier sign-in", before, err)
	}
	s.code("222222", start.Add(5*time.Second))
	m, err := s.read()
	if err != nil || m.Code() != "222222" || !m.Since(before, start) || m.Since(m, start) {
		t.Fatal("the code that came later", m, err)
	}
}

func TestWhatElseAProofSiteSays(t *testing.T) {
	s := newProofSite(t)
	now := time.Now().UTC().Format(time.RFC3339)
	var later Later
	for name, c := range map[string]struct {
		status int
		body   string
		want   string // "later", "closed" or "format"
	}{
		"not matched":          {403, `{"error":"no such mailbox","retryable":false}`, "closed"},
		"not there":            {404, `<html>`, "closed"},
		"refused by a wall":    {403, `<html>`, "later"},
		"refused, no reason":   {403, `{"error":"x"}`, "later"},
		"refused for now":      {403, `{"error":"wait","retryable":true}`, "later"},
		"broken":               {502, `<html>`, "later"},
		"broken, may pass":     {500, `{"retryable":true}`, "later"},
		"broken for good":      {500, `{"retryable":false}`, "closed"},
		"no JSON":              {200, `<html>`, "format"},
		"empty":                {200, ``, "format"},
		"another status":       {200, `{"status":"new"}`, "format"},
		"no code":              {200, `{"status":"available","received_at":"` + now + `"}`, "format"},
		"a strange code":       {200, `{"status":"available","code":"12345a","received_at":"` + now + `"}`, "format"},
		"a number":             {200, `{"status":"available","code":123456,"received_at":"` + now + `"}`, "format"},
		"no time":              {200, `{"status":"available","code":"123456"}`, "format"},
		"a strange time":       {200, `{"status":"available","code":"123456","received_at":"soon"}`, "format"},
		"a time in the future": {200, `{"status":"available","code":"123456","received_at":"` + time.Now().Add(8*time.Hour).UTC().Format(time.RFC3339) + `"}`, "format"},
		"far too much":         {200, `{"status":"pending","x":"` + strings.Repeat("x", proofAnswer) + `"}`, "format"},
		"more after the end":   {200, `{"status":"pending"}{}`, "format"},
	} {
		s.answer(c.status, c.body)
		m, err := s.read()
		got := "format"
		if errors.As(err, &later) {
			got = "later"
		} else if errors.Is(err, ErrClosed) {
			got = "closed"
		}
		if err == nil || got != c.want || m != (Mail{}) {
			t.Errorf("%s: %+v, %v (%s)", name, m, err, got)
		}
	}
	// A redirect could take the proof to somebody else.
	other := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("followed a redirect") }))
	defer other.Close()
	for _, status := range []int{302, 307, 308} {
		s.answer(status, "", "Location", other.URL+"/api/mailbox/code")
		if _, err := s.read(); err == nil {
			t.Error("took a redirect for an answer")
		}
	}
	s.Close()
	if _, err := s.read(); !errors.As(err, &later) {
		t.Error("without a network", err)
	}
}

func TestProofSiteIsNotAskedTooOften(t *testing.T) {
	s := newProofSite(t)
	ProofPause = time.Hour
	s.hold = make(chan struct{})
	s.code("333333", time.Now())
	// Two computers wait for the same mailbox, and a third one does not wait long.
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if m, err := s.read(); err != nil || m.Code() != "333333" {
				t.Error(m, err)
			}
		})
	}
	for s.times() == 0 {
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	var later Later
	if _, err := readProof(ctx, s.Client(), s.box(), false); !errors.As(err, &later) || later.In() != 0 {
		t.Error("no answer yet", err)
	}
	close(s.hold)
	wg.Wait()
	s.code("444444", time.Now())
	if m, err := s.read(); err != nil || m.Code() != "333333" || s.times() != 1 {
		t.Error("asked again at once", m, err, s.times())
	}
}

// What is known when a sign-in begins has to be asked for from then on.
func TestFreshAnswer(t *testing.T) {
	s := newProofSite(t)
	ProofPause = time.Hour
	fresh := func() string {
		t.Helper()
		m, err := MethodOf(Proof).Fresh(t.Context(), s.Client(), s.box())
		if err != nil {
			t.Error(err)
		}
		return m.Code()
	}
	now := time.Now()
	s.code("111111", now)
	s.read()
	s.code("222222", now)
	if got := fresh(); got != "222222" || s.times() != 2 {
		t.Fatal("took what was known before", got, s.times())
	}
	if m, _ := s.read(); m.Code() != "222222" || s.times() != 2 {
		t.Fatal("others do not get the new answer", m, s.times())
	}
	// Nor does it wait for a question from before, whose answer changes nothing.
	hold := make(chan struct{})
	s.mu.Lock()
	s.hold = hold
	s.mu.Unlock()
	s.code("333333", now)
	old := make(chan string)
	go func() { old <- fresh() }()
	for s.times() < 3 {
		time.Sleep(time.Millisecond)
	}
	s.mu.Lock()
	s.hold = nil
	s.mu.Unlock()
	s.code("444444", now)
	if got := fresh(); got != "444444" || s.times() != 4 {
		t.Fatal("joined the question from before", got, s.times())
	}
	close(hold)
	if got := <-old; got != "333333" {
		t.Fatal(got)
	}
	if m, _ := s.read(); m.Code() != "444444" || s.times() != 4 {
		t.Fatal("the older answer counts", m, s.times())
	}
	// But a pause that the website wants is one.
	ProofPause = 0
	s.answer(429, "{}", "Retry-After", "60")
	s.read()
	var later Later
	if _, err := MethodOf(Proof).Fresh(t.Context(), s.Client(), s.box()); !errors.As(err, &later) || later.In() < 50*time.Second || s.times() != 5 {
		t.Fatal("asked during the pause", err, s.times())
	}
}

func TestProofSiteWantsAPause(t *testing.T) {
	for _, c := range []struct {
		status    int
		wait      string
		low, high time.Duration
	}{
		{429, "120", 119 * time.Second, 120 * time.Second},
		{429, "", proofBusy - time.Second, proofBusy},
		{429, "soon", proofBusy - time.Second, proofBusy},
		{429, time.Now().Add(5 * time.Minute).UTC().Format(http.TimeFormat), 4 * time.Minute, 5 * time.Minute},
		{429, "99999999999999", proofBusyMax - time.Second, proofBusyMax},
		{503, "30", 29 * time.Second, 30 * time.Second},
	} {
		s := newProofSite(t)
		s.answer(c.status, `{"error":"slow down"}`, "Retry-After", c.wait)
		var later Later
		for range 3 {
			if _, err := s.read(); !errors.As(err, &later) || later.In() < c.low || later.In() > c.high {
				t.Error(c, later.In(), err)
			}
		}
		// It holds for whatever else there is to ask the website.
		if _, err := Registered(t.Context(), s.Client(), s.box()); !errors.As(err, &later) || s.times() != 1 {
			t.Error("asked during the pause", err, s.times())
		}
	}
}

func TestRegistered(t *testing.T) {
	s := newProofSite(t)
	for body, want := range map[string]bool{`{"matches":[true]}`: true, `{"matches":[false]}`: false} {
		s.answer(200, body)
		if got, err := Registered(t.Context(), s.Client(), s.box()); err != nil || got != want {
			t.Error(body, got, err)
		}
	}
	for _, body := range []string{`{}`, `{"matches":[true,true]}`, `{"matches":[1]}`, `<html>`} {
		s.answer(200, body)
		if _, err := Registered(t.Context(), s.Client(), s.box()); err == nil {
			t.Error("took", body)
		}
	}
}

func TestProofStaysPublic(t *testing.T) {
	s := newProofSite(t)
	if _, err := readProof(t.Context(), Client(), s.box(), false); err == nil || s.times() != 0 {
		t.Error("reached a private address", err)
	}
}
