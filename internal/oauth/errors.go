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

	"github.com/ninjaz0/oliver-helper-accts/internal/redact"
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
	s = redact.Text(s)
	runes := []rune(s)
	if len(runes) > 240 {
		runes = runes[:240]
	}
	return string(runes)
}

// RequestError never retains the original transport error, which may
// contain a proxy password, private host, or unlabelled credential.
type RequestError struct {
	Code string
	safe error
}

func (e *RequestError) Error() string { return e.safe.Error() }
func (e *RequestError) Unwrap() error { return e.safe }

// A transport error or an upstream message can echo an unlabelled credential.
// Only return known causes and status codes across the client boundary.
func requestError(operation string, err error) error {
	var dnsErr *net.DNSError
	var netErr net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return &RequestError{Code: "canceled", safe: fmt.Errorf("%s: %w", operation, context.Canceled)}
	case errors.Is(err, context.DeadlineExceeded):
		return &RequestError{Code: "timeout", safe: fmt.Errorf("%s: %w", operation, context.DeadlineExceeded)}
	case errors.As(err, &dnsErr):
		return &RequestError{Code: "dns", safe: fmt.Errorf("%s: DNS 解析失败", operation)}
	case errors.As(err, &netErr) && netErr.Timeout():
		return &RequestError{Code: "timeout", safe: fmt.Errorf("%s: 连接超时", operation)}
	default:
		return &RequestError{Code: "transport", safe: errors.New(operation)}
	}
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
	code = strings.ToLower(strings.TrimSpace(code))
	if authInvalidCodes[code] || isBannedCode(code) {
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
