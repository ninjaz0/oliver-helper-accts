package oauth

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func TestClassifyHTTPBannedOnlyFromStructuredCodes(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for _, tc := range []struct {
		status int
		body   string
		want   string
		code   string
		team   bool
	}{
		{402, `{"detail":{"code":"deactivated_workspace"}}`, HealthBanned, "deactivated_workspace", true},
		{402, `{"error":{"code":"deactivated_workspace"}}`, HealthBanned, "deactivated_workspace", true},
		{403, `{"response":{"error":{"code":"account_suspended"}}}`, HealthBanned, "account_suspended", false},
		{401, `{"code":"suspended_account"}`, HealthBanned, "suspended_account", false},
		{403, `{"error":{"code":"organization_disabled"}}`, HealthBanned, "organization_disabled", false},
		{403, `{"error":{"code":"user_deactivated"}}`, HealthBanned, "user_deactivated", false},
		{403, `{"error":{"code":"account_banned"}}`, HealthBanned, "account_banned", false},
		{409, `{"detail":"sa_server_user_does_not_belong_to_workspace"}`, HealthBanned, "workspace_mismatch_409", false},
		{409, `{"error":{"code":"sa_server_user_does_not_belong_to_workspace"}}`, HealthBanned, "workspace_mismatch_409", false},
		// Free-text messages must never ban an account.
		{403, `{"error":{"message":"your account_suspended maybe","code":"forbidden"}}`, HealthProbeError, "http_403", false},
		{409, `{"error":{"code":"conflict"}}`, HealthProbeError, "http_409", false},
	} {
		c := ClassifyHTTP(tc.status, nil, []byte(tc.body), now)
		if c.Status != tc.want || c.Code != tc.code || c.TeamLinked != tc.team {
			t.Errorf("%d %s: got %+v", tc.status, tc.body, c)
		}
	}
}

func TestClassifyHTTPAuthAndRefreshVerify(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for _, code := range []string{"invalid_grant", "invalid_refresh_token", "app_session_terminated", "refresh_token_reused",
		"refresh_token_invalidated", "token_revoked", "token_invalidated", "token_expired", "invalid_token",
		"invalid_client", "unauthorized_client", "access_denied"} {
		for _, body := range []string{fmt.Sprintf(`{"error":%q}`, code), fmt.Sprintf(`{"error":{"code":%q}}`, code)} {
			c := ClassifyHTTP(401, nil, []byte(body), now)
			if c.Status != HealthAuthInvalid || c.Code != code || c.NeedsRefreshVerify {
				t.Errorf("%s: %+v", body, c)
			}
		}
		if !isTerminalOAuthError(400, []byte(fmt.Sprintf(`{"error":%q}`, code))) {
			t.Errorf("refresh code %s should be terminal", code)
		}
	}
	plain := ClassifyHTTP(401, nil, []byte(`{"error":{"message":"expired"}}`), now)
	if plain.Status != HealthProbeError || !plain.NeedsRefreshVerify || plain.Code != "http_401" {
		t.Fatalf("plain 401 must only request a refresh verification: %+v", plain)
	}
	detail := ClassifyHTTP(401, nil, []byte(`{"detail":"Unauthorized"}`), now)
	if detail.Status != HealthAuthInvalid || detail.Code != "unauthorized" {
		t.Fatalf("detail Unauthorized: %+v", detail)
	}
	if ClassifyHTTP(401, nil, nil, now).Status == HealthBanned {
		t.Fatal("a 401 must never ban")
	}
}

func TestClassifyHTTP403AntiFalsePositive(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	html := http.Header{"Content-Type": {"text/html; charset=utf-8"}}
	for _, tc := range []struct {
		header http.Header
		body   string
		code   string
		strike bool
	}{
		{nil, `{"cloudflare_error":true,"code":1010,"error_name":"x"}`, "cf_1010", false},
		{nil, `{"error_name":"browser_signature_banned"}`, "cf_1010", false},
		{http.Header{"Cf-Ray": {"abc"}}, `{"code":1010}`, "cf_1010", false},
		{html, `<html><body>error code: 1010</body></html>`, "cf_1010", false},
		{html, `<html><body>Access denied</body></html>`, "html_403", false},
		{nil, `<!DOCTYPE html><html></html>`, "html_403", false},
		{nil, `{}`, "http_403_unstructured", false},
		{nil, `{"error":{"code":"forbidden","message":"nope"}}`, "http_403", true},
	} {
		c := ClassifyHTTP(403, tc.header, []byte(tc.body), now)
		if c.Status != HealthProbeError || c.Code != tc.code || c.Strike403 != tc.strike || c.Severe() {
			t.Errorf("%s: %+v", tc.body, c)
		}
	}
}

