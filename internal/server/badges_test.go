package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestBadgeRoutesAndWorker(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	sess := e.tenantSession(t, e.tenant)
	const admin = "admin-session"
	if e.web(t, sess, "GET", "/api/badges", 200)["enabled"] != false {
		t.Fatal("default on")
	}
	e.web(t, admin, "GET", "/api/badges", 403)
	e.web(t, sess, "GET", "/api/badges?tenantId=other", 403)
	e.web(t, sess, "GET", "/api/admin/badges", 403)
	e.web(t, sess, "POST", "/api/badges/claim", 403)
	put := func(who, path, body string, want int) {
		t.Helper()
		req := httptest.NewRequest("PUT", path, strings.NewReader(body))
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: who})
		w := httptest.NewRecorder()
		e.Handler().ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
	put(admin, "/api/admin/badges", `{"mode":"invalid"}`, 400)
	put(admin, "/api/admin/badges", `{"mode":"all"}`, 200)
	put(sess, "/api/badges/notifications", `{"notify":false}`, 200)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); e.RunBadges(ctx) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("shutdown blocked")
		}
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		a := e.web(t, sess, "GET", "/api/badges", 200)
		if a["ready"] == true && a["notify"] == false {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(a)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
