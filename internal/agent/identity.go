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
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// LoadOrCreateIdentity loads a device's Ed25519 mTLS certificate+key PEM or generates a new one with 0600 mode.
func LoadOrCreateIdentity(path string, create bool) (tls.Certificate, string, error) {
	raw, err := os.ReadFile(path)
	if err == nil {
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

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, "", err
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
		return tls.Certificate{}, "", err
	}
	pk, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	raw = append(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk})...,
	)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return tls.Certificate{}, "", err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	_, wErr := f.Write(raw)
	cErr := f.Close()
	if wErr != nil {
		return tls.Certificate{}, "", wErr
	}
	if cErr != nil {
		return tls.Certificate{}, "", cErr
	}
	cert, err := tls.X509KeyPair(raw, raw)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	return cert, certFingerprint(cert), nil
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
