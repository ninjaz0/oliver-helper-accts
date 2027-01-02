package server

import (
	"net/http"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

func TestUsageAutoReviewAdminOnly(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	a := e.primary()
	g := e.shareGrant(t, addShareAccount(t, e.store, "a"), a.dev.ID)
	cfg := usageConfig(t, e, a)
	item := usageEvent(t, dedupKey(t, cfg), "auto", g.ID, time.Now().UnixMilli())
	item.Model = "codex-auto-review"
	postBatch(t, e, a, usage.UsageBatchRequest{KeyVersion: cfg.KeyVersion, Events: []usage.WireUsageEvent{item}}, http.StatusOK)
	customer := e.tenantSession(t, e.tenant)
	for _, sess := range []string{"admin-session", customer} {
		for _, endpoint := range []string{"summary", "report"} {
			r := e.web(t, sess, http.MethodGet, "/api/usage/"+endpoint+"?by=model", 200)
			if endpoint == "report" {
				r = r["summary"].(map[string]any)
			}
			if num(totals(t, r, "formal")["eventCount"]) != 0 {
				t.Fatal(r)
			}
			if sess == customer {
				if _, ok := r["autoReview"]; ok {
					t.Fatal(r)
				}
			} else if num(totals(t, r, "autoReview")["eventCount"]) != 1 {
				t.Fatal(r)
			}
		}
	}
}
