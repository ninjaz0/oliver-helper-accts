package agent

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"time"
)

// ValidateServerURL permits plaintext only for explicitly enabled local testing.
func ValidateServerURL(raw string, allowInsecureLoopback bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") {
		return nil, errors.New("服务端地址必须包含主机名，且不能包含用户信息、查询参数或片段")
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
		if runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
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

func certFingerprint(cert tls.Certificate) string {
	if len(cert.Certificate) == 0 {
		return ""
	}
	sum := sha256.Sum256(cert.Certificate[0])
	return hex.EncodeToString(sum[:])
}

// NewMTLSClient builds a TLS 1.3 HTTP client authenticating with the device's client certificate.
func NewMTLSClient(cert tls.Certificate, caPath string) (*http.Client, error) {
	cfg := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
	}
	if caPath != "" {
		raw, err := os.ReadFile(caPath)
		if err != nil {
			return nil, fmt.Errorf("读取服务端 CA 证书失败: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(raw) {
			return nil, errors.New("服务端 CA PEM 格式无效")
		}
		cfg.RootCAs = pool
	}
	return &http.Client{
		Transport: &http.Transport{
			TLSClientConfig:       cfg,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}
