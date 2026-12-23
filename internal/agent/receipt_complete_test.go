package agent

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestIncompleteIsolationReceiptStaysPending(t *testing.T) {
	for _, tail := range []string{"", "{}"} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if tail == "" {
				w.Header().Set("Content-Length", "512")
			}
			_, _ = w.Write([]byte(`{"grantId":"g","deviceId":"d","status":"lease_lost"}` + tail))
		}))
		got := receipt(t.Context(), s.Client(), s.URL+"/", PendingReturn{DeviceID: "d", GrantID: "g"})
		s.Close()
		if got != "unknown" {
			t.Error("trusted an incomplete or trailing reply")
		}
	}
}
