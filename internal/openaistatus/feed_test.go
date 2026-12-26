package openaistatus

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func summaryFor(state map[string]string) any {
	rows := []component{{"01JSM5RTJWHRWDTS6Q604VEW3B", "Login", "major_outage"}}
	for id, t := range known {
		value := state[t.key]
		if value == "" {
			value = "operational"
		}
		rows = append(rows, component{id, t.name, value})
	}
	return map[string]any{"page": map[string]string{"id": pageID}, "status": map[string]string{"indicator": "major"}, "components": rows}
}
func eventFor(at time.Time, id, name, state string) map[string]any {
	return map[string]any{"name": name, "id": id, "updated_at": at, "status": state,
		"incident_updates": []any{map[string]any{"created_at": at, "status": state, "body": "We are investigating the issue."}}}
}

func TestFeed(t *testing.T) {
	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	cli := eventFor(now, "event1", "Codex CLI is unavailable", "investigating")
	login := eventFor(now, "event2", "Delayed sign-in verification in ChatGPT", "identified")
	for _, tt := range []struct {
		name    string
		states  map[string]string
		events  []any
		want    string
		problem error
	}{
		{"API login alone", nil, nil, "", nil},
		{"maintenance", map[string]string{"cli": "under_maintenance"}, nil, "", nil},
		{"major", map[string]string{"cli": "major_outage"}, []any{cli}, "cli/outage", nil},
		{"partial", map[string]string{"cli": "partial_outage"}, []any{cli}, "cli/degraded", nil},
		{"slow login", map[string]string{"chatgpt_login": "degraded_performance"}, []any{login}, "chatgpt_login/degraded", nil},
		{"multiple", map[string]string{"chatgpt_login": "degraded_performance", "cli": "major_outage"}, []any{login, cli}, "cli/outage", nil},
		{"monitor", map[string]string{"web": "major_outage"}, []any{eventFor(now, "event3", "Codex on web unavailable", "monitoring")}, "web/degraded", nil},
		{"some", map[string]string{"cli": "major_outage"}, []any{eventFor(now, "event4", "Codex CLI unavailable for some users", "identified")}, "cli/degraded", nil},
		{"related but wrong client", map[string]string{"web": "partial_outage"}, []any{cli}, "", ambiguous},
		{"excluded", map[string]string{"cli": "major_outage"}, []any{eventFor(now, "event5", "API errors do not affect Codex", "investigating")}, "", ambiguous},
		{"other surface", map[string]string{"cli": "major_outage"}, []any{eventFor(now, "event6", "Codex Cloud tasks unavailable", "investigating")}, "", ambiguous},
		{"wrong product down", map[string]string{"cli": "major_outage"}, []any{eventFor(now, "event7", "API unavailable while investigating Codex CLI errors", "identified")}, "cli/degraded", nil},
		{"component mismatch", map[string]string{"chatgpt_login": "partial_outage"}, []any{eventFor(now, "event3", "API login failures", "identified")}, "", ambiguous},
		{"ambiguous", map[string]string{"cli": "partial_outage", "web": "partial_outage"}, []any{eventFor(now, "event3", "Codex issues", "identified")}, "", ambiguous},
		{"resolved", map[string]string{"cli": "partial_outage"}, []any{eventFor(now, "event1", "Codex CLI unavailable", "resolved")}, "", ambiguous},
		{"old", map[string]string{"cli": "partial_outage"}, []any{eventFor(now.Add(-2*time.Hour), "event2", "Codex CLI unavailable", "identified")}, "", stale},
		{"unknown enum", map[string]string{"desktop": "bad"}, nil, "", invalid},
		{"unknown incident", map[string]string{"cli": "partial_outage"}, []any{eventFor(now, "event1", "Codex CLI unavailable", "bad")}, "", invalid},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := Client()
			calls := 0
			client.Transport = transport(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Method != "GET" || r.Body != nil || len(r.Header) != 2 || r.Header.Get("Accept") != "application/json" || r.Header.Get("Cache-Control") != "no-cache" {
					t.Fatal(r.Header)
				}
				var value any
				switch r.URL.String() {
				case base + "summary.json":
					value = summaryFor(tt.states)
				case base + "incidents.json":
					value = map[string]any{"page": map[string]string{"id": pageID}, "incidents": tt.events}
				default:
					t.Fatal(r.URL)
				}
				b, _ := json.Marshal(value)
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}, "Date": {now.Format(http.TimeFormat)}, "Age": {"60"}}, Body: io.NopCloser(strings.NewReader(string(b)))}, nil
			})
			got, err := Fetch(t.Context(), client, now)
			if err != tt.problem || len(got.Incidents) > 0 != (tt.want != "") || calls != map[bool]int{true: 1, false: 2}[tt.events == nil] {
				t.Fatalf("%+v err %v calls %d", got, err, calls)
			}
			if tt.want != "" {
				first := got.Incidents[0]
				if first.Components[0]+"/"+first.Level != tt.want || !first.Expires.Equal(now.Add(2*time.Minute)) || strings.Contains(first.Text, "investigating") {
					t.Fatal(first)
				}
			}
		})
	}
}

func TestInvalidResponses(t *testing.T) {
	now := time.Now().UTC()
	for _, tt := range []struct {
		code            int
		age, date, body string
		want            error
	}{
		{200, "180", "now", "{}", stale}, {200, "0", "old", "{}", stale}, {200, "x", "now", "{}", invalid}, {200, "", "now", "{", invalid}, {200, "", "now", "{}", invalid}, {200, "", "now", strings.Repeat(" ", 2<<20+1), invalid},
		{302, "", "now", "", unavailable}, {429, "", "now", "", unavailable}, {503, "", "now", "", unavailable},
	} {
		c := Client()
		calls := 0
		c.Transport = transport(func(r *http.Request) (*http.Response, error) {
			calls++
			d := now
			if tt.date == "old" {
				d = d.Add(-3 * time.Minute)
			}
			return &http.Response{StatusCode: tt.code, Header: http.Header{"Content-Type": {"application/json"}, "Date": {d.Format(http.TimeFormat)}, "Age": {tt.age}, "Location": {"https://example.invalid/"}, "Retry-After": {"1800"}}, Body: io.NopCloser(strings.NewReader(tt.body))}, nil
		})
		out, err := Fetch(t.Context(), c, now)
		if calls != 1 || err != tt.want || len(out.Incidents) > 0 || tt.code == 429 && out.RetryDelay != 30*time.Minute {
			t.Fatal(tt.code, err, out)
		}
	}
	var result Result
	result.retryAfter(now.Format(http.TimeFormat))
	if !result.RetryAfter.Equal(now.Truncate(time.Second)) {
		t.Fatal("HTTP date")
	}
}

func TestCycleHasOneFiveSecondBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now().UTC()
		c := Client()
		c.Transport = transport(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "summary.json") {
				time.Sleep(4 * time.Second)
				raw, _ := json.Marshal(summaryFor(map[string]string{"web": "partial_outage"}))
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}, "Date": {start.Format(http.TimeFormat)}}, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
			}
			<-r.Context().Done()
			return nil, fmt.Errorf("timeout: %w", context.DeadlineExceeded)
		})
		if _, err := Fetch(t.Context(), c, start); err != unavailable || time.Since(start) != 5*time.Second {
			t.Fatal(err, time.Since(start))
		}
	})
}