func TestClassifyRateLimitResetSources(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	h := http.Header{}
	h.Set("x-codex-primary-reset-after-seconds", "120")
	h.Set("x-codex-primary-used-percent", "100")
	c := ClassifyHTTP(429, h, []byte(`{"error":{"code":"rate_limit_exceeded"}}`), now)
	if c.Status != HealthRateLimited || c.Code != "rate_limit_exceeded" || c.ResetAt != now.Unix()+120 {
		t.Fatalf("primary header reset: %+v", c)
	}
	h = http.Header{}
	h.Set("x-codex-primary-reset-after-seconds", "3600")
	h.Set("x-codex-primary-used-percent", "100")
	h.Set("x-codex-secondary-reset-after-seconds", "86400")
	h.Set("x-codex-secondary-used-percent", "100")
	if c := ClassifyHTTP(429, h, nil, now); c.ResetAt != now.Unix()+86400 {
		t.Fatalf("both windows exhausted must pick max reset: %+v", c)
	}
	if c := ClassifyHTTP(500, nil, []byte(`{"error":{"code":"deactivated_workspace"}}`), now); c.Status != HealthProbeError || c.TeamLinked {
		t.Fatalf("5xx must never team-link ban: %+v", c)
	}
	h = http.Header{"Retry-After": {"30"}}
	body := fmt.Sprintf(`{"error":{"type":"usage_limit_reached","resets_at":%d}}`, now.Unix()+900)
	if c := ClassifyHTTP(429, h, []byte(body), now); c.Code != "usage_limit_reached" || c.ResetAt != now.Unix()+900 {
		t.Fatalf("body resets_at: %+v", c)
	}
	if c := ClassifyHTTP(429, nil, []byte(`{"error":{"resets_in_seconds":45}}`), now); c.ResetAt != now.Unix()+45 {
		t.Fatalf("resets_in_seconds: %+v", c)
	}
	if c := ClassifyHTTP(429, nil, nil, now); c.Status != HealthRateLimited || c.ResetAt != now.Unix()+600 {
		t.Fatalf("unknown reset defaults to 10m: %+v", c)
	}
	for _, s := range []int{500, 502, 503} {
		if c := ClassifyHTTP(s, nil, []byte(`oops`), now); c.Status != HealthProbeError || c.Severe() {
			t.Fatalf("5xx must only be a diagnostic: %+v", c)
		}
	}
	if c := ClassifyError(errors.New("dial tcp: refused"), now); c.Status != HealthProbeError || c.Code != "network_error" {
		t.Fatalf("network: %+v", c)
	}
}

func TestClassifyUsageDowngradeAndExhaustion(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	ok := UsageResult{Quota: store.QuotaSnapshot{Allowed: true, PrimaryUsedPercent: 40}, PlanType: "plus"}
	if c := ClassifyUsage(ok, "plus", now); c.Status != HealthHealthy {
		t.Fatalf("healthy: %+v", c)
	}
	free := UsageResult{Quota: store.QuotaSnapshot{Allowed: true}, PlanType: "free"}
	if c := ClassifyUsage(free, "team", now); c.Status != HealthDowngraded || c.Code != "downgraded_free" {
		t.Fatalf("downgrade: %+v", c)
	}
	if c := ClassifyUsage(free, "", now); c.Status != HealthHealthy {
		t.Fatalf("an always-free account is not downgraded: %+v", c)
	}
	reset := now.Add(3 * time.Hour).UTC().Format(time.RFC3339)
	full := UsageResult{Quota: store.QuotaSnapshot{Allowed: true, SecondaryUsedPercent: 100, SecondaryResetAt: reset}, PlanType: "plus"}
	if c := ClassifyUsage(full, "plus", now); c.Status != HealthRateLimited || c.ResetAt != now.Add(3*time.Hour).Unix() {
		t.Fatalf("7d exhausted: %+v", c)
	}
	blocked := UsageResult{Quota: store.QuotaSnapshot{Allowed: false}}
	if c := ClassifyUsage(blocked, "", now); c.Status != HealthRateLimited {
		t.Fatalf("allowed=false: %+v", c)
	}
}

