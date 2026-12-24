package cleanip

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// What the service answered about 8.8.8.8 on 2026-12-24.
const sample = `{"ip":"8.8.8.8","cleanip_score":73,"grade":"B","ip_type":"IDC","native_or_broadcast":"dns",
"risk":{"vpn":false,"proxy":false,"residential_proxy":false,"tor":false,"relay":false,"hosting":true,"abuser":false,"mobile":false,"anycast":true,"bogon":false,"abuse_reports":279,"level":"Neutral"},
"scenario_scores":{"advertising":56,"ai_subscription":67,"youtube":72},"scenario_limited_by":{"advertising":"type","ai_subscription":"type","youtube":"clean"},
"location":{"country_code":"US","country":"美国","country_en":"United States","region":"加利福尼亚州","region_en":"California","city":"山景城","city_en":"Mountain View","timezone":"America/Los_Angeles"},
"network":{"asn":15169,"as_name":"Google LLC","organization":"Google LLC","isp":"Google LLC","company":"Google LLC","prefix":"8.8.8.0/24","rir":"ARIN","hostname":"dns.google"},
"data_as_of":"2026-12-16T17:14:16Z","report_url":"https://cleanip.io/8.8.8.8"}`

var google = netip.MustParseAddr("8.8.8.8")

func TestParse(t *testing.T) {
	l, err := Parse([]byte(sample), google)
	if err != nil || *l.Score != 73 || l.Grade != "B" || l.Type != "IDC" || l.Nature != "dns" || *l.AI != 67 || l.ISO != "US" || l.City != "山景城" ||
		!*l.Flags.Hosting || *l.Flags.VPN || !*l.Flags.Anycast || *l.Reports != 279 || l.Level != "Neutral" || *l.ASN != 15169 || l.Operator != "Google LLC" ||
		!l.DataAt.Equal(time.Date(2026, 12, 16, 17, 14, 16, 0, time.UTC)) {
		t.Fatalf("%+v %v", l, err)
	}
	var before, after any
	if json.Unmarshal([]byte(sample), &before) != nil || json.Unmarshal(l.Raw, &after) != nil || fmt.Sprint(before) != fmt.Sprint(after) {
		t.Fatal("the answer was not kept as it came")
	}
}

// The service may leave parts out or change them. That costs these parts only,
// and what is missing never looks like "no" or 0.
func TestParseToleratesChanges(t *testing.T) {
	l, err := Parse([]byte(`{"ip":"8.8.8.8","cleanip_score":"73","grade":5,"ip_type":"satellite","risk":{"vpn":"maybe","tor":null},"scenario_scores":[],"location":{"country_code":"USA"},"network":null,"data_as_of":"yesterday","new":{"x":1}}`), google)
	if err != nil || l.Score != nil || l.Grade != "" || l.Type != "satellite" || l.AI != nil || l.Flags.VPN != nil || l.Flags.Tor != nil || l.Flags.Hosting != nil || l.ISO != "" ||
		l.Reports != nil || l.ASN != nil || !l.DataAt.IsZero() || !strings.Contains(string(l.Raw), `"new":{"x":1}`) {
		t.Fatalf("%+v %v", l, err)
	}
	for raw, want := range map[string]*int{"73.9": ptr(73), "-1": nil, "101": nil, "null": nil, "0": ptr(0), "100": ptr(100), "1e999": nil} {
		l, _ := Parse([]byte(`{"ip":"8.8.8.8","cleanip_score":`+raw+`}`), google)
		if (l.Score == nil) != (want == nil) || want != nil && *l.Score != *want {
			t.Errorf("score %s: %v", raw, l.Score)
		}
	}
	for _, raw := range []string{"", "null", "[]", `{}`, `{"ip":"1.1.1.1","cleanip_score":1}`, `{"cleanip_score":1}`, `{"ip":`} {
		if _, err := Parse([]byte(raw), google); !errors.Is(err, ErrAnswer) {
			t.Errorf("accepted %q", raw)
		}
	}
}

func ptr(v int) *int { return &v }

func keyFile(t *testing.T, text string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(p, []byte(text), mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func serve(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	c := New(keyFile(t, "cip_test\n", 0o600))
	c.URL = ts.URL
	return c
}

func result(structured, text string, isError bool) string {
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"isError": isError, "content": []any{map[string]string{"type": "text", "text": text}}}})
	if structured != "" {
		raw = []byte(strings.Replace(string(raw), `"isError"`, `"structuredContent":`+structured+`,"isError"`, 1))
	}
	return string(raw)
}

func TestCheckSendsOnlyTheAddress(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if string(raw) != `{"id":1,"jsonrpc":"2.0","method":"tools/call","params":{"arguments":{"ip":"8.8.8.8"},"name":"check_ip"}}` {
			t.Errorf("sent %s", raw)
		}
		if r.Header.Get("Authorization") != "Bearer cip_test" || r.Header.Get("Cookie") != "" || r.URL.RawQuery != "" {
			t.Error("wrong credentials")
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, result(sample, "other", false))
	})
	if l, err := c.Check(t.Context(), google); err != nil || *l.Score != 73 {
		t.Fatal(l, err)
	}
}

