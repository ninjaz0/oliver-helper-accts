package openaistatus

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"time"
)

type component struct{ ID, Name, Status string }
type target struct{ name, key, label string }

// The summary is flat. In particular APIs and ChatGPT both have a Login.
var known = map[string]target{
	"01JMXBNJXG1S2D9V65P1ZZTD94": {"Login", "chatgpt_login", "ChatGPT 登录"},
	"01KMKFAMWKQ81YWSE1Z18R6VHR": {"Codex in ChatGPT Desktop", "desktop", "桌面版 Codex"},
	"01JVCV8YSWZFRSM1G5CVP253SK": {"Codex on Web", "web", "网页版 Codex"},
	"01KMP3KP5MGE23B80K1EK4S8PV": {"Codex API", "api", "Codex API"},
	"01KMKFAMWKNQ84Z1766MV08ZDE": {"CLI", "cli", "Codex 命令行"},
	"01KMP3KP5M8X0EBTVW6KN327EE": {"VS Code extension", "vscode", "Codex 编辑器扩展"},
}

func targets(rows []component) (map[string]component, error) {
	seen := map[string]bool{}
	affected := map[string]component{}
	for _, c := range rows {
		if c.ID == "" || c.Name == "" || seen[c.ID] {
			return nil, invalid
		}
		seen[c.ID] = true
		t, ok := known[c.ID]
		if !ok {
			continue
		}
		if c.Name != t.name {
			return nil, invalid
		}
		switch c.Status {
		case "operational", "under_maintenance":
		case "degraded_performance", "partial_outage", "major_outage":
			affected[t.key] = c
		default:
			return nil, invalid
		}
	}
	for id := range known {
		if !seen[id] {
			return nil, invalid
		}
	}
	return affected, nil
}

type event struct {
	ID, Name, Status string
	Updated          time.Time  `json:"updated_at"`
	Resolved         *time.Time `json:"resolved_at"`
	Updates          []struct {
		Body, Status string
		At           time.Time `json:"created_at"`
	} `json:"incident_updates"`
}

type Incident struct {
	ID         string    `json:"id"`
	Scope      string    `json:"scope"`
	Components []string  `json:"components"`
	Level      string    `json:"level"`
	Source     string    `json:"source"`
	Text       string    `json:"text"`
	Compact    string    `json:"compactText"`
	Updated    time.Time `json:"updatedAt"`
	Expires    time.Time `json:"expiresAt"`
}

var (
	validID     = regexp.MustCompile(`^[A-Za-z0-9_-]{6,64}$`)
	login       = regexp.MustCompile(`\b(?:(?:log[ -]?in|sign[ -]?in|signing in|logging in|authentication)(?: to| for| in| into| verification in)? chatgpt|chatgpt (?:log[ -]?in|sign[ -]?in|authentication))\b`)
	codex       = regexp.MustCompile(`\bcodex\b`)
	clientNames = map[string]*regexp.Regexp{
		"web":     regexp.MustCompile(`\bcodex (?:on )?web\b|\bweb (?:version of )?codex\b`),
		"desktop": regexp.MustCompile(`\bcodex (?:in chatgpt )?desktop\b|\bcodex app\b`),
		"cli":     regexp.MustCompile(`\b(?:codex cli|codex command.line)\b`),
		"api":     regexp.MustCompile(`\bcodex api\b`),
		"vscode":  regexp.MustCompile(`\bvs ?code\b`),
	}
	excluded = regexp.MustCompile(`\b(?:maintenance|unaffected|not (?:affected|impacted|experiencing|affect|impact|related)|no (?:impact|issues)|no longer|fully recovered|operating normally|resolved|except|excluding)\b`)
	// A generic Codex mention beside a different product's outage is not
	// evidence of a complete outage. Only a direct assertion qualifies.
	down    = regexp.MustCompile(`^(?:(?:codex(?: cli| api| web| on web| desktop| in chatgpt desktop| app| vs code extension)?|chatgpt (?:login|sign-in)) (?:is |is currently )?(?:unavailable|down)|(?:cannot|unable to) (?:log in|sign in) to chatgpt)[.!]?$`)
	partial = regexp.MustCompile(`\b(?:some|intermittent|partial|subset|may|might|not|region|certain|limited)\b`)
	slow    = regexp.MustCompile(`\b(?:slow|slower|latency|delays?|delayed)\b`)
)

