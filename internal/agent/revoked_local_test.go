package agent

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRevocationNeedsSpecificAnswer(t *testing.T) {
	const answer = `{"error":"设备未登录或已被吊销"}`
	for _, tt := range []struct {
		name, body string
		status     int
	}{
		{"proxy", `{"error":"Unauthorized"}`, 401},
		{"expired", `{"error":"登录已过期"}`, 401},
		{"disabled", answer, 403},
		{"upgrade", answer, 426},
		{"server", answer, 503},
		{"extra", answer + "{}", 401},
		{"duplicate", `{"error":"expired","error":"设备未登录或已被吊销"}`, 401},
		{"wrong type", answer, 401},
		{"cacheable", answer, 401},
		{"incomplete", answer, 401},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tt.name != "wrong type" {
					w.Header().Set("Content-Type", "application/json; charset=utf-8")
				}
				if tt.name != "cacheable" {
					w.Header().Set("Cache-Control", "no-store")
				}
				if tt.name == "incomplete" {
					w.Header().Set("Content-Length", "512")
				}
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer ts.Close()
			c := ReportsTo(t, ts.URL)
			if c.deviceRevoked(t.Context(), "g") {
				t.Fatal("accepted an inconclusive reply")
			}
		})
	}
}
