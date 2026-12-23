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
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/egress"
	"github.com/ninjaz0/oliver-helper-accts/internal/egressstore"
	"github.com/ninjaz0/oliver-helper-accts/internal/geoip"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/scheduler"
	"github.com/ninjaz0/oliver-helper-accts/internal/server"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/usagestore"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
	"github.com/ninjaz0/oliver-helper-accts/internal/zpay"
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

// resolveUsageEnabled applies the -usage-enabled flag when given explicitly,
// otherwise ACCTS_USAGE_ENABLED, otherwise the default (enabled).
func resolveUsageEnabled(flagSet, flagVal bool, env string) (bool, error) {
	if flagSet {
		return flagVal, nil
	}
	switch strings.ToLower(strings.TrimSpace(env)) {
	case "":
		return flagVal, nil
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("ACCTS_USAGE_ENABLED 取值无效: %q", env)
	}
}

// quotaSampleFrom converts a persisted /wham/usage snapshot into a usage.db
// sample. Absent windows stay nil (never 0%), as do unparsable reset times.
// openUsageStore opens data/usage.db. Any failure (corrupt file, unwritable
// path, invalid timezone, damaged key metadata) only disables usage
// statistics: it never blocks the licensing core from starting. When usage
// collection is disabled and usage.db does not exist yet it is not created.
func openUsageStore(dataDir, installationID string, keyCheck usagestore.KeyCheckFunc, timezone string, enabled bool) (us *usagestore.Store, failed bool) {
	path := filepath.Join(dataDir, "usage.db")
	if !enabled {
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			return nil, false
		}
	}
	us, err := usagestore.Open(path, installationID, keyCheck, usagestore.Config{PlatformTimezone: timezone})
	if err != nil {
		log.Printf("警告: 用量库初始化失败，已降级关闭用量统计（主授权服务正常运行）: %s", oauth.SanitizeError(err))
		return nil, true
	}
	return us, false
}

// egressOptions are the flags of exit address observation, see docs/egress-ip.
type egressOptions struct {
	v4, v6, header, proxies, geoDB string
	enabled                        bool
}

// egressEnv reads options that were not given as flags from the environment,
// ACCTS_EGRESS_V4 for -egress-v4 and so on. A server that does not know them
// ignores the environment, but refuses to start with an unknown flag, which
// would get in the way of going back to an earlier version.
func egressEnv(fs *flag.FlagSet, getenv func(string) string) error {
	given := map[string]bool{"egress-geo-install": true}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	var err error
	fs.VisitAll(func(f *flag.Flag) {
		if !strings.HasPrefix(f.Name, "egress-") || given[f.Name] {
			return
		}
		name := "ACCTS_" + strings.ToUpper(strings.ReplaceAll(f.Name, "-", "_"))
		if v := strings.TrimSpace(getenv(name)); v != "" && f.Value.Set(v) != nil {
			err = fmt.Errorf("%s 取值无效: %q", name, v)
		}
	})
	return err
}

// parse checks the flags. A mistake here stops the start, unlike a problem
// that shows up later, which only affects the observation.
func (o egressOptions) parse(serverURL string) (*server.EgressConfig, error) {
	source, err := server.ParseEgressSource(o.header, o.proxies)
	if err != nil {
		return nil, err
	}
	cfg := &server.EgressConfig{Enabled: o.enabled, Entries: map[egress.Family]string{}, Source: source}
	for fam, raw := range map[egress.Family]string{egress.V4: o.v4, egress.V6: o.v6} {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		origin, err := server.ParseEgressEntry(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", fam, err)
		}
		if serverURL != "" && !egress.TrustedEntry(serverURL, origin, fam) {
			log.Printf("警告: 客户端只信任服务地址本身，或在其前面加 v%d. 的入口，将忽略 %s 观测入口 %s", fam, fam, origin)
		}
		cfg.Entries[fam] = origin
	}
	if cfg.Collects() {
		cfg.Geo = geoip.Open(o.geoDB, nil)
		if st := cfg.Geo.Status(); st.Problem != "" {
			log.Printf("出口 IP 的地区暂时未知: %s", st.Problem)
		}
	}
	return cfg, nil
}

