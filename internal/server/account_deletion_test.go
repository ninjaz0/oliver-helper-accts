package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
)

func confirmFixtureDeletion(t *testing.T, f *gatewayFixture, id, session string) {
	t.Helper()
	path := "/api/accounts/" + id + "/deletion"
	preview := exclusiveRequest(t, f, "GET", path, session, nil, 200)
	exclusiveRequest(t, f, "POST", path, session, map[string]any{"impactVersion": preview["impactVersion"]}, 200)
}

func TestDeletionAPIPreviewConfirmCleanupAndReplay(t *testing.T) {
	f := newGatewayFixture(t, nil)
	g, a := f.lease(t)
	path := "/api/accounts/" + a.ID + "/deletion"
	history := "/api/account-deletions"
	req := httptest.NewRequest(http.MethodGet, path, nil)
	w := httptest.NewRecorder()
	f.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatal("anonymous preview", w.Code)
	}
	f.asTenant(t, f.device.TenantID, http.MethodGet, path, nil, 403)
	f.asTenant(t, f.device.TenantID, http.MethodPost, path, map[string]any{}, 403)
	f.asTenant(t, f.device.TenantID, http.MethodGet, history, nil, 403)
	f.call(t, "/api/accounts/nonexistent/deletion", nil, 404)
	f.call(t, history+"?limit=0", nil, 400)
	f.call(t, history+"?offset=-1", nil, 400)
	f.call(t, history+"?limit=101", nil, 400)
	f.call(t, history+"?limit=oops", nil, 400)
	f.call(t, history+"?attention=oops", nil, 400)
	f.call(t, path, map[string]any{}, 400)
	p := f.call(t, path, nil, 200)
	input := map[string]any{"impactVersion": p["impactVersion"], "reason": "仅管理端可见", "revokeUpstream": false}
	f.call(t, path, map[string]any{"impactVersion": p["impactVersion"], "bogus": "field"}, 400)
	f.call(t, path, map[string]any{"impactVersion": p["impactVersion"], "reason": strings.Repeat("长", 201)}, 400)
	if len(p["users"].([]any)) != 1 || p["deletedAt"] != nil || p["id"] != a.ID || p["kind"] != "lease" {
		t.Fatal("wrong preview", p)
	}
	if err := f.store.RecordGrantPush(g.ID); err != nil {
		t.Fatal(err)
	}
	f.call(t, path, input, 409)
	if page := f.call(t, history, nil, 200); page["total"] != float64(0) {
		t.Fatal("stale preview deleted account")
	}
	ch := make(chan hub.ServerMessage, 8)
	conn := f.hub.Register(f.device.ID, ch, nil, func() {})
	defer f.hub.Unregister(f.device.ID, conn)
	f.hub.Activate(f.device.ID, conn, hub.ServerMessage{Type: "activated", GrantID: g.ID, DeviceSeq: g.DeviceSeq})
	<-ch
	cancelled := false
	f.flows.byID["old"] = &loginFlow{id: "old", method: deviceMethod, status: "pending", target: loginTarget{reauthID: a.ID}, cancel: func() { cancelled = true }}
	f.flows.byID["completing"] = &loginFlow{id: "completing", method: linkMethod, status: "completing", target: loginTarget{reauthID: a.ID}}
	f.flows.byID["other"] = &loginFlow{id: "other", method: deviceMethod, status: "pending", target: loginTarget{reauthID: "other"}}
	f.flows.byID["pkce-old"] = &loginFlow{id: "pkce-old", method: linkMethod, status: "pending", target: loginTarget{reauthID: a.ID}}
	f.flows.byID["pkce-new"] = &loginFlow{id: "pkce-new", method: linkMethod, status: "pending"}
	p = f.call(t, path, nil, 200)
	input["impactVersion"] = p["impactVersion"]
	if cancelled || len(ch) > 0 {
		t.Fatal("preview caused external effects")
	}
	r := f.call(t, path, input, 200)
	if r["deletedAt"] == nil || r["reason"] != input["reason"] || r["revokeStatus"] != "skipped" || r["actor"] != "platform_key" {
		t.Fatal("incomplete receipt", r)
	}
	if !cancelled || f.flows.byID["old"].status != "cancelled" || f.flows.byID["old"].message != "账号已删除，请刷新列表" ||
		f.flows.byID["completing"].status != "completing" ||
		f.flows.byID["other"].status != "pending" || f.flows.byID["pkce-old"].status != "cancelled" || f.flows.byID["pkce-new"].status != "pending" {
		t.Fatal("wrong login flows cancelled")
	}
	select {
	case msg := <-ch:
		if msg.Type != "lease_return" || msg.GrantID != g.ID || msg.AccountID != a.ID || strings.Contains(msg.Reason, input["reason"].(string)) {
			t.Fatal("wrong device notification", msg.Type)
		}
	default:
		t.Fatal("no cleanup notification")
	}
	input["reason"] = "新原因"
	input["revokeUpstream"] = true
	for _, again := range []map[string]any{f.call(t, path, input, 200), f.call(t, path, nil, 200)} {
		if again["reason"] != r["reason"] || again["deletedAt"] != r["deletedAt"] || again["revokeStatus"] != "skipped" {
			t.Fatal("replay changed result", again)
		}
	}
	if len(ch) != 0 {
		t.Fatal("duplicate notification")
	}
	if state := f.call(t, "/agent/v1/state", nil, 200); state["grant"] != nil {
		t.Fatal("deleted grant still active")
	}
	base := "/agent/v1/lease/return"
	receipt := base + "/receipt?grantId=" + g.ID
	if rec := f.call(t, receipt, nil, 200); rec["status"] != "returning" {
		t.Fatal("missing cleanup request", rec)
	}
	ack := hub.AgentMessage{AccountID: a.ID, GrantID: g.ID, Generation: a.Generation + 1, Reason: "stop"}
	up := f.call(t, base+"/upload", ack, 200)
	if up["generation"] != float64(ack.Generation) {
		t.Fatal("staging failed", up)
	}
	ack.Wiped = true
	f.call(t, base+"/confirm", ack, 200)
	f.call(t, base+"/confirm", ack, 200)
	if rec := f.call(t, receipt, nil, 200); rec["status"] != "returned" || rec["closedAt"] == "" {
		t.Fatal("missing receipt", rec)
	}
	page := f.call(t, history+"?limit=1&offset=0", nil, 200)
	record := page["records"].([]any)[0].(map[string]any)
	device := record["users"].([]any)[0].(map[string]any)["devices"].([]any)[0].(map[string]any)
	if device["cleanup"] != "returned" || device["returnedAt"] == nil || page["total"] != float64(1) || page["attention"] != float64(0) {
		t.Fatal(page)
	}
	if f.call(t, history+"?attention=1", nil, 200)["total"] != float64(0) {
		t.Fatal("opted-out logout flagged")
	}
	if did, err := f.store.ProcessRevocation(t.Context(), func(context.Context, string, string) error { t.Fatal("opted-out"); return nil }); did || err != nil {
		t.Fatal(err)
	}
}

