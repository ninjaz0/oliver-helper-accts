package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestBadgeModeNeedsFreshVerification(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	const path = "/api/admin/badges"
	const admin = "admin-session"
	later := e.store.Now().Add(11 * time.Minute)
	e.store.SetClock(func() time.Time { return later })
	got := exclusiveRequest(t, e.gatewayFixture, "PUT", path, admin, map[string]string{"mode": "all"}, 403)
	if got["code"] != "verify_required" || e.web(t, admin, "GET", path, 200)["mode"] != "off" {
		t.Fatal(got)
	}
	if err := e.store.VerifySession(e.sessionHash(admin)); err != nil {
		t.Fatal(err)
	}
	exclusiveRequest(t, e.gatewayFixture, "PUT", path, admin, map[string]string{"mode": "all"}, 200)
}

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

func TestBadgeFirstVisitGoesBeforeBackgroundBatch(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	if err := e.store.SetBadgeMode("all", "admin"); err != nil {
		t.Fatal(err)
	}
	db := rawDB(t, e.dbPath)
	// Two batches sort before the visitor. Observe actual commit order,
	// independent of host speed and whether the timer or priority wins first.
	if _, err := db.Exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<32)
 INSERT INTO tenants(id,name,created_at) SELECT 'a'||i,'a'||i,? FROM n`, e.store.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	sess := e.tenantSession(t, e.tenant)
	for range 3 {
		e.web(t, sess, "GET", "/api/badges", 200)
	}
	if len(e.badgePriority) != 1 {
		t.Fatal("concurrent views must share one place")
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); e.RunBadges(ctx) }()
	defer func() { cancel(); <-done }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var first string
		if err := db.QueryRow("SELECT COALESCE((SELECT tenant_id FROM badge_progress ORDER BY rowid LIMIT 1),'')").Scan(&first); err != nil {
			t.Fatal(err)
		}
		if first == e.tenant {
			break
		}
		if first != "" || time.Now().After(deadline) {
			t.Fatalf("visitor was not first, got %q", first)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