// openEgressStore opens data/egress.db. A failure only disables exit address
// observation. While it is off the file is not created, but an existing one is
// opened so that its records age out.
func openEgressStore(dataDir string, collect bool, cfg egressstore.Config) *egressstore.Store {
	path := filepath.Join(dataDir, "egress.db")
	if !collect {
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			return nil
		}
	}
	es, err := egressstore.Open(path, cfg)
	if err != nil {
		log.Printf("警告: 出口观测库初始化失败，已停用出口 IP 观测（主授权服务正常运行）: %s", oauth.SanitizeError(err))
		return nil
	}
	return es
}

func quotaSampleFrom(accountID string, sampledAt int64, q store.QuotaSnapshot) usagestore.QuotaSample {
	sample := usagestore.QuotaSample{AccountID: accountID, SampledAt: sampledAt, PlanType: q.SamplePlanType, ExtraCredits: q.HasCredits || q.Unlimited}
	window := func(percent float64, seconds int64, resetAt string) (*float64, *int64, *int64) {
		p := percent
		var secs, reset *int64
		if seconds > 0 {
			secs = &seconds
		}
		if t, err := time.Parse(time.RFC3339, strings.TrimSpace(resetAt)); err == nil && t.Unix() > 0 {
			r := t.Unix()
			reset = &r
		}
		return &p, secs, reset
	}
	if q.HasPrimaryWindow {
		sample.PrimaryPercent, sample.PrimaryWindowSeconds, sample.PrimaryResetAt = window(q.PrimaryUsedPercent, q.PrimaryWindowSeconds, q.PrimaryResetAt)
	}
	if q.HasSecondaryWindow {
		sample.SecondaryPercent, sample.SecondaryWindowSeconds, sample.SecondaryResetAt = window(q.SecondaryUsedPercent, q.SecondaryWindowSeconds, q.SecondaryResetAt)
	}
	return sample
}

func main() {
	if err := run(); err != nil {
		log.Printf("server error: %s", oauth.SanitizeError(err))
		os.Exit(1)
	}
}

var version, revision, modified string

func buildIdentity() string {
	info, _ := debug.ReadBuildInfo()
	return formatBuild(info, version, revision, modified)
}
func formatBuild(info *debug.BuildInfo, version, revision, modified string) string {
	if info != nil {
		if version == "" {
			version = info.Main.Version
		}
		for _, setting := range info.Settings {
			switch setting.Key {
			case "vcs.revision":
				if revision == "" {
					revision = setting.Value[:min(len(setting.Value), 12)]
				}
			case "vcs.modified":
				if modified == "" {
					modified = setting.Value
				}
			}
		}
	}
	if version == "" || version == "(devel)" {
		version = "dev"
	}
	if revision == "" {
		revision = "unknown"
	}
	if modified == "" {
		modified = "unknown"
	}
	return fmt.Sprintf("accts-server %s revision=%s modified=%s", version, revision, modified)
}

