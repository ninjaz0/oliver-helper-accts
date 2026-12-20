// Package report defines the only data sent over the feedback endpoint.
package report

import (
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/ninjaz0/oliver-helper-accts/internal/redact"
)

// The client trims the encoded preview to exactly the limits the server enforces.
const (
	AnonymousLimit = 64 << 10
	DeviceLimit    = 2 << 20
)

type Request struct {
	ClientReportID string `json:"clientReportId"`
	Kind           string `json:"kind"`
	Category       string `json:"category"`
	Title          string `json:"title"`
	Description    string `json:"description"`
	Contact        string `json:"contact"`
	AppVersion     string `json:"appVersion"`
	OS             string `json:"os"`
	Arch           string `json:"arch"`
	Payload
}

type Payload struct {
	OccurredAt  string         `json:"occurredAt,omitempty"`
	Diagnostics map[string]any `json:"diagnostics,omitempty"`
	Logs        string         `json:"logs,omitempty"`
	Crash       *Crash         `json:"crash,omitempty"`
	UIErrors    []UIError      `json:"uiErrors,omitempty"`
}

type Crash struct {
	Process  string `json:"process"`
	ExitCode int    `json:"exitCode"`
	Stack    string `json:"stack"`
}

type UIError struct {
	At      string `json:"at"`
	Message string `json:"message"`
	Source  string `json:"source"`
	Stack   string `json:"stack"`
}

var requestID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,100}$`)

func (r *Request) Valid() bool {
	return requestID.MatchString(r.ClientReportID) && slices.Contains([]string{"manual", "error", "crash"}, r.Kind) && slices.Contains([]string{"connect", "switch", "login", "update", "crash", "other"}, r.Category)
}

func Limit(s string, n int) string {
	for i := range s {
		if n == 0 {
			return s[:i]
		}
		n--
	}
	return s
}

func Bytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

var private = regexp.MustCompile(`(?i)token|password|authorization|cookie|secret|private.?key|cert(?:ificate|pem)|auth\.json|stash\.json|api.?key|^(auth|stash|cert|pem|code|state|key|rt|at_token|private|credentials|accts_session)$`)

// Paths can be embedded in JSON with doubled slashes and spaces in a username.
var home = regexp.MustCompile(`(?i)(?:[A-Z]:)?[/\\]+(?:users|home)[/\\]+[^/\\\t\r\n"<>:|]+`)

// A bare home path may be followed by an OS error instead of a separator.
// Only restore known error suffixes so a multi-word username stays private.
var pathError = regexp.MustCompile(`(?i) (?:is (?:not (?:writable|readable|accessible|a directory)|read-only)|does not exist|permission denied)\.?$`)
var mail = regexp.MustCompile(`[\pL0-9_.+%-]+@[\pL0-9_.-]+`)

func Diagnostic(s string) string {
	s = home.ReplaceAllStringFunc(redact.Text(s), func(path string) string {
		return "~" + pathError.FindString(path)
	})
	return mail.ReplaceAllStringFunc(s, redact.Email)
}

func sanitize(v any, depth int, cloud bool) any {
	if depth > 20 {
		return nil
	}
	switch x := v.(type) {
	case string:
		if cloud {
			return redact.Text(x)
		}
		return Diagnostic(x)
	case []any:
		for i, y := range x {
			x[i] = sanitize(y, depth+1, cloud)
		}
	case map[string]any:
		out := map[string]any{}
		for k, y := range x {
			if private.MatchString(k) {
				continue
			}
			if !cloud && strings.EqualFold(k, "label") {
				out[k] = "***"
				continue
			}
			out[Diagnostic(k)] = sanitize(y, depth+1, depth == 0 && k == "grant" || cloud && (k == "label" || k == "email"))
		}
		return out
	}
	return v
}

func (r *Request) Sanitize() {
	r.Title = Limit(strings.SplitN(Diagnostic(r.Title), "\n", 2)[0], 240)
	r.Description = Limit(Diagnostic(r.Description), 4000)
	r.Contact = Limit(redact.Text(r.Contact), 200)
	r.AppVersion = Limit(Diagnostic(r.AppVersion), 80)
	r.OS = Limit(Diagnostic(r.OS), 32)
	r.Arch = Limit(Diagnostic(r.Arch), 32)
	r.OccurredAt = Limit(Diagnostic(r.OccurredAt), 64)
	if r.Diagnostics != nil {
		r.Diagnostics = sanitize(r.Diagnostics, 0, false).(map[string]any)
	}
	r.Logs = Bytes(Diagnostic(r.Logs), 512<<10)
	if c := r.Crash; c != nil {
		c.Process = Limit(Diagnostic(c.Process), 24)
		c.Stack = Bytes(Diagnostic(c.Stack), 512<<10)
	}
	if len(r.UIErrors) > 30 {
		r.UIErrors = r.UIErrors[len(r.UIErrors)-30:]
	}
	for i := range r.UIErrors {
		e := &r.UIErrors[i]
		e.At = Limit(Diagnostic(e.At), 64)
		e.Message = Limit(Diagnostic(e.Message), 1000)
		e.Source = Limit(Diagnostic(e.Source), 512)
		e.Stack = Bytes(Diagnostic(e.Stack), 8192)
	}
}