// An incident page does not identify components by ID. Never infer a product
// from overall impact, or assign a generic Codex event to multiple clients.
func matchKey(text string, affected map[string]component) string {
	if login.MatchString(text) {
		if codex.MatchString(text) {
			return ""
		}
		return "chatgpt_login"
	}
	if !codex.MatchString(text) {
		return ""
	}
	var key string
	for k, re := range clientNames {
		if re.MatchString(text) {
			if key != "" {
				return ""
			}
			key = k
		}
	}
	if key != "" {
		return key
	}
	if strings.Contains(text, "codex cloud") || strings.Contains(text, "codex reviews") {
		return ""
	}
	for k := range affected {
		if k == "chatgpt_login" {
			continue
		}
		if key != "" {
			return ""
		}
		key = k
	}
	return key
}

func (r *Result) match(affected map[string]component, events []event) error {
	seen := map[string]bool{}
	matched := map[string]bool{}
	var resolved []string
	for _, e := range events {
		if !validID.MatchString(e.ID) || seen[e.ID] || e.Name == "" || e.Updated.IsZero() {
			return invalid
		}
		seen[e.ID] = true
		switch e.Status {
		case "resolved", "postmortem":
			resolved = append(resolved, e.ID)
			continue
		case "scheduled", "in_progress", "verifying", "completed":
			continue
		case "investigating", "identified", "monitoring":
		default:
			return invalid
		}
		if e.Resolved != nil || len(e.Updates) == 0 || e.Updated.After(r.Checked.Add(30*time.Second)) {
			return invalid
		}
		latest := e.Updates[0]
		for _, u := range e.Updates {
			if u.At.After(latest.At) {
				latest = u
			}
		}
		if latest.Status != e.Status || latest.At.IsZero() || latest.At.After(e.Updated.Add(time.Second)) || strings.TrimSpace(latest.Body) == "" {
			return invalid
		}
		title := strings.ToLower(e.Name)
		text := title + " " + strings.ToLower(latest.Body)
		if excluded.MatchString(text) {
			continue
		}
		key := matchKey(text, affected)
		c, ok := affected[key]
		if !ok {
			continue
		}
		if matched[key] {
			return ambiguous
		}
		matched[key] = true
		until := e.Updated.Add(maxAge)
		if !until.After(r.Checked) {
			return stale
		}
		if r.Until.Before(until) {
			until = r.Until
		}
		scope := "codex"
		if key == "chatgpt_login" {
			scope = key
		}
		label := known[c.ID].label
		level, description := "degraded", "部分请求可能失败"
		if key == "chatgpt_login" {
			description = "可能失败"
		}
		if e.Status == "monitoring" {
			description = "正在恢复"
		}
		if e.Status != "monitoring" && slow.MatchString(text) {
			description = "可能变慢"
		}
		// Only a narrowly scoped, explicit title can justify a full outage.
		if c.Status == "major_outage" && e.Status != "monitoring" && down.MatchString(title) && !partial.MatchString(text) && matchKey(title, affected) == key {
			level, description = "outage", "暂时用不了"
		}
		line := "OpenAI 官方故障，" + label + description
		compact := line
		if description == "部分请求可能失败" {
			compact = "OpenAI 官方故障，" + label + " 可能出错"
		}
		if level == "outage" {
			line += "，请稍后再试"
		}
		r.Incidents = append(r.Incidents, Incident{ID: e.ID, Scope: scope, Components: []string{key}, Source: "official", Level: level, Text: line, Compact: compact, Updated: e.Updated, Expires: until})
	}
	// Only a fully validated feed can retire a manual hide. A healthy
	// summary or a missing incident alone is not proof of resolution.
	r.Resolved = resolved
	if len(r.Incidents) == 0 {
		return ambiguous
	}
	slices.SortFunc(r.Incidents, func(a, b Incident) int {
		if a.Level != b.Level {
			if a.Level == "outage" {
				return -1
			}
			return 1
		}
		return cmp.Or(b.Updated.Compare(a.Updated), cmp.Compare(a.ID, b.ID))
	})
	return nil
}
