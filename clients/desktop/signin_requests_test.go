package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// The sign-in window takes no requests, and the windows of the app still do.
func TestSigninWindowTakesNoRequests(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("served")) })
	for _, method := range []string{"GET", "HEAD", "POST", "PUT", "OPTIONS"} {
		for _, path := range []string{"/", "/index.html", "/wails/runtime", "/wails/runtime.js", "/wails/transport.js", "/wails/stream/poll", "/wails/eventpayload/x"} {
			ask := func(h http.Handler) *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				h.ServeHTTP(w, httptest.NewRequest(method, "http://wails.localhost"+path, strings.NewReader("{}")))
				return w
			}
			if w := ask(refuseRequests(inner)); w.Code != http.StatusForbidden || w.Body.Len() != 0 {
				t.Fatal(method, path, w.Code, w.Body)
			}
			if w := ask(securityHeaders(inner)); w.Code != http.StatusOK || w.Body.String() != "served" {
				t.Fatal(method, path, w.Code, w.Body)
			}
		}
	}
	// Each program has its own. These files are not part of every build.
	for file, want := range map[string]string{"signin_windows.go": "refuseRequests", "app.go": "securityHeaders"} {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		_, after, _ := strings.Cut(string(raw), "application.AssetOptions{")
		options, _, _ := strings.Cut(after, "}")
		if _, after, ok := strings.Cut(options, "Middleware:"); !ok || strings.Trim(strings.SplitN(strings.TrimSpace(after), ",", 2)[0], " \n\t") != want {
			t.Fatalf("%s: %s", file, options)
		}
	}
}
