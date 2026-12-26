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
	validID = regexp.MustCompile(`^[A-Za-z0-9_-]{6,64}$`)
	login   = regexp.MustCompile(`\b(?:(?:log[ -]?in|sign[ -]?in|signing in|logging in|authentication)(?: to| for| in| into| verification in)? chatgpt|chatgpt (?:log[ -]?in|sign[ -]?in|authentication))\b`)
	codex   = regexp.MustCompile(`\bcodex\b`)
	// Only the title is short enough to treat a single word as the subject.
	// Updates often mention a cloud provider during an unrelated incident.
	otherTitle   = regexp.MustCompile(`\b(?:reviews?|cloud)\b`)
	otherSubject = regexp.MustCompile(`\b(?:codex (?:cloud|reviews?)|(?:code|pull request|pr) reviews?|reviews? (?:in|on) codex|cloud tasks?|tasks? in (?:the )?cloud)\b`)
	clientNames  = map[string]*regexp.Regexp{
		"web":     regexp.MustCompile(`\bcodex (?:on (?:the )?)?web\b|\bweb (?:version of )?codex\b`),
		"desktop": regexp.MustCompile(`\bcodex (?:in chatgpt )?desktop\b|\bcodex (?:mac )?app\b`),
		"cli":     regexp.MustCompile(`\b(?:codex cli|codex command.line)\b`),
		"api":     regexp.MustCompile(`\bcodex api\b`),
		"vscode":  regexp.MustCompile(`\b(?:vs ?code|codex ide extension)\b`),
	}
	excluded = regexp.MustCompile(`\b(?:maintenance|unaffected|not (?:affected|impacted|experiencing|affect|impact|related)|no (?:impact|issues)|no longer|fully recovered|operating normally|resolved|except|excluding)\b`)
	// A generic Codex mention beside a different product's outage is not
	// evidence of a complete outage. Only a direct assertion qualifies.
	down    = regexp.MustCompile(`^(?:(?:codex(?: cli| api| web| on (?:the )?web| desktop| in chatgpt desktop| (?:mac )?app| (?:vs code|ide) extension)?|chatgpt (?:login|sign-in)) (?:is |is currently )?(?:unavailable|down)|(?:cannot|unable to) (?:log in|sign in) to chatgpt)[.!]?$`)
	partial = regexp.MustCompile(`\b(?:some|intermittent|partial|subset|may|might|not|region|certain|limited)\b`)
	slow    = regexp.MustCompile(`\b(?:slow|slower|latency|delays?|delayed)\b`)
)

// Titles must name the product. The latest update can narrow the client
// list, but cannot introduce a product that the title did not mention.
func matchKeys(title, text string, affected map[string]component) (keys []string, named bool) {
	if excluded.MatchString(text) {
		return nil, false
	}
	if login.MatchString(title) && !codex.MatchString(text) {
		if _, ok := affected["chatgpt_login"]; ok {
			return []string{"chatgpt_login"}, true
		}
		return nil, false
	}
	if !codex.MatchString(title) || login.MatchString(text) || otherTitle.MatchString(title) || otherSubject.MatchString(text) {
		return nil, false
	}
	for k, re := range clientNames {
		if !re.MatchString(text) {
			continue
		}
		if _, ok := affected[k]; named || !ok {
			return nil, false
		}
		keys, named = []string{k}, true
	}
	if !named {
		for k := range affected {
			if k != "chatgpt_login" {
				keys = append(keys, k)
			}
		}
		slices.Sort(keys)
	}
	return keys, named
}

type candidate struct {
	event       event
	title, text string
	keys        []string
	named       bool
}

func (c candidate) incident(affected map[string]component, until time.Time) Incident {
	e := c.event
	scope, label := "codex", "Codex"
	if len(c.keys) == 1 {
		label = known[affected[c.keys[0]].ID].label
		if c.keys[0] == "chatgpt_login" {
			scope = c.keys[0]
		}
	}
	if last := label[len(label)-1]; last >= 'A' && last <= 'Z' || last >= 'a' && last <= 'z' {
		label += " "
	}
	prefix := "OpenAI 官方故障，" + label
	level, description := "degraded", "部分请求可能失败"
	// A mixed group must never turn a partial failure into a complete outage.
	allDown := !slices.ContainsFunc(c.keys, func(k string) bool { return affected[k].Status != "major_outage" })
	switch {
	case e.Status == "monitoring":
		description = "正在恢复"
	case allDown && down.MatchString(c.title) && !partial.MatchString(c.text):
		level, description = "outage", "暂时用不了"
	case slow.MatchString(c.text):
		description = "可能变慢"
	case scope == "chatgpt_login":
		description = "可能失败"
	}
	line := prefix + description
	compact := line
	if description == "部分请求可能失败" {
		compact = prefix + "可能出错"
	}
	if level == "outage" {
		line += "，请稍后再试"
	}
	if deadline := e.Updated.Add(maxAge); deadline.Before(until) {
		until = deadline
	}
	return Incident{ID: e.ID, Scope: scope, Components: c.keys, Level: level, Source: "official", Text: line, Compact: compact, Updated: e.Updated, Expires: until}
}

func (r *Result) match(affected map[string]component, events []event) error {
	seen := map[string]bool{}
	matches := map[string]int{}
	namedMatches := map[string]int{}
	var candidates []candidate
	noMatch := ambiguous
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
		// A reopened event can still carry its previous resolution time.
		if e.Resolved != nil {
			continue
		}
		if len(e.Updates) == 0 || e.Updated.After(r.Checked.Add(30*time.Second)) {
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
		text := title + "\n" + strings.ToLower(latest.Body)
		keys, named := matchKeys(title, text, affected)
		if len(keys) == 0 {
			continue
		}
		for _, k := range keys {
			matches[k]++
		}
		if !e.Updated.Add(maxAge).After(r.Checked) {
			noMatch = stale
			continue
		}
		if named {
			namedMatches[keys[0]]++
		}
		candidates = append(candidates, candidate{e, title, text, keys, named})
	}
	// A single fresh, explicit report wins for its client. A broad report
	// can still cover other clients, but is never evidence to break a tie.
	for _, c := range candidates {
		c.keys = slices.DeleteFunc(c.keys, func(k string) bool {
			if n := namedMatches[k]; n > 0 {
				return !c.named || n > 1
			}
			return matches[k] > 1
		})
		if len(c.keys) > 0 {
			r.Incidents = append(r.Incidents, c.incident(affected, r.Until))
		}
	}
	// Only a fully validated feed can retire a manual hide. A healthy
	// summary or a missing incident alone is not proof of resolution.
	r.Resolved = resolved
	if len(r.Incidents) == 0 {
		return noMatch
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
