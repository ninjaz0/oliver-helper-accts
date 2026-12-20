package report

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDiagnosticBoundaries(t *testing.T) {
	r := Request{Payload: Payload{Diagnostics: map[string]any{
		"grant":    map[string]any{"label": "cloud@example.com"},
		"personal": map[string]any{"label": "SECRET", "email": "alice@example.org", "auth.json": "SECRET", "deviceToken": "SECRET", "private_key": "SECRET"},
		"paths":    []any{`C:\Users\alice\.codex`, "/home/alice/code", "/Users/alice/v", "/Users/John SECRET/v", `C:\\Users\\alice SECRET\\.codex`},
	}, UIErrors: []UIError{{Source: "https://a/?code=SECRET", Message: "accts_d_SECRET"}},
		Crash: &Crash{Stack: "-----BEGIN PRIVATE KEY-----\nSECRET\n-----END PRIVATE KEY-----"}}}
	r.Sanitize()
	b, _ := json.Marshal(r)
	r.Sanitize()
	again, _ := json.Marshal(r)
	s := string(b)
	if s != string(again) || strings.Contains(s, "SECRET") || strings.Contains(s, "alice") || !strings.Contains(s, "a***@example.org") || !strings.Contains(s, "cloud@example.com") {
		t.Fatal(s, string(again))
	}
}

func TestHomePathKeepsError(t *testing.T) {
	if got := Diagnostic("/home/John Doe is not writable"); got != "~ is not writable" {
		t.Fatal(got)
	}
	if got := Diagnostic("/Users/John Doe/.codex is not readable"); got != "~/.codex is not readable" {
		t.Fatal(got)
	}
}