func TestProbeCodexResponsesAndUsagePlan(t *testing.T) {
	var mode string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/backend-api/wham/usage":
			fmt.Fprint(w, `{"plan_type":"team","rate_limit":{"allowed":true,"primary_window":{"used_percent":12}}}`)
			return
		case "/backend-api/codex/responses":
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer at-probe" || r.Header.Get("chatgpt-account-id") != "cg-1" ||
			r.Header.Get("OpenAI-Beta") != "responses=experimental" || r.Header.Get("Accept") != "text/event-stream" ||
			r.Header.Get("originator") == "" || r.Header.Get("User-Agent") == "" {
			t.Errorf("missing probe headers: %v", r.Header)
		}
		var payload map[string]any
		raw, _ := io.ReadAll(r.Body)
		if json.Unmarshal(raw, &payload) != nil || payload["model"] != DefaultProbeModel || payload["stream"] != true || payload["store"] != false {
			t.Errorf("unexpected payload %s", raw)
		}
		switch mode {
		case "ok":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: response.created\ndata: {\"type\":\"response.created\"}\n\n")
			w.(http.Flusher).Flush()
			// A slow tail must not be awaited: the probe closes after the first event.
			time.Sleep(50 * time.Millisecond)
			fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\"}\n\n")
		case "409":
			w.WriteHeader(409)
			fmt.Fprint(w, `{"detail":{"code":"sa_server_user_does_not_belong_to_workspace"}}`)
		case "created_then_failed":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: response.created\ndata: {\"type\":\"response.created\"}\n\n")
			fmt.Fprint(w, "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"account_suspended\"}}}\n\n")
		case "created_only_eof":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: response.created\ndata: {\"type\":\"response.created\"}\n\n")
		case "failed":
			fmt.Fprint(w, "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"usage_limit_reached\",\"resets_in_seconds\":60}}}\n\n")
		case "402":
			w.WriteHeader(402)
			fmt.Fprint(w, `{"detail":{"code":"deactivated_workspace"}}`)
		}
	}))
	defer srv.Close()
	c := NewClient()
	defer c.CloseIdleConnections()
	c.ChatGPTBaseURL = srv.URL
	now := time.Now()

	mode = "ok"
	if err := c.ProbeCodexResponses(t.Context(), "at-probe", "cg-1", ""); err != nil {
		t.Fatalf("healthy SSE probe: %v", err)
	}
	mode = "409"
	err := c.ProbeCodexResponses(t.Context(), "at-probe", "cg-1", "")
	if cl := ClassifyError(err, now); cl.Status != HealthBanned || cl.Code != "workspace_mismatch_409" {
		t.Fatalf("409: %v %+v", err, cl)
	}
	if strings.Contains(err.Error(), "at-probe") {
		t.Fatal("probe error leaked the token")
	}
	mode = "failed"
	err = c.ProbeCodexResponses(t.Context(), "at-probe", "cg-1", "")
	if cl := ClassifyError(err, now); cl.Status != HealthRateLimited || cl.Code != "usage_limit_reached" {
		t.Fatalf("stream failure: %v %+v", err, cl)
	}
	mode = "created_then_failed"
	err = c.ProbeCodexResponses(t.Context(), "at-probe", "cg-1", "")
	if cl := ClassifyError(err, now); cl.Status != HealthBanned || cl.Code != "account_suspended" {
		t.Fatalf("created then failed must be caught: %v %+v", err, cl)
	}
	mode = "created_only_eof"
	if err = c.ProbeCodexResponses(t.Context(), "at-probe", "cg-1", ""); err == nil {
		t.Fatal("created without output/completion must not pass as healthy")
	}
	mode = "402"
	err = c.ProbeCodexResponses(t.Context(), "at-probe", "cg-1", "")
	if cl := ClassifyError(err, now); cl.Status != HealthBanned || !cl.TeamLinked {
		t.Fatalf("402: %+v", cl)
	}

	res, err := c.FetchUsageResult(t.Context(), "at-probe", "cg-1", "")
	if err != nil || res.PlanType != "team" || res.Quota.PrimaryUsedPercent != 12 || !res.Quota.Allowed {
		t.Fatalf("usage result: %+v %v", res, err)
	}
}

func TestProbeCodexResponsesAutoDiscoversModelOn400(t *testing.T) {
	var modelsCalls, respCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/backend-api/codex/models":
			modelsCalls++
			fmt.Fprint(w, `{"models":[
				{"slug":"hidden-model","visibility":"hide","supported_in_api":true},
				{"slug":"gpt-7.0-next","visibility":"list","supported_in_api":true}
			]}`)
		case "/backend-api/codex/responses":
			respCalls++
			var payload map[string]any
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &payload)
			if payload["model"] == DefaultProbeModel {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"detail":"The model is not supported when using Codex with a ChatGPT account.","error":{"code":"model_not_found"}}`)
				return
			}
			if payload["model"] != "gpt-7.0-next" {
				t.Errorf("expected discovered model gpt-7.0-next, got %v", payload["model"])
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"type\":\"response.created\"}\n\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := NewClient()
	defer c.CloseIdleConnections()
	c.ChatGPTBaseURL = srv.URL

	if err := c.ProbeCodexResponses(t.Context(), "at-probe", "cg-1", ""); err != nil {
		t.Fatalf("auto-discovered model probe should succeed: %v", err)
	}
	if modelsCalls != 1 || respCalls != 2 {
		t.Fatalf("expected 1 models call and 2 responses calls, got models=%d resp=%d", modelsCalls, respCalls)
	}
	// Second probe should reuse the cached discovered model directly.
	if err := c.ProbeCodexResponses(t.Context(), "at-probe", "cg-1", ""); err != nil {
		t.Fatalf("cached model probe should succeed: %v", err)
	}
	if modelsCalls != 1 || respCalls != 3 {
		t.Fatalf("expected cached model reuse (models=1, resp=3), got models=%d resp=%d", modelsCalls, respCalls)
	}
}