func run() error {
	showVersion := flag.Bool("version", false, "Print server build information and exit")
	listenAddr := flag.String("listen", "127.0.0.1:8787", "Control Plane Web/API listen address")
	agentListen := flag.String("agent-listen", "127.0.0.1:8788", "Dedicated mTLS Agent Gateway listen address (empty to disable)")
	agentPublicURL := flag.String("agent-public-url", "", "Public https://host:port shown in enrollment commands")
	trustProxy := flag.Bool("trust-proxy", false, "Trust proxy headers for Secure cookies, HSTS, HTTPS checks and client IP rate limits")
	dataDir := flag.String("data", "data", "Private state directory (mode 0700)")
	certFile := flag.String("cert", "", "Server TLS certificate PEM")
	keyFile := flag.String("key", "", "Server TLS private key PEM")
	refreshLead := flag.Duration("refresh-lead", 60*time.Minute, "Proactive AT refresh lead time")
	leaseTimeout := flag.Duration("lease-offline-timeout", 2*time.Hour, "Mark leased account LEASE_LOST after device offline duration")
	releasesDir := flag.String("releases-dir", "", "Published desktop client releases (manifest.json + artifacts); default <data>/releases")
	usageEnabledFlag := flag.Bool("usage-enabled", true, "Collect observed Codex token usage from managed devices (env ACCTS_USAGE_ENABLED when the flag is not set)")
	usageTZ := flag.String("usage-tz", "Asia/Shanghai", "IANA timezone for usage day archives and default usage views")
	// Also read from the environment, see egressEnv.
	var egressOpts egressOptions
	flag.StringVar(&egressOpts.v4, "egress-v4", "", "Origin that agents report their IPv4 exit address to, such as https://v4.accts.example.com (empty: not configured)")
	flag.StringVar(&egressOpts.v6, "egress-v6", "", "Origin that agents report their IPv6 exit address to (empty: not configured)")
	flag.BoolVar(&egressOpts.enabled, "egress-enabled", true, "Collect exit addresses at the configured entries. When false, existing records are hidden and age out")
	flag.StringVar(&egressOpts.header, "egress-source-header", "", "Request header in which the reverse proxy writes the client address, replacing any value sent by the client (empty: agents connect to this server directly)")
	flag.StringVar(&egressOpts.proxies, "egress-trusted-proxies", "", "Comma-separated addresses or CIDRs of the reverse proxies whose -egress-source-header is believed")
	flag.StringVar(&egressOpts.geoDB, "egress-geo-db", "", "DB-IP City Lite MMDB file for the region of an exit address; default <data>/geo/dbip-city-lite.mmdb")
	egressGeoInstall := flag.String("egress-geo-install", "", "Check this MMDB file, install it as -egress-geo-db and exit. A running server switches to it within a minute")
	flag.Parse()
	if flag.NArg() != 0 {
		return errors.New("不接受位置参数，布尔参数请使用 -参数名=false 或 -参数名=true")
	}
	if *showVersion {
		fmt.Println(buildIdentity())
		return nil
	}
	log.Print(buildIdentity())
	for _, opt := range []struct {
		name string
		d    time.Duration
	}{{"refresh-lead", *refreshLead}, {"lease-offline-timeout", *leaseTimeout}} {
		if opt.d <= 0 || opt.d%time.Second != 0 {
			return fmt.Errorf("-%s 必须为正整数秒，例如 60s 或 1h", opt.name)
		}
	}
	for _, opt := range []struct{ name, addr string }{{"listen", *listenAddr}, {"agent-listen", *agentListen}} {
		if opt.name == "agent-listen" && opt.addr == "" {
			continue
		}
		_, port, err := net.SplitHostPort(opt.addr)
		if err != nil {
			return fmt.Errorf("-%s 监听地址无效: %w", opt.name, err)
		}
		if port == "" {
			return fmt.Errorf("-%s 缺少端口", opt.name)
		}
		if _, err := net.ResolveTCPAddr("tcp", opt.addr); err != nil {
			return fmt.Errorf("-%s 监听地址无效: %w", opt.name, err)
		}
	}

	usageFlagSet := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "usage-enabled" {
			usageFlagSet = true
		}
	})
	usageEnabled, err := resolveUsageEnabled(usageFlagSet, *usageEnabledFlag, os.Getenv("ACCTS_USAGE_ENABLED"))
	if err != nil {
		return err
	}

	if err := egressEnv(flag.CommandLine, os.Getenv); err != nil {
		return err
	}
	if egressOpts.geoDB == "" {
		egressOpts.geoDB = filepath.Join(*dataDir, "geo", "dbip-city-lite.mmdb")
	}
	if *egressGeoInstall != "" {
		// On a new server this may come before the first start, which insists
		// on a private directory.
		if err := os.MkdirAll(*dataDir, 0700); err != nil {
			return err
		}
		installed, err := geoip.Install(*egressGeoInstall, egressOpts.geoDB)
		if err != nil {
			return fmt.Errorf("地区库未更换: %w", err)
		}
		log.Printf("地区库已安装: %s", installed.Version)
		return nil
	}

	pubURL := strings.TrimSpace(*agentPublicURL)
	if err := validateAgentPublicURL(pubURL); err != nil {
		return err
	}
	egressCfg, err := egressOpts.parse(pubURL)
	if err != nil {
		return err
	}
	defer egressCfg.Geo.Close()
	hasTLS := *certFile != "" && *keyFile != ""
	if (*certFile == "") != (*keyFile == "") {
		return errors.New("-cert 与 -key 必须同时指定")
	}
	if !hasTLS && !isLoopbackListen(*listenAddr) {
		return errors.New("非本机监听 -listen 必须配置 -cert 和 -key 启用 TLS")
	}

	if !hasTLS && *agentListen != "" && !isLoopbackListen(*agentListen) {
		return errors.New("非本机监听 -agent-listen 必须提供 -cert 和 -key")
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
	keySource := "master.key"
	if strings.TrimSpace(os.Getenv("ACCTS_MASTER_KEY")) != "" {
		keySource = "ACCTS_MASTER_KEY"
	}
	v, err := vault.LoadExistingOrCreate(*dataDir, dbExists)
	if err != nil {
		return fmt.Errorf("数据库 %s，主密钥来源 %s，请核对同一实例的密钥和数据库备份: %w", dbPath, keySource, err)
	}
	st, err := store.Open(dbPath, v)
	if errors.Is(err, store.ErrUnsupportedSchema) {
		return fmt.Errorf("数据库 %s: %w", dbPath, err)
	}
	if err != nil {
		return fmt.Errorf("数据库 %s，主密钥来源 %s，请核对同一实例的密钥和数据库备份: %w", dbPath, keySource, err)
	}
	defer st.Close()
	// usage.db is a separate database so usage ingestion never contends with
	// the single accts.db connection that serves leases and heartbeats. It is
	// optional: if it cannot be opened, usage statistics are disabled and the
	// licensing core keeps serving (usageStore == nil).
	usageStore, usageFailed := openUsageStore(*dataDir, st.InstallationID(), v.UsageDedupKeyCheck, strings.TrimSpace(*usageTZ), usageEnabled)
	if usageStore != nil {
		defer usageStore.Close()
		// Both hooks are non-blocking hand-offs to usage.db's bounded queues.
		st.SetOnGrantActivity(func(ev store.GrantActivityEvent) {
			usageStore.EnqueueGrantActivity(usagestore.GrantActivityRecord{
				GrantID: ev.GrantID, TenantID: ev.TenantID, DeviceID: ev.DeviceID, AccountID: ev.AccountID, Action: ev.Action, AtMs: ev.AtMs,
			})
		})
		defer st.SetOnGrantActivity(nil)
	}
	// egress.db is optional in the same way. Its background work reads accts.db
	// and must stop first.
	var srv *server.Server
	egressCfg.Store = openEgressStore(*dataDir, egressCfg.Collects(), egressstore.Config{
		Locate:         egressCfg.Geo.Lookup,
		Active:         st.ActiveDevices,
		MissingTenants: st.MissingTenants,
		Problem:        func(msg string) { srv.ReportProblem("egress", msg) },
	})
	if egressCfg.Store != nil {
		defer egressCfg.Store.Close()
	}
	adminKey, err := loadOrCreateAdminKey(*dataDir)
	if err != nil {
		return err
	}

	// Bind both endpoints before starting background work or reporting readiness.
	var cert tls.Certificate
	if hasTLS || *agentListen != "" {
		ac, ak := *certFile, *keyFile
		if !hasTLS {
			ac, ak, err = ensureSelfSignedAgentCert(*dataDir)
			if err != nil {
				return fmt.Errorf("生成本机自签证书失败: %w", err)
			}
		}
		cert, err = tls.LoadX509KeyPair(ac, ak)
		if err != nil {
			return fmt.Errorf("加载 TLS 证书失败: %w", err)
		}
	}
	webSocket, err := net.Listen("tcp", *listenAddr)
	if err != nil {
		return fmt.Errorf("Control Plane 监听失败: %w", err)
	}
	defer webSocket.Close()
	var agentSocket net.Listener
	if *agentListen != "" {
		agentSocket, err = net.Listen("tcp", *agentListen)
		if err != nil {
			return fmt.Errorf("mTLS Agent Gateway 监听失败: %w", err)
		}
		defer agentSocket.Close()
	}

	oa := oauth.NewClient()
	h := hub.New()
	cfg := scheduler.DefaultConfig()
	cfg.RefreshLead = *refreshLead
	cfg.LeaseOfflineTimeout = *leaseTimeout
	coord := scheduler.New(st, oa, h, cfg)
	if usageStore != nil {
		coord.OnQuotaSample = func(accountID string, sampledAt int64, q store.QuotaSnapshot) {
			usageStore.EnqueueQuotaSample(quotaSampleFrom(accountID, sampledAt, q))
		}
	}

	relDir := strings.TrimSpace(*releasesDir)
	if relDir == "" {
		relDir = filepath.Join(*dataDir, "releases")
	}
	channel, err := zpay.New(zpay.Config{
		PID: os.Getenv("ACCTS_ZPAY_PID"), Key: os.Getenv("ACCTS_ZPAY_KEY"), CID: os.Getenv("ACCTS_ZPAY_CID"),
		Gateway: os.Getenv("ACCTS_ZPAY_GATEWAY"), PublicURL: os.Getenv("ACCTS_PUBLIC_URL"),
	})
	if err != nil {
		return err
	}
	var payments server.PaymentChannel // a nil client must stay a nil interface
	if channel != nil {
		payments = channel
	}
	srv = server.New(st, oa, coord, h, server.Config{
		Payments:      payments,
		AdminKey:      adminKey,
		AgentEndpoint: strings.TrimRight(pubURL, "/"),
		TrustProxy:    *trustProxy,
		ReleasesDir:   relDir,
		UsageStore:    usageStore,
		Vault:         v,
		UsageEnabled:  &usageEnabled,
		Egress:        egressCfg,
		UsageFailed:   usageFailed,
	})
	if !usageEnabled {
		log.Println("Token 用量采集已由服务端停用 (-usage-enabled=false)")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if usageStore != nil {
		usageStore.StartBackground(ctx)
	}
	if es := egressCfg.Store; es != nil {
		if !egressCfg.Collects() {
			// Nobody reports any more, so nothing is missing either.
			if err := es.EndAll(ctx); err != nil {
				log.Printf("结束出口观测会话失败: %s", oauth.SanitizeError(err))
			}
		}
		es.StartBackground(ctx)
	}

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
		name    string
		httpSrv *http.Server
		socket  net.Listener
		secure  bool
	}
	listeners := []listener{{"Control Plane", webServer, webSocket, hasTLS}}
	if agentSocket != nil {
		agentSrv := &http.Server{
			Addr:              *agentListen,
			Handler:           srv.AgentHandler(),
			TLSConfig:         server.AgentTLSConfig(),
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       30 * time.Second,
			WriteTimeout:      60 * time.Second,
			IdleTimeout:       120 * time.Second,
		}
		listeners = append(listeners, listener{"mTLS Agent Gateway", agentSrv, agentSocket, true})
	}

	var coordWG sync.WaitGroup
	coordWG.Go(func() { srv.RunBudgets(ctx) })
	coordWG.Go(func() { srv.RunBudgetRadar(ctx) })
	coordWG.Go(func() { srv.RunEgress(ctx) })
	coordWG.Go(func() { srv.RunShop(ctx) })
	coordWG.Go(func() { coord.Run(ctx) })
	errCh := make(chan error, len(listeners))
	for _, l := range listeners {
		go func() {
			var serveErr error
			if l.secure {
				l.httpSrv.TLSConfig.Certificates = []tls.Certificate{cert}
				log.Printf("%s listening on https://%s", l.name, l.socket.Addr())
				serveErr = l.httpSrv.ServeTLS(l.socket, "", "")
			} else {
				log.Printf("%s listening on http://%s", l.name, l.socket.Addr())
				serveErr = l.httpSrv.Serve(l.socket)
			}
			errCh <- fmt.Errorf("%s: %w", l.name, serveErr)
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
	// Every producer (HTTP handlers, scheduler, grant hooks) has stopped:
	// drain the auxiliary queues and close usage.db before accts.db.
	st.SetOnGrantActivity(nil)
	if usageStore != nil {
		if err := usageStore.Close(); err != nil {
			log.Printf("usage store close: %s", oauth.SanitizeError(err))
		}
	}
	if egressCfg.Store != nil {
		if err := egressCfg.Store.Close(); err != nil {
			log.Printf("egress store close: %s", oauth.SanitizeError(err))
		}
	}
	return listenerErr
}
