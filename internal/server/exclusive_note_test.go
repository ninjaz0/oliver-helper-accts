package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// routes reads the paths out of the source, so that a new one is looked at, too.
func routes(t *testing.T) (out [][2]string) {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range regexp.MustCompile(`HandleFunc\("([A-Z]+) (/[^"]+)"`).FindAllStringSubmatch(string(src), -1) {
			out = append(out, [2]string{m[1], m[2]})
		}
	}
	return out
}

func TestNoteReachesOnlyTheAdministrator(t *testing.T) {
	var logged bytes.Buffer
	before := log.Writer()
	log.SetOutput(&logged)
	defer log.SetOutput(before)

	e := newUsageEnv(t, usageEnvOpts{upstream: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) }})
	f := e.gatewayFixture
	makeExclusiveOwner(t, f)
	const admin, secret = "admin-session", "测试客户甲"
	add := map[string]any{"line": fakeProfile, "plan": "plus", "note": " " + secret + "\n<b>微信</b> "}
	id := exclusiveRequest(t, f, "POST", "/api/admin/exclusive", admin, add, 201)["id"].(string)
	seen := func() string {
		note, _ := exclusiveRequest(t, f, "GET", "/api/state", admin, nil, 200)["exclusiveAccounts"].([]any)[0].(map[string]any)["note"].(string)
		return note
	}
	if got := seen(); got != secret+" <b>微信</b>" {
		t.Fatal(got)
	}
	profile := "/api/admin/exclusive/" + id + "/profile"
	exclusiveRequest(t, f, "PATCH", profile, admin, map[string]any{"note": ""}, 200)
	if got := seen(); got != "" {
		t.Fatal(got)
	}
	exclusiveRequest(t, f, "PATCH", profile, admin, map[string]any{"note": secret}, 200)
	reply := exclusiveRequest(t, f, "PATCH", profile, admin, map[string]any{"note": strings.Repeat(secret, 13)}, 400)
	if strings.Contains(reply["error"].(string), secret) || seen() != secret {
		t.Fatal(reply, seen())
	}

	if err := f.store.SetClientLogin(store.ClientLoginOn, "platform"); err != nil {
		t.Fatal(err)
	}
	if err := f.store.AssignExclusive(id, f.device.TenantID, "platform"); err != nil {
		t.Fatal(err)
	}
	if err := f.store.CreateSession(f.sessionHash("owner"), "tenant", f.device.TenantID, time.Hour); err != nil {
		t.Fatal(err)
	}
	exclusiveRequest(t, f, "PATCH", profile, "owner", map[string]any{"note": "x"}, 403)

	var worked []string
	look := func(route [2]string, status int, body []byte) {
		if bytes.Contains(body, []byte(secret)) || bytes.Contains(body, []byte(`"note":`)) && route[1] != "/api/shop" {
			t.Errorf("%s %s has the note", route[0], route[1])
		}
		if status == 200 {
			worked = append(worked, route[1])
		}
	}
	body, _ := json.Marshal(map[string]string{"id": id, "deviceId": f.device.ID, "field": "password"})
	single, _ := json.Marshal(map[string]string{"id": id})
	for _, route := range routes(t) {
		path := regexp.MustCompile(`\{[^}]*\}`).ReplaceAllString(route[1], id)
		switch {
		case route[0] == "GET" && strings.HasPrefix(path, "/api/"), strings.HasPrefix(path, "/api/exclusive/"):
			r := httptest.NewRequest(route[0], "https://portal.example.test"+path, bytes.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "owner"})
			w := httptest.NewRecorder()
			f.Handler().ServeHTTP(w, r)
			look(route, w.Code, w.Body.Bytes())
		case route[0] == "GET" && strings.HasPrefix(path, "/agent/"), strings.HasPrefix(path, "/agent/v1/exclusive/"):
			for _, in := range [][]byte{single, body} {
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second) // the stream does not end
				r, err := http.NewRequestWithContext(ctx, route[0], f.agent.URL+path, bytes.NewReader(in))
				if err != nil {
					t.Fatal(err)
				}
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("X-ACCTS-Features", "client-login")
				resp, err := f.client.Do(r)
				if err == nil {
					raw, _ := io.ReadAll(resp.Body)
					resp.Body.Close()
					look(route, resp.StatusCode, raw)
				}
				cancel()
			}
		}
	}
	for _, path := range []string{"/api/state", "/agent/v1/state", "/agent/v1/exclusive/login/start"} {
		if !slices.Contains(worked, path) {
			t.Errorf("%s did not answer, so nothing was checked", path)
		}
	}
	if seen() != secret {
		t.Fatal("the note is gone")
	}
	log.SetOutput(before)
	if strings.Contains(logged.String(), secret) {
		t.Fatal("the note is in the log")
	}
	audit, _ := json.Marshal(exclusiveRequest(t, f, "GET", "/api/audit-logs", admin, nil, 200))
	if strings.Contains(string(audit), secret) || !strings.Contains(string(audit), "已修改备注") {
		t.Fatal("wrong record of the change")
	}
}
