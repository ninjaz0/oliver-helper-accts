package agent

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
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

// LoadOrCreateIdentity loads a device's Ed25519 mTLS certificate+key PEM or generates a new one with 0600 mode.
func LoadOrCreateIdentity(path string, create bool) (tls.Certificate, string, error) {
	f, err := os.Open(path)
	if err == nil {
		defer f.Close()
		// Check the open descriptor so a path replacement cannot substitute a
		// different key between the permission check and the read.
		info, err := f.Stat()
		if err != nil {
			return tls.Certificate{}, "", err
		}
		if !privateIdentityOK(f, info) {
			if runtime.GOOS == "windows" {
				return tls.Certificate{}, "", fmt.Errorf("设备证书 %s 权限异常，请仅允许当前用户访问", path)
			}
			return tls.Certificate{}, "", fmt.Errorf("设备证书 %s 权限过宽，请将权限修正为 0600", path)
		}
		raw, err := io.ReadAll(f)
		if err != nil {
			return tls.Certificate{}, "", err
		}
		cert, err := tls.X509KeyPair(raw, raw)
		if err != nil {
			return tls.Certificate{}, "", fmt.Errorf("读取设备证书失败: %w", err)
		}
		fp := certFingerprint(cert)
		return cert, fp, nil
	}
	if !errors.Is(err, os.ErrNotExist) || !create {
		return tls.Certificate{}, "", err
	}

	combinedPEM, _, cert, fp, err := GenerateIdentityPEM()
	if err != nil {
		return tls.Certificate{}, "", err
	}
	if err := atomicCreateFile(path, combinedPEM); err != nil {
		return tls.Certificate{}, "", err
	}
	return cert, fp, nil
}

// GenerateIdentityPEM returns a private key pair and the public certificate for registration.
func GenerateIdentityPEM() (combinedPEM []byte, certPEM string, cert tls.Certificate, fingerprint string, err error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, "", tls.Certificate{}, "", err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, "", tls.Certificate{}, "", err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		NotBefore:    time.Now().Add(-5 * time.Minute),
		NotAfter:     time.Now().AddDate(1, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		return nil, "", tls.Certificate{}, "", err
	}
	pk, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, "", tls.Certificate{}, "", err
	}
	public := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	combinedPEM = append(public, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk})...)
	cert, err = tls.X509KeyPair(combinedPEM, combinedPEM)
	if err != nil {
		return nil, "", tls.Certificate{}, "", err
	}
	return combinedPEM, string(public), cert, certFingerprint(cert), nil
}

// ReplaceIdentityPEM publishes a complete identity without truncating the current one.
func ReplaceIdentityPEM(path string, combinedPEM []byte) error {
	return atomicWriteFile(path, combinedPEM, 0600)
}

// IdentityInfo describes non-sensitive mTLS certificate metadata for UI display.
type IdentityInfo struct {
	RenewalStage    string `json:"renewalStage,omitempty"`
	Exists          bool   `json:"exists"`
	Fingerprint     string `json:"fingerprint,omitempty"`
	NotBefore       string `json:"notBefore,omitempty"`
	NotAfter        string `json:"notAfter,omitempty"`
	DaysRemaining   int    `json:"daysRemaining,omitempty"`
	Expired         bool   `json:"expired"`
	HasPendingRenew bool   `json:"hasPendingRenew"`
	PermOK          bool   `json:"permOk"`
	Error           string `json:"error,omitempty"`
}

// InspectIdentity reads certificate validity and file permissions without returning private keys.
func InspectIdentity(path string) IdentityInfo {
	var out IdentityInfo
	var m renewal
	if _, err := os.Lstat(path + ".pending"); !errors.Is(err, os.ErrNotExist) {
		out.HasPendingRenew = true
		out.RenewalStage = "unknown"
	}
	if raw, err := readOptionalFile(path + ".pending.json"); err != nil || raw != nil {
		out.HasPendingRenew = true
		out.RenewalStage = "unknown"
		if json.Unmarshal(raw, &m) == nil {
			switch m.Stage {
			case "prepared", "maybe_submitted", "verified_submitted", "published":
				out.RenewalStage = m.Stage
			}
		}
	}
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return out
	}
	if err != nil {
		out.Error = err.Error()
		return out
	}
	out.Exists = true
	out.PermOK = isPrivateFilePermOK(path, info)
	cert, fp, err := LoadOrCreateIdentity(path, false)
	if err != nil {
		out.Error = err.Error()
		return out
	}
	out.Fingerprint = fp
	if m.Stage == "prepared" && m.OpID != "" && m.Server != "" && m.Previous == fp && m.Fingerprint != "" && m.Fingerprint != fp {
		if _, candidate, err := LoadOrCreateIdentity(path+".pending", false); err == nil && candidate == m.Fingerprint {
			out.HasPendingRenew = false
		}
	}
	if len(cert.Certificate) > 0 {
		if x509Cert, err := x509.ParseCertificate(cert.Certificate[0]); err == nil {
			out.NotBefore = x509Cert.NotBefore.UTC().Format(time.RFC3339)
			out.NotAfter = x509Cert.NotAfter.UTC().Format(time.RFC3339)
			rem := time.Until(x509Cert.NotAfter)
			out.Expired = rem <= 0
			if rem > 0 {
				out.DaysRemaining = int(rem.Hours() / 24)
			}
		}
	}
	return out
}

func certFingerprint(cert tls.Certificate) string {
	if len(cert.Certificate) == 0 {
		return ""
	}
	sum := sha256.Sum256(cert.Certificate[0])
	return hex.EncodeToString(sum[:])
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

// NewMTLSClient builds a TLS 1.3 HTTP client authenticating with the device's client certificate.
func NewMTLSClient(cert tls.Certificate, caPath string) (*http.Client, error) {
	roots, err := serverRoots(caPath)
	if err != nil {
		return nil, err
	}
	return mtlsClient(cert, roots), nil
}

func mtlsClient(cert tls.Certificate, roots *x509.CertPool) *http.Client {
	return &http.Client{
		Transport: newTransport(&tls.Config{
			MinVersion:   tls.VersionTLS13,
			Certificates: []tls.Certificate{cert},
			RootCAs:      roots,
		}),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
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