func TestDeletionAPIDefaultRevokeWorker(t *testing.T) {
	var calls atomic.Int32
	f := newGatewayFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/oauth/revoke" || r.FormValue("token") != "lease" {
			t.Errorf("unexpected mock request %s", r.URL.Path)
		}
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); f.coord.Run(ctx) }()
	defer func() { cancel(); <-done }()
	_, a := f.lease(t)
	path := "/api/accounts/" + a.ID + "/deletion"
	p := f.call(t, path, nil, 200)
	input := map[string]any{"impactVersion": p["impactVersion"]}
	r := f.call(t, path, input, 200)
	if r["revokeStatus"] != "pending" {
		t.Fatal(r)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		page := f.call(t, "/api/account-deletions", nil, 200)
		status := page["records"].([]any)[0].(map[string]any)["revokeStatus"]
		if status == "accepted" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("worker did not process deletion", status)
		}
		time.Sleep(5 * time.Millisecond)
	}
	replay := f.call(t, path, input, 200)
	if replay["revokeStatus"] != "accepted" || calls.Load() != 1 {
		t.Fatal("scheduled more than once", calls.Load())
	}
	raw, _ := json.Marshal(replay)
	for _, needle := range []string{"refreshToken", "accessToken", "fingerprint", "enc_payload", "proxyUrl", "identity_hash"} {
		if strings.Contains(string(raw), needle) {
			t.Fatal("sensitive field in API", needle)
		}
	}
}
