package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

const annAdmin = "/api/admin/announcements"

func TestAnnouncementSharedBanners(t *testing.T) {
	f := newGatewayFixture(t, nil)
	tenant := f.device.TenantID
	f.asTenant(t, tenant, "GET", annAdmin, nil, 403)
	call := func(method, path string, body any, want int) map[string]any {
		return controlRequest(t, f, "tenant-"+tenant, method, path, body, want)
	}
	call("POST", annAdmin, map[string]string{"action": "create"}, 403)
	f.call(t, statusPath, map[string]any{"action": "audience", "revision": 0, "audience": "all"}, 200)
	f.call(t, statusPath, map[string]any{"action": "publish", "revision": 1, "scope": "codex", "level": "degraded", "text": "暂时变慢", "minutes": 60}, 200)
	for _, level := range []string{"important", "normal"} {
		f.call(t, annAdmin, map[string]any{"action": "create", "title": level, "level": level, "body": "<b>原文</b>", "audience": "selected", "recipients": []string{tenant}, "expiresAt": time.Now().Add(time.Hour), "requestId": "creation-request-" + level}, 200)
	}
	var id string
	for _, v := range []map[string]any{call("GET", "/api/state", nil, 200), f.call(t, "/agent/v1/state", nil, 200)} {
		rows := v["banners"].([]any)
		if len(rows) != 2 || rows[0].(map[string]any)["kind"] != "incident" || v["moreAnnouncements"] != float64(1) || v["hasAnnouncements"] != true {
			t.Fatal(rows)
		}
		note := rows[1].(map[string]any)
		if note["level"] != "important" || note["body"] != nil || note["recipients"] != nil || note["dismissible"] != true {
			t.Fatal(note)
		}
		id = note["id"].(string)
		if v["deviceId"] != nil {
			var legacy agent.RemoteDeviceState
			if err := json.Unmarshal(mustJSON(t, v), &legacy); err != nil || legacy.Grants == nil || legacy.ServerTime == "" {
				t.Fatal(err)
			}
		}
	}
	item := call("GET", "/api/announcements?id="+id, nil, 200)["items"].([]any)[0].(map[string]any)
	if item["body"] != "<b>原文</b>" || item["recipients"] != nil || item["audience"] != nil {
		t.Fatal(item)
	}
	call("POST", "/api/announcements/read", map[string]any{"id": id, "revision": 1}, 200)
	req, _ := http.NewRequestWithContext(t.Context(), "GET", f.agent.URL+"/agent/v1/announcements", nil)
	req.Header.Set(buildHeader, "750")
	res, err := f.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var result struct {
		Items []struct {
			ID   string
			Read bool
		}
	}
	if err = json.NewDecoder(res.Body).Decode(&result); err != nil || len(result.Items) != 2 || result.Items[1].ID != id || !result.Items[1].Read {
		t.Fatal(result, err)
	}
	v := f.call(t, "/agent/v1/state", nil, 200)
	if v["moreAnnouncements"] != nil || v["banners"].([]any)[1].(map[string]any)["level"] != "normal" {
		t.Fatal("stale banner")
	}
	// Reading the second notice on a computer also clears it in the portal.
	second := result.Items[0].ID
	payload := mustJSON(t, map[string]any{"id": second, "revision": 1})
	ack, err := http.NewRequestWithContext(t.Context(), "POST", f.agent.URL+"/agent/v1/announcements/read", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	ack.Header.Set(buildHeader, "750")
	ack.Header.Set("Content-Type", "application/json")
	r, err := f.client.Do(ack)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		t.Fatal(r.StatusCode)
	}
	web := call("GET", "/api/state", nil, 200)
	if len(web["banners"].([]any)) != 1 || web["openaiStatus"] == nil || web["hasAnnouncements"] != true || web["announcementsVersion"] != v["announcementsVersion"] {
		t.Fatal("device read was not reflected in portal state")
	}
	f.call(t, annAdmin, map[string]any{"action": "withdraw", "id": second, "revision": 1}, 200)
	call("GET", "/api/announcements?id="+second, nil, 404)
	call("POST", "/api/announcements/read", map[string]any{"id": second, "revision": 1}, 404)
	if call("GET", "/api/state", nil, 200)["announcementsVersion"] == v["announcementsVersion"] {
		t.Fatal("withdrawal did not invalidate open details")
	}
}

func TestAnnouncementFreshness(t *testing.T) {
	f := newAuthFixture(t)
	b := f.at(t, "198.51.100.9")
	b.do("POST", "/api/auth/login", map[string]string{"key": "test-admin"}, 200)
	in := map[string]any{"action": "create", "level": "normal", "title": "标题", "audience": "all", "requestId": "request-0000000001", "expiresAt": f.now.Add(time.Hour)}
	verify := func() {
		t.Helper()
		f.now = f.now.Add(11 * time.Minute)
		if v := b.do("POST", annAdmin, in, 403); v["code"] != "verify_required" {
			t.Fatal(v)
		}
		if err := f.store.VerifySession(f.sessionHash(b.cookie)); err != nil {
			t.Fatal(err)
		}
		b.do("POST", annAdmin, in, 200)
	}
	verify()
	in = b.do("GET", annAdmin, nil, 200)["items"].([]any)[0].(map[string]any)
	in["action"] = "edit"
	in["title"] = "新标题"
	verify()
	f.now = f.now.Add(11 * time.Minute)
	b.do("POST", annAdmin, map[string]any{"action": "withdraw", "id": in["id"], "revision": 2}, 200)
}
