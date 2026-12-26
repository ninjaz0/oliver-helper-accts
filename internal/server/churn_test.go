package server

import (
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func TestChurnRoutes(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	db := rawDB(t, e.dbPath)
	now := e.store.Now().Unix()
	base := "/api/admin/churn"
	call := func(path string, body any, status int) map[string]any {
		method := "GET"
		if body != nil {
			method = "POST"
		}
		return controlRequest(t, e.gatewayFixture, "admin-session", method, base+path, body, status)
	}
	e.asTenant(t, e.tenant, "GET", base, nil, 403)
	e.asTenant(t, e.tenant, "POST", base+"/"+e.tenant, map[string]string{"action": "mark"}, 403)
	call("", nil, 202)
	for _, q := range []string{
		"UPDATE tenants SET user_kind='exclusive'",
		"UPDATE devices SET last_seen_at=?1",
		"INSERT INTO shop_products(id,name,price,effect,created_at,updated_at) VALUES('p','demo',100,'exclusive',1,1)",
		"INSERT INTO exclusive_accounts(id,email,enc_profile,created_at,ends_at,tenant_id) SELECT 'x','demo@example.test',X'00',?1-864000,?1+864000,id FROM tenants",
		"INSERT INTO shop_orders(id,tenant_id,product_id,name,effect,plan,days,rebate_bp,cash,bonus,status,card_id,paid_at,started_at,ends_at,idem) SELECT 'o',id,'p','demo','exclusive','plus',20,0,100,0,'active','x',?1-864000,?1-864000,?1+864000,'demo' FROM tenants",
		"INSERT INTO client_reports(id,request_hash,tenant_id,device_id,verified,kind,category,created_at,updated_at) SELECT 'r','r',tenant_id,id,1,'error','login',?1,?1 FROM devices",
	} {
		if _, err := db.Exec(q, now); err != nil {
			t.Fatal(err)
		}
	}
	if !e.refreshVisits(t.Context()) {
		t.Fatal("scan failed")
	}
	one := func(path string) map[string]any {
		v := call(path, nil, 200)
		if v["total"] != float64(1) {
			t.Fatal(v)
		}
		return v["items"].([]any)[0].(map[string]any)
	}
	v := one("")
	if v["kind"] != "first" || v["errors"] != float64(1) {
		t.Fatal(v)
	}
	act := func(a string, version any, status int) map[string]any {
		return call("/"+e.tenant, map[string]any{"action": a, "version": version}, status)
	}
	act("detail", v["version"], 200)
	act("copy", v["version"], 200)
	checkCopies := func(want int) {
		t.Helper()
		var got int
		if err := db.QueryRow("SELECT count(*) FROM audit_logs WHERE action='churn.copy' AND target_id=? AND tenant_id=''", e.tenant).Scan(&got); err != nil || got != want {
			t.Fatal("copy audit", got, err)
		}
	}
	checkCopies(1)
	one("")
	mark := act("mark", v["version"], 200)
	act("mark", v["version"], 409)
	if call("", nil, 200)["total"] != float64(0) || one("?view=contacted")["version"] != mark["mark"] {
		t.Fatal("missing mark")
	}
	act("undo", "old", 409)
	act("undo", mark["mark"], 200)
	one("?view=all")
	if _, err := db.Exec("UPDATE shop_orders SET help='help'"); err != nil {
		t.Fatal(err)
	}
	act("copy", v["version"], 409)
	checkCopies(2)
	if call("", nil, 200)["total"] != float64(0) {
		t.Fatal("stale reminder")
	}
}

func TestChurnNoLedgerWorkOnOverview(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	if !e.refreshVisits(t.Context()) {
		t.Fatal("scan")
	}
	db := rawDB(t, filepath.Join(filepath.Dir(e.dbPath), "usage.db"))
	if _, err := db.Exec("DROP TABLE usage_hourly"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Go(func() {
			w := httptest.NewRecorder()
			e.handleVisits(w, httptest.NewRequest("GET", "/api/admin/churn", nil), authCtx{})
			if w.Code != 200 {
				t.Error(w.Code)
			}
		})
	}
	e.refreshVisits(t.Context())
	wg.Wait()
}

func TestChurnOrderingAndWindow(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	now := time.Date(2026, 2, 3, 0, 0, 0, 0, visitZone)
	e.store.SetClock(func() time.Time { return now })
	db := rawDB(t, e.dbPath)
	_, err := db.Exec(`UPDATE tenants SET user_kind='exclusive';
 INSERT INTO shop_products(id,name,price,effect,created_at,updated_at) VALUES('p','demo',100,'exclusive',1,1);
 INSERT INTO shop_orders(id,tenant_id,product_id,name,effect,plan,days,rebate_bp,cash,bonus,status,paid_at,started_at,ends_at,closed_at,idem)
 SELECT 'o',id,'p','demo','exclusive','plus',28,0,100,0,'ended',?1-2592000,?1-2592000,?1-172800,?1-172800,'demo' FROM tenants`, now.Unix())
	if err != nil {
		t.Fatal(err)
	}
	list, _, err := e.buildVisits(t.Context())
	if err != nil || list.Expired != 1 || len(list.Items) != 1 || list.Items[0].Kind != "expired" {
		t.Fatal(list, err)
	}
	now = now.Add(-time.Second)
	list, _, err = e.buildVisits(t.Context())
	if err != nil || len(list.Items) != 0 {
		t.Fatal(list, err)
	}
	now = now.AddDate(0, 1, 0)
	list, _, err = e.buildVisits(t.Context())
	if err != nil || list.Expired != 0 {
		t.Fatal(list, err)
	}
	e.store.SetClock(time.Now)
	c := &e.visits
	for i := range 35 {
		c.list.Items = append(c.list.Items, visit{ID: fmt.Sprint(i), Kind: "idle"})
	}
	c.ready = true
	for url, want := range map[string]int{"": 3, "?view=all": 30, "?view=all&offset=30": 5} {
		got := controlRequest(t, e.gatewayFixture, "admin-session", "GET", "/api/admin/churn"+url, nil, 200)
		if len(got["items"].([]any)) != want {
			t.Fatal(got)
		}
	}
	sorted := orderVisits([]visit{{Kind: "expired"}, {Kind: "idle"}, {Kind: "first"}, {Kind: "first", Errors: 2}})
	if sorted[0].Errors != 2 || sorted[2].Kind != "idle" || sorted[3].Kind != "expired" {
		t.Fatal(sorted)
	}
}

func TestChurnRefreshFailureReported(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	db := rawDB(t, e.dbPath)
	if _, err := db.Exec("DROP TABLE churn_contacts"); err != nil {
		t.Fatal(err)
	}
	if e.refreshVisits(t.Context()) {
		t.Fatal("scan succeeded without contacts")
	}
	e.errors.Close() // Flush the background error without any HTTP request.
	list, err := e.store.ServerErrors(store.ReportFilter{Limit: 10})
	if err != nil || len(list) != 1 || list[0].Component != "churn" || list[0].Level != "error" {
		t.Fatal(list, err)
	}
	controlRequest(t, e.gatewayFixture, "admin-session", "GET", "/api/admin/churn", nil, 503)
}
