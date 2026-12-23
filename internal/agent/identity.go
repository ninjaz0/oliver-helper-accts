package agent

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// ValidateServerURL permits plaintext only for explicitly enabled local testing.
func ValidateServerURL(raw string, allowInsecureLoopback bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") {
		return nil, errors.New("服务端地址必须包含主机名，且不能包含用户信息、查询参数或片段")
	}
	if strings.HasSuffix(u.Host, ":") {
		return nil, errors.New("服务器端口无效")
	}
	if p := u.Port(); p != "" {
		if n, e := strconv.ParseUint(p, 10, 16); e != nil || n == 0 {
			return nil, errors.New("服务器端口无效")
		}
	}
	if u.Scheme == "https" {
		return u, nil
	}
	if u.Scheme == "http" && allowInsecureLoopback {
		switch strings.ToLower(u.Hostname()) {
		case "localhost", "127.0.0.1", "::1":
			return u, nil
		}
	}
	return nil, errors.New("服务端地址必须使用 HTTPS，只有显式允许的本机回环地址可使用 HTTP")
}

// newTransport honours environment and OS proxies (systemProxyFunc) and bounds
// TCP connects, so a blocked direct route fails fast instead of hanging.
func newTransport(cfg *tls.Config) *http.Transport {
	return &http.Transport{
		Proxy:                 systemProxyFunc,
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:       cfg,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 65 * time.Second,
	}
}

// serverRoots loads the CA of a server with its own certificate. Without one
// it returns nil, which stands for the system's roots.
func serverRoots(caPath string) (*x509.CertPool, error) {
	if caPath == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(caPath)
	if err != nil {
		return nil, fmt.Errorf("读取服务端 CA 证书失败: %w", err)
	}
	return parseRoots(raw)
}

func parseRoots(raw []byte) (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(raw) {
		return nil, errors.New("服务端 CA PEM 格式无效")
	}
	return pool, nil
}

type bearerRoundTripper struct {
	base  http.RoundTripper
	token string
}

func (b *bearerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if b.token != "" {
		clone.Header.Set("Authorization", "Bearer "+b.token)
	}
	return b.base.RoundTrip(clone)
}

func (b *bearerRoundTripper) CloseIdleConnections() {
	if c, ok := b.base.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// NewBearerClient builds a standard HTTPS HTTP client authenticating with a revocable device Bearer token.
func NewBearerClient(token, caPath string) (*http.Client, error) {
	roots, err := serverRoots(caPath)
	if err != nil {
		return nil, err
	}
	return bearerClient(token, roots), nil
}

func bearerClient(token string, roots *x509.CertPool) *http.Client {
	tr := newTransport(&tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots})
	var rt http.RoundTripper = tr
	if strings.TrimSpace(token) != "" {
		rt = &bearerRoundTripper{base: tr, token: strings.TrimSpace(token)}
	}
	return &http.Client{
		Transport: rt,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
