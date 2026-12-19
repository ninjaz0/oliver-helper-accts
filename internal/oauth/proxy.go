package oauth

import (
	"errors"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var errInvalidProxy = errors.New("无效代理地址，请使用包含有效主机的 http、https、socks5 或 socks5h URL")

// ValidateProxyURL accepts an empty (direct) proxy or a supported proxy URL.
func ValidateProxyURL(raw string) error {
	_, err := parseProxyURL(raw)
	return err
}

// RedactProxyURL returns only the proxy scheme and host, including any port.
func RedactProxyURL(raw string) string {
	u, err := parseProxyURL(raw)
	if err != nil {
		return "[invalid-proxy]"
	}
	if u == nil {
		return ""
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host}).String()
}

func parseProxyURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	// url.Parse errors can contain the entire URL, including proxy credentials.
	u, err := url.Parse(raw)
	if err != nil || !validProxyHost(u) {
		return nil, errInvalidProxy
	}
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
		return u, nil
	default:
		return nil, errInvalidProxy
	}
}

var hostLabel = regexp.MustCompile(`^[\pL\pN](?:[\pL\pN-]{0,61}[\pL\pN])?$`)

func validProxyHost(u *url.URL) bool {
	host := u.Hostname()
	if host == "" || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return false
		}
	}
	if strings.HasPrefix(u.Host, "[") {
		addr, err := netip.ParseAddr(host)
		return err == nil && addr.Is6()
	}
	host = strings.TrimSuffix(host, ".")
	if len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if !hostLabel.MatchString(label) {
			return false
		}
	}
	return true
}
