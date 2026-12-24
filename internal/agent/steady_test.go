package agent

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestSteadyClockFollowsOnlyWhatHasPassed(t *testing.T) {
	set, up := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC), time.Hour
	began := set
	clock := steadyClock(func() time.Time { return set }, func() time.Duration { return up })
	for _, step := range []struct{ set, up, want time.Duration }{
		{0, 0, 0}, {time.Second, time.Second, time.Second}, {-time.Minute, 0, time.Second}, {48 * time.Hour, time.Second, 2 * time.Second},
		{8 * time.Hour, 8 * time.Hour, 8*time.Hour + 2*time.Second}, {0, -time.Second, 8*time.Hour + 2*time.Second},
	} {
		set, up = set.Add(step.set), up+step.up
		if got := clock().Sub(began); got != step.want {
			t.Fatalf("%v after %+v", got, step)
		}
	}
	// The real one moves, and with it the clock of a new Core.
	c, _ := newTestCore(t)
	a := c.clock()
	time.Sleep(60 * time.Millisecond)
	b := c.clock()
	if d := b.wall.Sub(a.wall); d < 30*time.Millisecond || d > 5*time.Second {
		t.Fatal("the uptime of this system does not work:", d)
	}
}

func TestOnlyTheServerEndsAGrant(t *testing.T) {
	c, _ := managedShare(t, "")
	answer := func(status int, kind, cache, body string) *http.Response {
		h := http.Header{}
		h.Set("Content-Type", kind)
		h.Set("Cache-Control", cache)
		return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body))}
	}
	const known = `{"error":"设备未登录或已被吊销"}`
	other := errors.New("failed to dial")
	cert := &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}
	for name, tc := range map[string]struct {
		res  *http.Response
		err  error
		want bool // it says nothing
	}{
		"the server":        {answer(401, "application/json; charset=utf-8", "no-store", known), other, false},
		"a gateway":         {answer(401, "application/json", "no-store", `{"error":"unauthorized"}`), other, true},
		"a cached answer":   {answer(401, "application/json", "", known), other, true},
		"403":               {answer(403, "text/html", "", "blocked"), other, true},
		"404":               {answer(404, "text/plain", "", "404 page not found"), other, true},
		"503":               {answer(503, "text/plain", "", ""), other, false}, // is tried again anyway
		"no answer":         {nil, other, false},
		"other certificate": {nil, cert, true},
	} {
		if got := c.notFromServer(tc.res, tc.err); got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
	}
	// Somebody who just clicks has nothing to lose, and wants to know the reason.
	c.life.TargetGrant = nil
	if c.notFromServer(answer(403, "", "", ""), other) || c.notFromServer(nil, cert) {
		t.Error("a first connection does not say what is wrong")
	}
}
