package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strings"
)

var (
	proxyUserinfo = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^/?#\s]*@`)
	bearerToken   = regexp.MustCompile(`(?i)\bbearer\s+["']?[^\s"'&,;]+`)
	jwtToken      = regexp.MustCompile(`eyJ[A-Za-z0-9_-]*={0,2}\.[A-Za-z0-9_-]+={0,2}\.[A-Za-z0-9_-]*={0,2}`)
	// Cover form fields, JSON, and JSON quoted inside a diagnostic.
	tokenField = regexp.MustCompile(`(?i)(\b(?:refresh|access|id)_?token(?:\\?["'])?\s*[:=]\s*)` +
		`(?:\\".*?\\"|"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|[^\s&,;}]+)`)
)

// SanitizeError returns a redacted diagnostic suitable for display or logging.
func SanitizeError(err error) string {
	if err == nil {
		return ""
	}
	return SanitizeText(err.Error())
}

// SanitizeText redacts credentials before limiting the diagnostic to 240 runes.
func SanitizeText(s string) string {
	s = proxyUserinfo.ReplaceAllString(s, "${1}")
	s = bearerToken.ReplaceAllString(s, "Bearer [REDACTED]")
	s = jwtToken.ReplaceAllString(s, "[REDACTED]")
	s = tokenField.ReplaceAllString(s, "${1}[REDACTED]")
	runes := []rune(s)
	if len(runes) > 240 {
		runes = runes[:240]
	}
	return string(runes)
}

// A transport error or an upstream message can echo an unlabelled credential.
// Only return known causes and status codes across the client boundary.
func requestError(operation string, err error) error {
	var dnsErr *net.DNSError
	var netErr net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("%s: %w", operation, context.Canceled)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%s: %w", operation, context.DeadlineExceeded)
	case errors.As(err, &dnsErr):
		return fmt.Errorf("%s: DNS 解析失败", operation)
	case errors.As(err, &netErr) && netErr.Timeout():
		return fmt.Errorf("%s: 连接超时", operation)
	default:
		return errors.New(operation)
	}
}

func oauthResponseError(operation string, status int, raw []byte) error {
	if isTerminalOAuthError(status, raw) {
		return fmt.Errorf("%s (%d): %w", operation, status, ErrTerminalAuth)
	}
	return fmt.Errorf("%s (%d)", operation, status)
}

var terminalDescription = regexp.MustCompile(`(?i)\b(?:refresh_token_reused|token_revoked|invalid_grant)\b`)

func isTerminalOAuthError(status int, raw []byte) bool {
	if status == http.StatusProxyAuthRequired {
		return false
	}
	var body map[string]any
	if json.Unmarshal(raw, &body) != nil {
		return false
	}
	code, _ := body["error"].(string)
	nested, _ := body["error"].(map[string]any)
	if nested != nil {
		code, _ = nested["code"].(string)
	}
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "invalid_grant", "refresh_token_reused", "token_revoked", "invalid_token",
		"account_suspended", "account_deactivated", "invalid_client":
		return true
	}
	for _, obj := range []map[string]any{body, nested} {
		for _, key := range []string{"error_description", "description", "message", "detail"} {
			if text, ok := obj[key].(string); ok && terminalDescription.MatchString(text) {
				return true
			}
		}
	}
	return false
}
