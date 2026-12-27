package openaistatus

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func summaryFor(state map[string]string) map[string]any {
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
	reopened := eventFor(now, "event4", "Codex CLI unavailable", "identified")
	reopened["resolved_at"] = now.Add(-time.Minute)
	unrelated := eventFor(now, "event5", "Elevated errors in the API", "investigating")
	unrelated["incident_updates"].([]any)[0].(map[string]any)["body"] = "Investigating issues with Codex CLI."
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
		{"multiple clients", map[string]string{"cli": "partial_outage", "web": "partial_outage"}, []any{eventFor(now, "event3", "Elevated error rates across ChatGPT, Codex", "identified")}, "cli,web/degraded", nil},
		{"duplicate", map[string]string{"cli": "major_outage", "chatgpt_login": "partial_outage"}, []any{cli, login, eventFor(now, "event3", "Codex CLI unavailable", "identified")}, "chatgpt_login/degraded", nil},
		{"stale client", map[string]string{"web": "major_outage", "cli": "major_outage"}, []any{eventFor(now.Add(-3*time.Hour), "event3", "Codex web unavailable", "investigating"), cli}, "cli/outage", nil},
		{"reopened", map[string]string{"cli": "major_outage", "chatgpt_login": "partial_outage"}, []any{reopened, login}, "chatgpt_login/degraded", nil},
		{"body alone", map[string]string{"cli": "major_outage"}, []any{unrelated}, "", ambiguous},
		{"reviews", map[string]string{"web": "partial_outage", "cli": "major_outage"}, []any{eventFor(now, "event3", "Codex reviews failing", "investigating")}, "", ambiguous},
		{"cloud", map[string]string{"web": "partial_outage", "cli": "major_outage"}, []any{eventFor(now, "event3", "Codex Cloud degraded", "investigating")}, "", ambiguous},
		{"mixed", map[string]string{"cli": "major_outage", "web": "partial_outage", "chatgpt_login": "major_outage"}, []any{eventFor(now, "event3", "Codex unavailable", "identified")}, "cli,web/degraded", nil},
		{"all down", map[string]string{"cli": "major_outage", "web": "major_outage"}, []any{eventFor(now, "event3", "Codex unavailable", "identified")}, "cli,web/outage", nil},
		{"overlap", map[string]string{"cli": "major_outage", "web": "partial_outage"}, []any{cli, eventFor(now, "event3", "Codex errors", "identified")}, "cli/outage", nil},
		{"stale generic", map[string]string{"cli": "major_outage", "web": "partial_outage"}, []any{eventFor(now.Add(-3*time.Hour), "event3", "Elevated errors in Codex", "identified"), cli}, "cli/outage", nil},
		{"review and cli", map[string]string{"cli": "major_outage", "web": "partial_outage"}, []any{cli, eventFor(now, "event3", "Codex pull request reviews on GitHub", "identified")}, "cli/outage", nil},
		{"single client overlap", map[string]string{"cli": "major_outage"}, []any{eventFor(now, "event3", "Codex errors", "identified"), cli}, "cli/outage", nil},
		{"stale named", map[string]string{"cli": "major_outage"}, []any{cli, eventFor(now.Add(-3*time.Hour), "event3", "Codex CLI errors", "identified")}, "cli/outage", nil},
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
				if len(first.Components) > 1 && first.Text != "OpenAI 官方故障，Codex 部分请求可能失败" && first.Text != "OpenAI 官方故障，Codex 暂时用不了，请稍后再试" {
					t.Fatal(first)
				}
				if tt.name == "overlap" {
					if len(got.Incidents) != 2 || !slices.Equal(got.Incidents[1].Components, []string{"web"}) || got.Incidents[1].Level != "degraded" {
						t.Fatal(got.Incidents)
					}
				} else if tt.name != "multiple" && len(got.Incidents) != 1 {
					t.Fatal(got.Incidents)
				}
				if strings.Join(first.Components, ",")+"/"+first.Level != tt.want || !first.Expires.Equal(now.Add(2*time.Minute)) || strings.Contains(first.Text, "investigating") {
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
	result := Result{Checked: now}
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

// Browser tests use this same set of full and compact server messages.
func TestIncidentMessages(t *testing.T) {
	raw, err := os.ReadFile("testdata/messages.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct{ Key, Title, Level, Text, CompactText string }
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	covered := map[string]bool{}
	for _, tc := range cases {
		t.Run(tc.Title, func(t *testing.T) {
			var e event
			b, _ := json.Marshal(eventFor(now, "event1", tc.Title, "investigating"))
			if err := json.Unmarshal(b, &e); err != nil {
				t.Fatal(err)
			}
			rows := summaryFor(map[string]string{tc.Key: "major_outage"})["components"].([]component)
			affected, err := targets(rows)
			if err != nil {
				t.Fatal(err)
			}
			r := Result{Checked: now, Until: now.Add(freshness)}
			if err := r.match(affected, []event{e}); err != nil {
				t.Fatal(err)
			}
			got := r.Incidents[0]
			if !slices.Equal(got.Components, []string{tc.Key}) || got.Level != tc.Level || got.Text != tc.Text || got.Compact != tc.CompactText {
				t.Errorf("got %q / %q, want %q / %q", got.Text, got.Compact, tc.Text, tc.CompactText)
			}
			covered[tc.Key+"/"+tc.Level] = true
		})
	}
	if len(covered) != 2*len(known) {
		t.Fatal(covered)
	}
}

func TestRetryBound(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, v := range []string{"86401", "9223372036854775807", "99999999999999999999999", now.Add(48 * time.Hour).Format(http.TimeFormat)} {
		r := Result{Checked: now}
		r.retryAfter(v)
		if max(r.RetryDelay, r.RetryAfter.Sub(now)) != 24*time.Hour {
			t.Error(v, r)
		}
	}
}

func TestCodexEventScope(t *testing.T) {
	now := time.Now().UTC()
	states := map[string]string{"cli": "major_outage", "web": "major_outage", "desktop": "major_outage", "vscode": "major_outage"}
	affected, err := targets(summaryFor(states)["components"].([]component))
	if err != nil {
		t.Fatal(err)
	}
	check := func(title, body, want string) {
		t.Helper()
		data := eventFor(now, "event1", title, "investigating")
		if body != "" {
			data["incident_updates"].([]any)[0].(map[string]any)["body"] = body
		}
		raw, _ := json.Marshal(data)
		var e event
		if err := json.Unmarshal(raw, &e); err != nil {
			t.Fatal(err)
		}
		r := Result{Checked: now, Until: now.Add(freshness)}
		err := r.match(affected, []event{e})
		if want == "" {
			if err != ambiguous || len(r.Incidents) != 0 {
				t.Errorf("%q / %q should be skipped: %v %+v", title, body, err, r.Incidents)
			}
			return
		}
		if err != nil || len(r.Incidents) != 1 || !slices.Equal(r.Incidents[0].Components, []string{want}) || r.Incidents[0].Level != "outage" {
			t.Errorf("%q / %q: want %s outage, got %v %+v", title, body, want, err, r.Incidents)
		}
	}
	for _, title := range []string{
		"Codex pull request reviews on GitHub", "Codex code review", "Codex code reviews",
		"Codex review errors", "Code reviews in Codex", "Codex tasks in the cloud",
	} {
		check(title, "", "")
		check("Elevated errors in Codex", "We are investigating issues with "+title+".", "")
	}
	check("Codex CLI is unavailable", "A cloud provider is investigating.", "cli")
	check("Codex CLI is unavailable", "We are under review by our cloud provider.", "cli")
	check("Codex IDE extension is unavailable", "", "vscode")
	check("Codex on the web is unavailable", "", "web")
	check("Codex Mac app is unavailable", "", "desktop")
}