// The service did not ask for a session when this was written. It may.
func TestCheckWithSessionAndStream(t *testing.T) {
	var calls []string
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		var q struct{ Method string }
		_ = json.NewDecoder(r.Body).Decode(&q)
		calls = append(calls, q.Method)
		switch {
		case q.Method == "initialize":
			w.Header().Set("Mcp-Session-Id", "s1")
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{}}`)
		case r.Header.Get("Mcp-Session-Id") != "s1":
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"Server not initialized"}}`)
		case strings.HasPrefix(q.Method, "notifications/"):
			w.WriteHeader(http.StatusAccepted)
		default:
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\nevent: message\ndata: %s\n\n", result("", strings.ReplaceAll(sample, "\n", ""), false))
		}
	})
	if l, err := c.Check(t.Context(), google); err != nil || *l.Score != 73 {
		t.Fatal(l, err)
	}
	if l, err := c.Check(t.Context(), google); err != nil || *l.Score != 73 {
		t.Fatal(l, err)
	}
	if got := strings.Join(calls, " "); got != "tools/call initialize notifications/initialized tools/call tools/call" {
		t.Fatal(got)
	}
}

func TestCheckRefusals(t *testing.T) {
	var later *RetryError
	for name, tc := range map[string]struct {
		status int
		header string
		body   string
		ok     func(error) bool
	}{
		"key":             {401, "", "", func(err error) bool { return errors.Is(err, ErrKey) }},
		"payment":         {402, "", "", func(err error) bool { return errors.Is(err, ErrQuota) }},
		"too often":       {429, "120", "", func(err error) bool { return errors.As(err, &later) && later.After == 2*time.Minute }},
		"too often, soon": {429, "0", "", func(err error) bool { return errors.As(err, &later) && later.After == 10*time.Second }},
		"quota in result": {200, "", result("", "本期额度已用完", true), func(err error) bool { return errors.Is(err, ErrQuota) }},
		"quota in error":  {200, "", `{"error":{"code":-1,"message":"API quota exceeded"}}`, func(err error) bool { return errors.Is(err, ErrQuota) }},
		"tool error":      {200, "", result("", "boom", true), func(err error) bool { return errors.Is(err, ErrAnswer) }},
		"another address": {200, "", result(strings.ReplaceAll(sample, "8.8.8.8", "8.8.4.4"), "", false), func(err error) bool { return errors.Is(err, ErrAnswer) }},
		"no JSON":         {200, "", "<html>", func(err error) bool { return errors.Is(err, ErrAnswer) }},
		"broken server":   {502, "", "<html>", func(err error) bool { return err != nil && strings.Contains(err.Error(), "502") }},
		"moved":           {302, "", "", func(err error) bool { return err != nil }},
		"endless":         {200, "", strings.Repeat(" ", bodyLimit+1), func(err error) bool { return errors.Is(err, ErrAnswer) }},
	} {
		c := serve(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "https://example.com/")
			if tc.header != "" {
				w.Header().Set("Retry-After", tc.header)
			}
			w.WriteHeader(tc.status)
			fmt.Fprint(w, tc.body)
		})
		if _, err := c.Check(t.Context(), google); !tc.ok(err) || strings.Contains(err.Error(), "cip_") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestKeyFile(t *testing.T) {
	if New(filepath.Join(t.TempDir(), "missing")).Ready() || New(keyFile(t, "", 0o600)).Ready() || New(keyFile(t, "two words", 0o600)).Ready() ||
		New(t.TempDir()).Ready() {
		t.Fatal("accepted an unusable key file")
	}
	if runtime.GOOS != "windows" && (New(keyFile(t, "cip_x", 0o640)).Ready() || New(keyFile(t, "cip_x", 0o604)).Ready()) {
		t.Fatal("accepted a key that others can read")
	}
	// It may be put there while the server runs.
	p := filepath.Join(t.TempDir(), "key")
	c := New(p)
	if c.Ready() {
		t.Fatal("ready without a file")
	}
	if err := os.WriteFile(p, []byte("cip_x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !c.Ready() {
		t.Fatal("did not notice the key")
	}
}

func TestCheckRejectsEchoedKey(t *testing.T) {
	for _, echo := range []string{"cip_test", `cip\u005ftest`} {
		c := serve(t, func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, result(`{"ip":"8.8.8.8","grade":"`+echo+`"}`, "", false))
		})
		if l, err := c.Check(t.Context(), google); !errors.Is(err, ErrAnswer) || len(l.Raw) != 0 || l.Grade != "" {
			t.Fatal("the response could expose the key")
		}
	}
}
