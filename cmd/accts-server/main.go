package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/scheduler"
	"github.com/ninjaz0/oliver-helper-accts/internal/server"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func loadOrCreateAdminKey(dir string) (string, error) {
	if key := strings.TrimSpace(os.Getenv("ACCTS_ADMIN_KEY")); key != "" {
		if len(key) < 24 {
			return "", errors.New("ACCTS_ADMIN_KEY 长度不能少于 24 个字符")
		}
		return key, nil
	}
	path := filepath.Join(dir, "admin.key")
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		key := "accts_admin_" + store.NewSecret()
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return "", err
		}
		_, wErr := fmt.Fprintln(f, key)
		cErr := f.Close()
		if wErr != nil {
			return "", wErr
		}
		if cErr != nil {
			return "", cErr
		}
		log.Printf("已首次生成平台管理密钥，请从 %s 读取（密钥不打印到日志）", path)
		return key, nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return "", fmt.Errorf("%s 必须是权限为 0600 的普通文件", path)
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return "", err
	}
	key := strings.TrimSpace(string(raw))
	if len(key) < 24 {
		return "", fmt.Errorf("无效的 %s", path)
	}
	return key, nil
}

// ensureSelfSignedAgentCert generates a local self-signed TLS cert for loopback mTLS testing
// when no -cert/-key is provided and -agent-listen is bound to loopback.
func ensureSelfSignedAgentCert(dir string) (certPath, keyPath string, err error) {
	certPath = filepath.Join(dir, "agent-server.crt")
	keyPath = filepath.Join(dir, "agent-server.key")
	if _, e1 := os.Stat(certPath); e1 == nil {
		if _, e2 := os.Stat(keyPath); e2 == nil {
			return certPath, keyPath, nil
		}
	}
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return "", "", err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "oliver-accts-local"},
		NotBefore:             time.Now().Add(-5 * time.Minute),
		NotAfter:              time.Now().AddDate(2, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
		DNSNames:              []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		return "", "", err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return "", "", err
	}
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0644); err != nil {
		return "", "", err
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0600); err != nil {
		return "", "", err
	}
	log.Printf("已为本机 mTLS Agent 网关自动生成自签证书: %s (客户端连接时传入 -ca %s)", certPath, certPath)
	return certPath, keyPath, nil
}

