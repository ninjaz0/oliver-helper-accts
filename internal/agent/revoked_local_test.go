package agent

import (
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"strings"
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

// Something in between may write the headers its own way, or compress.
func TestRevocationThroughAProxy(t *testing.T) {
	for _, h := range [][2]string{{"application/json; charset=utf-8", "no-store"}, {"application/json;charset=UTF-8", "private, no-store"}, {"application/json", "no-store"}} {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", h[0])
			w.Header().Set("Cache-Control", h[1])
			if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
				t.Error("does not ask for compression any more")
			}
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(401)
			z := gzip.NewWriter(w)
			_, _ = z.Write([]byte(`{"error":"设备未登录或已被吊销"}` + "\n"))
			_ = z.Close()
		}))
		if !ReportsTo(t, ts.URL).deviceRevoked(t.Context(), "g") {
			t.Error("missed", h)
		}
		ts.Close()
	}
}

func TestRevokedCardFilesNeedACurrentVerdict(t *testing.T) {
	for _, verdict := range []string{"proxy", "changed", "confirmed"} {
		t.Run(verdict, func(t *testing.T) {
			c, _ := newTestCore(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if verdict == "changed" {
					c.mu.Lock()
					c.identityGen++
					c.connectionState = "disconnected"
					c.mu.Unlock()
				}
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				if verdict != "proxy" {
					_, _ = w.Write([]byte(`{"error":"设备未登录或已被吊销"}`))
				}
			}))
			defer srv.Close()
			configureLife(t, c, srv.URL)
			c.connectionState = "cert_expired"
			for _, device := range []string{"dev", "other"} {
				if err := c.cards.files.put(cardLogin{CardID: "exc_" + device, DeviceID: device, Version: 1}); err != nil {
					t.Fatal(err)
				}
			}
			c.cards.pass(t.Context())
			if _, ok := c.cards.files.get("exc_dev"); ok == (verdict == "confirmed") {
				t.Error("wrong cleanup decision")
			}
			if _, ok := c.cards.files.get("exc_other"); !ok {
				t.Error("removed another device's login")
			}
		})
	}
}
