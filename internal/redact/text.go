package redact

import (
	"regexp"
	"strings"
)

var (
	proxyUserinfo = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^/?#\s]*@`)
	bearerToken   = regexp.MustCompile(`(?i)\bbearer\s+["']?[^\s"'&,;]+`)
	jwtToken      = regexp.MustCompile(`eyJ[A-Za-z0-9_-]*={0,2}\.[A-Za-z0-9_-]+={0,2}\.[A-Za-z0-9_-]*={0,2}`)
	// Cover form fields, JSON, and JSON quoted inside a diagnostic.
	tokenField = regexp.MustCompile(`(?i)(\b(?:(?:refresh|access|id|device|api|bearer|session)?[_-]?token|password|code|client[_-]?secret|api_?key|openai_api_key|private[_-]?key|authorization|cookie|accts_session|rt|at)(?:\\?["'])?\s*[:=]\s*)` +
		`(?:\\".*?\\"|"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|[^\s&,;}]+)`)
)

var (
	pem      = regexp.MustCompile(`(?is)-----BEGIN [^-]*(?:PRIVATE KEY|CERTIFICATE)-----.*?(?:-----END [^-]+-----|$)`)
	header   = regexp.MustCompile(`(?im)(\b(?:authorization|cookie|set-cookie)\s*:\s*)[^\r\n]+`)
	prefixed = regexp.MustCompile(`(?i)\b(?:sk-|rt[_-]|at[_-]|sess-|accts_[dt]_)[a-z0-9_./+=-]{6,}`)
	query    = regexp.MustCompile(`(?i)([?&](?:state|key|code|token)=)[^&\s#"']*`)
)

// Text scrubs diagnostic text before callers impose any length limits.
func Text(s string) string {
	s = pem.ReplaceAllString(s, "[REDACTED]")
	s = proxyUserinfo.ReplaceAllString(s, "${1}")
	s = header.ReplaceAllString(s, "${1}[REDACTED]")
	s = bearerToken.ReplaceAllString(s, "Bearer [REDACTED]")
	s = jwtToken.ReplaceAllString(s, "[REDACTED]")
	s = prefixed.ReplaceAllString(s, "[REDACTED]")
	s = query.ReplaceAllString(s, "${1}[REDACTED]")
	return tokenField.ReplaceAllString(s, "${1}[REDACTED]")
}

func Email(s string) string {
	user, domain, ok := strings.Cut(s, "@")
	if !ok || user == "" || domain == "" {
		return "***"
	}
	return string([]rune(user)[:1]) + "***@" + domain
}