func isLoopbackListen(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func validateAgentPublicURL(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || oauth.ValidateProxyURL(raw) != nil {
		return errors.New("-agent-public-url 必须为有效的 https:// 地址，不能包含用户信息、查询参数或片段")
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		log.Printf("server error: %s", oauth.SanitizeError(err))
		os.Exit(1)
	}
}

func run() error {
	listenAddr := flag.String("listen", "127.0.0.1:8787", "Control Plane Web/API listen address")
	agentListen := flag.String("agent-listen", "127.0.0.1:8788", "Dedicated mTLS Agent Gateway listen address (empty to disable)")
	agentPublicURL := flag.String("agent-public-url", "", "Public https://host:port shown in enrollment commands")
	trustProxy := flag.Bool("trust-proxy", false, "Trust X-Forwarded-Proto from a trusted reverse proxy for Secure cookies and HSTS")
	dataDir := flag.String("data", "data", "Private state directory (mode 0700)")
	certFile := flag.String("cert", "", "Server TLS certificate PEM")
	keyFile := flag.String("key", "", "Server TLS private key PEM")
	refreshLead := flag.Duration("refresh-lead", 60*time.Minute, "Proactive AT refresh lead time")
	leaseTimeout := flag.Duration("lease-offline-timeout", 2*time.Hour, "Mark leased account LEASE_LOST after device offline duration")
	releasesDir := flag.String("releases-dir", "", "Published desktop client releases (manifest.json + artifacts); default <data>/releases")
	flag.Parse()

	pubURL := strings.TrimSpace(*agentPublicURL)
	if err := validateAgentPublicURL(pubURL); err != nil {
		return err
	}
	hasTLS := *certFile != "" && *keyFile != ""
	if (*certFile == "") != (*keyFile == "") {
		return errors.New("-cert 与 -key 必须同时指定")
	}
	if !hasTLS && !isLoopbackListen(*listenAddr) {
		return errors.New("非本机监听 -listen 必须配置 -cert 和 -key 启用 TLS")
	}

	if err := os.MkdirAll(*dataDir, 0700); err != nil {
		return err
	}
	if info, err := os.Stat(*dataDir); err != nil || info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("数据目录 %s 必须为 0700 私有权限", *dataDir)
	}

	dbPath := filepath.Join(*dataDir, "accts.db")
	_, statErr := os.Lstat(dbPath)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	dbExists := statErr == nil
	v, err := vault.LoadExistingOrCreate(*dataDir, dbExists)
	if err != nil {
		return err
	}
	st, err := store.Open(dbPath, v)
	if err != nil {
		return err
	}
	defer st.Close()
	adminKey, err := loadOrCreateAdminKey(*dataDir)
	if err != nil {
		return err
	}

	oa := oauth.NewClient()
	h := hub.New()
	cfg := scheduler.DefaultConfig()
	cfg.RefreshLead = *refreshLead
	cfg.LeaseOfflineTimeout = *leaseTimeout
	coord := scheduler.New(st, oa, h, cfg)

	if pubURL == "" && *agentListen != "" {
		pubURL = "https://" + *agentListen
	}
	relDir := strings.TrimSpace(*releasesDir)
	if relDir == "" {
		relDir = filepath.Join(*dataDir, "releases")
	}
	srv := server.New(st, oa, coord, h, server.Config{
		AdminKey:      adminKey,
		AgentEndpoint: strings.TrimRight(pubURL, "/"),
		TrustProxy:    *trustProxy,
		ReleasesDir:   relDir,
	})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	webServer := &http.Server{
		Addr:              *listenAddr,
		Handler:           srv.Handler(),
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS13},
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       90 * time.Second,
	}

	type listener struct {
		name     string
		httpSrv  *http.Server
		certPath string
		keyPath  string
	}
	var listeners []listener
	listeners = append(listeners, listener{name: "Control Plane", httpSrv: webServer, certPath: *certFile, keyPath: *keyFile})

	if *agentListen != "" {
		ac, ak := *certFile, *keyFile
		if !hasTLS {
			if !isLoopbackListen(*agentListen) {
				return errors.New("非本机监听 -agent-listen 必须提供 -cert 和 -key")
			}
			ac, ak, err = ensureSelfSignedAgentCert(*dataDir)
			if err != nil {
				return fmt.Errorf("生成本机自签证书失败: %v", err)
			}
		}
		agentSrv := &http.Server{
			Addr:              *agentListen,
			Handler:           srv.AgentHandler(),
			TLSConfig:         server.AgentTLSConfig(),
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       30 * time.Second,
			WriteTimeout:      60 * time.Second,
			IdleTimeout:       120 * time.Second,
		}
		listeners = append(listeners, listener{name: "mTLS Agent Gateway", httpSrv: agentSrv, certPath: ac, keyPath: ak})
	}

	var coordWG sync.WaitGroup
	coordWG.Go(func() { coord.Run(ctx) })
	errCh := make(chan error, len(listeners))
	for _, l := range listeners {
		go func() {
			if l.certPath != "" {
				log.Printf("%s listening on https://%s", l.name, l.httpSrv.Addr)
				errCh <- l.httpSrv.ListenAndServeTLS(l.certPath, l.keyPath)
			} else {
				log.Printf("%s listening on http://%s", l.name, l.httpSrv.Addr)
				errCh <- l.httpSrv.ListenAndServe()
			}
		}()
	}

	var listenerErr error
	remaining := len(listeners)
	select {
	case <-ctx.Done():
		log.Println("收到退出信号，正在优雅关闭...")
	case listenerErr = <-errCh:
		remaining--
	}
	stop()
	srv.Shutdown()
	h.CloseAll(hub.CloseCodeServerClosing, "server shutting down")

	shutCtx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	var shutdownWG sync.WaitGroup
	for _, l := range listeners {
		shutdownWG.Go(func() {
			if err := l.httpSrv.Shutdown(shutCtx); err != nil {
				log.Printf("%s shutdown: %s", l.name, oauth.SanitizeError(err))
				_ = l.httpSrv.Close()
			}
		})
	}
	shutdownWG.Wait()
	for range remaining {
		if err := <-errCh; err != nil && !errors.Is(err, http.ErrServerClosed) {
			listenerErr = errors.Join(listenerErr, err)
		}
	}
	coordWG.Wait()
	srv.Wait()
	oa.CloseIdleConnections()
	return listenerErr
}
