package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// DefaultServerURL is the built-in Control Plane endpoint for the macOS desktop client.
const DefaultServerURL = "https://accts.nevas.dev"

// UIConfig stores non-sensitive desktop client preferences in <stateDir>/ui-config.json (0600).
type UIConfig struct {
	ServerURL      string   `json:"serverUrl"`
	CAPath         string   `json:"caPath,omitempty"`
	DeviceName     string   `json:"deviceName,omitempty"`
	Username       string   `json:"username,omitempty"`
	TenantName     string   `json:"tenantName,omitempty"`
	DeviceID       string   `json:"deviceId,omitempty"`
	PortalURL      string   `json:"portalUrl,omitempty"`
	CodexHomes     []string `json:"codexHomes,omitempty"`
	InsecureLocal  bool     `json:"insecureLocal,omitempty"`
	NotifyExpiry   bool     `json:"notifyExpiry"`
	BackgroundMode bool     `json:"backgroundMode"`
}

// GrantSnapshot is the whitelisted, non-sensitive grant view exposed to local UI clients.
// Deliberately excludes LastRTHash and all credential-derived fields.
type GrantSnapshot struct {
	GrantID          string `json:"grantId"`
	AccountID        string `json:"accountId"`
	Mode             string `json:"mode"` // share | lease
	Generation       int64  `json:"generation"`
	Email            string `json:"email"`
	PlanType         string `json:"planType"`
	ATExpiresAt      string `json:"atExpiresAt"`
	EndsAt           string `json:"endsAt"`
	ChatGPTAccountID string `json:"chatgptAccountId"`
	ChatGPTUserID    string `json:"chatgptUserId"`
	PausedCloud      bool   `json:"pausedCloud,omitempty"`
	OfflineWiped     bool   `json:"offlineWiped,omitempty"`
	Returning        bool   `json:"returning,omitempty"`
	ReturnWiped      bool   `json:"returnWiped,omitempty"`
	RestoredBackup   bool   `json:"restoredBackup,omitempty"`
}

func toGrantSnapshot(st LocalState) GrantSnapshot {
	return GrantSnapshot{
		GrantID:          st.GrantID,
		AccountID:        st.AccountID,
		Mode:             st.Mode,
		Generation:       st.Generation,
		Email:            st.Email,
		PlanType:         st.PlanType,
		ATExpiresAt:      st.ATExpiresAt,
		EndsAt:           st.EndsAt,
		ChatGPTAccountID: st.ChatGPTAccountID,
		ChatGPTUserID:    st.ChatGPTUserID,
		PausedCloud:      st.PausedCloud,
		OfflineWiped:     st.OfflineWiped,
		Returning:        st.Returning,
		ReturnWiped:      st.ReturnWiped,
		RestoredBackup:   st.RestoredBackup,
	}
}

// HomeStatus summarizes takeover & backup safety for one CODEX_HOME directory.
type HomeStatus struct {
	Path          string `json:"path"`
	IsPrimary     bool   `json:"isPrimary"`
	MarkerPhase   string `json:"markerPhase,omitempty"`
	MarkerGrantID string `json:"markerGrantId,omitempty"`
	HasBackup     bool   `json:"hasBackup"`
}

// LocalLogEntry is a sanitized, user-facing activity record.
type LocalLogEntry struct {
	At     string `json:"at"`
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
}

// ActiveAccountRef identifies which account (cloud grant or local personal slot) is live on disk.
type ActiveAccountRef struct {
	Source string `json:"source"` // cloud | personal | none
	ID     string `json:"id,omitempty"`
}

// LocalSnapshot is the complete non-sensitive state pushed to local macOS UI clients.
// Never contains access_token, refresh_token, id_token, token hashes, device tokens, or private keys.
type LocalSnapshot struct {
	Enrolled         bool                    `json:"enrolled"`
	AuthMode         string                  `json:"authMode"`        // "" | password | mtls
	ConnectionState  string                  `json:"connectionState"` // unenrolled | disconnected | connecting | online | reconnecting | cert_expired | revoked
	LastError        string                  `json:"lastError,omitempty"`
	Config           UIConfig                `json:"config"`
	Identity         IdentityInfo            `json:"identity"`
	Grant            GrantSnapshot           `json:"grant"`
	CloudGrants      []store.DeviceGrantView `json:"cloudGrants"`
	PersonalAccounts []PersonalSlotMeta      `json:"personalAccounts"`
	ActiveAccount    ActiveAccountRef        `json:"activeAccount"`
	HasPendingUpload bool                    `json:"hasPendingUpload"`
	OfflineWiped     bool                    `json:"offlineWiped"`
	PersonalSwitch   bool                    `json:"personalSwitch"`
	HasStash         bool                    `json:"hasStash"`
	ReturnStage      string                  `json:"returnStage,omitempty"` // "" | uploading | wiping | confirming | done | failed
	Homes            []HomeStatus            `json:"homes"`
	AppInfo          store.AppInfo           `json:"appInfo"`
	DesktopRunning   bool                    `json:"desktopRunning"`
	DesktopHint      bool                    `json:"desktopHint"`
	Logs             []LocalLogEntry         `json:"logs"`
	TenantAccessMode string                  `json:"tenantAccessMode"` // single | pool_free | pool_managed
	CanRequestSwap   bool                    `json:"canRequestSwap"`
	PendingSwap      bool                    `json:"pendingSwap"`
}

type ipcRequest struct {
	ID     string          `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type ipcResponse struct {
	ID    string `json:"id"`
	OK    bool   `json:"ok"`
	Data  any    `json:"data,omitempty"`
	Error string `json:"error,omitempty"`
}

type ipcPush struct {
	Event string `json:"event"`
	Data  any    `json:"data"`
}

type taggedDaemonEvent struct {
	gen uint64
	ev  DaemonEvent
}

type ipcPeer struct {
	conn *net.UnixConn
	mu   sync.Mutex
	enc  *json.Encoder
}

func (p *ipcPeer) writeJSON(v any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	_ = p.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return p.enc.Encode(v)
}

// LocalIPCServer hosts a 0600 same-UID Unix Domain Socket controlling one resident Daemon.
type LocalIPCServer struct {
	stateDir      string
	identityPath  string
	tokenPath     string
	socketPath    string
	personalStash *PersonalStash
	Desktop       *DesktopManager

	// PersonalWatchInterval is how often the primary CODEX_HOME login files are stat-polled
	// for automatic personal-account detection. Set before Serve.
	PersonalWatchInterval time.Duration

	// UpdateHTTPClient overrides the HTTPS client used for self-update
	// downloads (tests). UpdateLauncher overrides spawning the detached
	// bundle swapper; it receives the swapper's positional arguments.
	UpdateHTTPClient *http.Client
	UpdateLauncher   func(args []string) error
	updating         atomic.Bool

	// opMu serializes all state-changing IPC calls across concurrent UI/peer connections.
	opMu sync.Mutex

	mu                     sync.Mutex
	cfg                    UIConfig
	daemon                 *Daemon
	daemonCancel           context.CancelFunc
	daemonDone             chan struct{}
	identityGen            uint64
	stateRefreshSeq        uint64
	appliedStateRefreshSeq uint64
	connectionState        string
	lastError              string
	desktopHint            bool
	cloudGrants            []store.DeviceGrantView
	swapState              RemoteSwapState
	logs                   []LocalLogEntry
	peers                  map[*ipcPeer]struct{}

	eventCh         chan taggedDaemonEvent
	grantsRefreshCh chan struct{}
	runCtx          context.Context
}

// NewLocalIPCServer initializes the local IPC server sharing stateDir with CLI commands.
func NewLocalIPCServer(stateDir, identityPath, socketPath string, explicitHomes []string) (*LocalIPCServer, error) {
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return nil, err
	}
	_ = os.Chmod(stateDir, 0700)
	if identityPath == "" {
		identityPath = filepath.Join(stateDir, "device.pem")
	}
	if socketPath == "" {
		socketPath = filepath.Join(stateDir, "agent.sock")
	}
	s := &LocalIPCServer{
		stateDir:              stateDir,
		identityPath:          identityPath,
		tokenPath:             filepath.Join(stateDir, "device-token"),
		socketPath:            socketPath,
		personalStash:         NewPersonalStash(stateDir),
		Desktop:               NewDesktopManager(nil),
		PersonalWatchInterval: 2 * time.Second,
		connectionState:       "unenrolled",
		cloudGrants:           []store.DeviceGrantView{},
		peers:                 make(map[*ipcPeer]struct{}),
		eventCh:               make(chan taggedDaemonEvent, 128),
		grantsRefreshCh:       make(chan struct{}, 1),
		cfg: UIConfig{
			ServerURL:      defaultServerURLFromEnv(),
			CAPath:         strings.TrimSpace(os.Getenv("OLIVER_ACCTS_CA")),
			InsecureLocal:  strings.TrimSpace(os.Getenv("OLIVER_ACCTS_INSECURE_LOCAL")) == "1",
			PortalURL:      defaultPortalURLFromEnv(),
			NotifyExpiry:   true,
			BackgroundMode: true,
		},
	}
	s.loadConfig()
	if strings.TrimSpace(s.cfg.ServerURL) == "" {
		s.cfg.ServerURL = defaultServerURLFromEnv()
	}
	if strings.TrimSpace(s.cfg.PortalURL) == "" {
		s.cfg.PortalURL = defaultPortalURLFromEnv()
	}
	if len(explicitHomes) > 0 && len(s.cfg.CodexHomes) == 0 {
		s.cfg.CodexHomes = DiscoverCodexHomes(explicitHomes)
	}
	if len(s.cfg.CodexHomes) == 0 {
		s.cfg.CodexHomes = DiscoverCodexHomes(nil)
	}
	if s.cfg.DeviceName == "" {
		if h, err := os.Hostname(); err == nil {
			s.cfg.DeviceName = h
		}
	}
	s.daemon = s.newDaemon(s.identityGen, s.cfg.ServerURL, nil, "", s.cfg.CodexHomes)
	if s.authModeLocked() != "" {
		s.connectionState = "disconnected"
	}
	return s, nil
}

// newDaemon wires a Daemon to this server's desktop manager, personal stash, and event pump.
func (s *LocalIPCServer) newDaemon(gen uint64, serverURL string, hc *http.Client, bearerToken string, homes []string) *Daemon {
	d := NewDaemon(serverURL, hc, s.stateDir, homes)
	d.Desktop = s.Desktop
	d.BearerToken = bearerToken
	d.PersonalStash = s.personalStash
	d.OnEvent = func(ev DaemonEvent) {
		s.enqueueEvent(gen, ev)
	}
	return d
}

func defaultServerURLFromEnv() string {
	if env := strings.TrimRight(strings.TrimSpace(os.Getenv("OLIVER_ACCTS_SERVER_URL")), "/"); env != "" {
		return env
	}
	return DefaultServerURL
}

// The Customer Portal is served at the server root ("/portal/" redirects there).
func defaultPortalURLFromEnv() string {
	return defaultServerURLFromEnv() + "/"
}

func (s *LocalIPCServer) configPath() string {
	return filepath.Join(s.stateDir, "ui-config.json")
}

func (s *LocalIPCServer) loadConfig() {
	raw, err := readOptionalFile(s.configPath())
	if err != nil || raw == nil {
		return
	}
	_ = json.Unmarshal(raw, &s.cfg)
	// Migrate the legacy portal location to the root portal.
	if base := strings.TrimRight(strings.TrimSpace(s.cfg.ServerURL), "/"); base != "" && s.cfg.PortalURL == base+"/portal/" {
		s.cfg.PortalURL = base + "/"
	}
}

func (s *LocalIPCServer) saveConfigLocked() error {
	raw, err := json.MarshalIndent(s.cfg, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(s.configPath(), raw, 0600)
}

func (s *LocalIPCServer) readDeviceToken() string {
	raw, err := readRegularFile(s.tokenPath)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func (s *LocalIPCServer) authModeLocked() string {
	if strings.TrimSpace(s.cfg.ServerURL) == "" {
		return ""
	}
	if s.readDeviceToken() != "" {
		return "password"
	}
	info := InspectIdentity(s.identityPath)
	if info.Exists && info.Error == "" {
		return "mtls"
	}
	return ""
}

func (s *LocalIPCServer) isEnrolledLocked() bool {
	return s.authModeLocked() != ""
}

func (s *LocalIPCServer) enqueueEvent(gen uint64, ev DaemonEvent) {
	item := taggedDaemonEvent{gen: gen, ev: ev}
	select {
	case s.eventCh <- item:
	default:
		// Never drop terminal/connection state transitions: evict oldest buffered item if full.
		select {
		case <-s.eventCh:
		default:
		}
		select {
		case s.eventCh <- item:
		default:
		}
	}
}

func (s *LocalIPCServer) appendLogLocked(kind, detail string) {
	detail = oauth.SanitizeText(strings.TrimSpace(detail))
	if detail == "" {
		return
	}
	s.logs = append([]LocalLogEntry{{
		At:     time.Now().UTC().Format(time.RFC3339),
		Kind:   kind,
		Detail: detail,
	}}, s.logs...)
	if len(s.logs) > 50 {
		s.logs = s.logs[:50]
	}
}

// Serve acquires the stateDir lock, binds the 0600 UDS, auto-connects if logged in, and serves until ctx cancels.
func (s *LocalIPCServer) Serve(ctx context.Context) error {
	unlock, err := AcquireStateLock(s.stateDir)
	if err != nil {
		return err
	}
	defer unlock()

	s.mu.Lock()
	s.runCtx = ctx
	shouldStart := s.isEnrolledLocked()
	s.mu.Unlock()

	// Capture any pre-existing personal login BEFORE the cloud daemon can push over auth.json.
	watchFP := s.personalFingerprint()
	initial, err := s.syncPersonal()
	if err != nil {
		s.mu.Lock()
		s.appendLogLocked("error", oauth.SanitizeError(err))
		s.mu.Unlock()
	}
	watchKey := personalSyncKey(initial)
	if err != nil {
		watchFP = personalFingerprint{} // Retry on the first watcher tick.
	}

	if err := s.prepareSocketPath(); err != nil {
		return err
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: s.socketPath, Net: "unix"})
	if err != nil {
		return fmt.Errorf("监听本地 IPC 失败: %w", err)
	}
	if err := os.Chmod(s.socketPath, 0600); err != nil {
		ln.Close()
		_ = os.Remove(s.socketPath)
		return err
	}
	defer func() {
		ln.Close()
		_ = os.Remove(s.socketPath)
	}()

	var wg sync.WaitGroup
	wg.Go(func() { s.eventPump(ctx) })
	wg.Go(func() { s.grantsRefreshLoop(ctx) })
	wg.Go(func() { s.personalWatchLoop(ctx, watchFP, watchKey) })
	wg.Go(func() {
		<-ctx.Done()
		ln.Close()
		s.closeAllPeers()
	})

	if shouldStart {
		s.opMu.Lock()
		if err := s.startDaemonLocked(); err != nil {
			s.mu.Lock()
			s.lastError = oauth.SanitizeError(err)
			s.appendLogLocked("error", s.lastError)
			s.mu.Unlock()
		}
		s.opMu.Unlock()
	}

	for {
		conn, err := ln.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			select {
			case <-ctx.Done():
				break
			case <-time.After(50 * time.Millisecond):
			}
			continue
		}
		if err := verifyPeerUID(conn); err != nil {
			log.Printf("rejected local IPC peer: %v", err)
			conn.Close()
			continue
		}
		wg.Go(func() { s.servePeer(ctx, conn) })
	}

	s.closeAllPeers()
	s.opMu.Lock()
	s.stopDaemonLocked()
	if s.Desktop != nil {
		_ = s.Desktop.Flush()
	}
	s.opMu.Unlock()
	wg.Wait()
	return nil
}

func (s *LocalIPCServer) closeAllPeers() {
	s.mu.Lock()
	peers := make([]*ipcPeer, 0, len(s.peers))
	for p := range s.peers {
		peers = append(peers, p)
	}
	s.mu.Unlock()
	for _, p := range peers {
		_ = p.conn.Close()
	}
}

func (s *LocalIPCServer) prepareSocketPath() error {
	info, err := os.Lstat(s.socketPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%s 已存在且不是 Unix Socket", s.socketPath)
	}
	// StateDir lock is already held, so any leftover socket file is stale.
	return os.Remove(s.socketPath)
}

func (s *LocalIPCServer) eventPump(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case item := <-s.eventCh:
			s.handleDaemonEvent(item.gen, item.ev)
		}
	}
}

func (s *LocalIPCServer) triggerGrantsRefresh() {
	select {
	case s.grantsRefreshCh <- struct{}{}:
	default:
	}
}

func (s *LocalIPCServer) grantsRefreshLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.grantsRefreshCh:
			if changed, err := s.refreshCloudGrants(ctx); err == nil && changed {
				s.broadcast(ipcPush{Event: "snapshot", Data: s.Snapshot()})
			}
		}
	}
}

func effectiveSwapState(st RemoteSwapState) RemoteSwapState {
	if st.TenantAccessMode == "" {
		st.TenantAccessMode = store.AccessPoolFree
	}
	return st
}

// applyRemoteProfileLocked merges non-empty profile fields returned by GET /agent/v1/state
// into UIConfig. Missing fields from older servers never clear existing local values, and
// mTLS devices keep their username unset so deviceName remains their primary label.
func (s *LocalIPCServer) applyRemoteProfileLocked(authMode string, remote RemoteDeviceState) bool {
	changed := false
	if id := strings.TrimSpace(remote.DeviceID); id != "" && s.cfg.DeviceID != id {
		s.cfg.DeviceID = id
		changed = true
	}
	if name := strings.TrimSpace(remote.DeviceName); name != "" && s.cfg.DeviceName != name {
		s.cfg.DeviceName = name
		changed = true
	}
	if tenant := strings.TrimSpace(remote.TenantName); tenant != "" && s.cfg.TenantName != tenant {
		s.cfg.TenantName = tenant
		changed = true
	}
	if authMode == "password" {
		if user := strings.TrimSpace(remote.Username); user != "" && s.cfg.Username != user {
			s.cfg.Username = user
			changed = true
		}
	}
	return changed
}

func (s *LocalIPCServer) refreshCloudGrants(ctx context.Context) (bool, error) {
	s.mu.Lock()
	gen := s.identityGen
	s.stateRefreshSeq++
	reqSeq := s.stateRefreshSeq
	srvURL := s.cfg.ServerURL
	authMode := s.authModeLocked()
	var hc *http.Client
	var err error
	if authMode != "" {
		hc, _, err = s.buildClientLocked()
	}
	s.mu.Unlock()
	if authMode == "" || err != nil {
		return false, err
	}
	defer hc.CloseIdleConnections()
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	remote, err := FetchRemoteDeviceState(rctx, srvURL, hc)
	cancel()
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.identityGen != gen || reqSeq < s.appliedStateRefreshSeq || s.connectionState == "revoked" || s.authModeLocked() != authMode {
		return false, nil
	}
	s.appliedStateRefreshSeq = reqSeq
	grantsChanged := !slices.Equal(s.cloudGrants, remote.Grants)
	swapChanged := effectiveSwapState(s.swapState) != effectiveSwapState(remote.RemoteSwapState)
	s.cloudGrants = remote.Grants
	s.swapState = remote.RemoteSwapState
	profileChanged := s.applyRemoteProfileLocked(authMode, remote)
	if profileChanged {
		if err := s.saveConfigLocked(); err != nil {
			log.Printf("保存本地配置失败: %s", oauth.SanitizeError(err))
		}
	}
	return grantsChanged || swapChanged || profileChanged, nil
}

func (s *LocalIPCServer) handleDaemonEvent(gen uint64, ev DaemonEvent) {
	shouldRefreshGrants := false
	broadcastSnapshot := true
	s.mu.Lock()
	if gen != s.identityGen {
		s.mu.Unlock()
		return
	}
	switch ev.Kind {
	case "connection":
		s.connectionState = ev.State
		if ev.State == "online" {
			s.lastError = ""
			shouldRefreshGrants = true
		} else if ev.Detail != "" {
			s.lastError = oauth.SanitizeText(ev.Detail)
		}
	case "cert_expired":
		s.connectionState = "cert_expired"
		s.lastError = "证书已过期"
		s.appendLogLocked("cert_expired", "证书已过期，本地登录未受影响")
	case "revoked":
		s.connectionState = "revoked"
		s.cloudGrants = []store.DeviceGrantView{}
		s.swapState = RemoteSwapState{}
		s.lastError = ev.Detail
		s.appendLogLocked("revoked", ev.Detail)
	case "personal_switch":
		s.appendLogLocked("personal_switch", ev.Detail)
	case "personal_detected":
		s.appendLogLocked("personal", ev.Detail)
	case "offline_wiped":
		s.appendLogLocked("offline_wiped", ev.Detail)
	case "desktop_restarted":
		s.desktopHint = false
		if ev.Detail != "" {
			s.appendLogLocked("desktop", ev.Detail)
		}
	case "desktop_restart_failed":
		s.desktopHint = true
		s.appendLogLocked("desktop", "自动重启桌面端失败，请手动重启")
	case "grant":
		s.appendLogLocked("grant", ev.Detail)
		shouldRefreshGrants = true
	case "grants_updated":
		shouldRefreshGrants = true
		broadcastSnapshot = false
	case "return_progress":
		s.appendLogLocked("return", ev.Detail)
		if ev.Stage == "done" {
			shouldRefreshGrants = true
		}
	}
	s.mu.Unlock()

	if shouldRefreshGrants {
		s.triggerGrantsRefresh()
	}
	s.broadcast(ipcPush{Event: ev.Kind, Data: ev})
	if broadcastSnapshot {
		s.broadcast(ipcPush{Event: "snapshot", Data: s.Snapshot()})
	}
}

func (s *LocalIPCServer) broadcast(msg ipcPush) {
	s.mu.Lock()
	peers := make([]*ipcPeer, 0, len(s.peers))
	for p := range s.peers {
		peers = append(peers, p)
	}
	s.mu.Unlock()
	for _, p := range peers {
		_ = p.writeJSON(msg)
	}
}

func (s *LocalIPCServer) buildClientLocked() (*http.Client, string, error) {
	if tok := s.readDeviceToken(); tok != "" {
		hc, err := NewBearerClient(tok, s.cfg.CAPath)
		return hc, tok, err
	}
	cert, _, err := LoadOrCreateIdentity(s.identityPath, false)
	if err != nil {
		return nil, "", err
	}
	hc, err := NewMTLSClient(cert, s.cfg.CAPath)
	return hc, "", err
}

// startDaemonLocked requires s.opMu to be held.
func (s *LocalIPCServer) startDaemonLocked() error {
	s.stopDaemonLocked()

	s.mu.Lock()
	if s.runCtx == nil || s.runCtx.Err() != nil {
		s.mu.Unlock()
		return errors.New("服务未运行")
	}
	if _, err := ValidateServerURL(s.cfg.ServerURL, s.cfg.InsecureLocal); err != nil {
		s.mu.Unlock()
		return err
	}
	hc, bearerTok, err := s.buildClientLocked()
	if err != nil {
		s.mu.Unlock()
		return err
	}
	homes := DiscoverCodexHomes(s.cfg.CodexHomes)
	gen := s.identityGen
	d := s.newDaemon(gen, s.cfg.ServerURL, hc, bearerTok, homes)
	dctx, cancel := context.WithCancel(s.runCtx)
	done := make(chan struct{})
	s.daemon = d
	s.daemonCancel = cancel
	s.daemonDone = done
	s.connectionState = "connecting"
	s.lastError = ""
	s.mu.Unlock()

	go func() {
		defer close(done)
		if err := d.Run(dctx); err != nil && dctx.Err() == nil {
			s.mu.Lock()
			sameIdentity := s.identityGen == gen
			if sameIdentity {
				if s.connectionState != "cert_expired" && s.connectionState != "revoked" {
					s.connectionState = "disconnected"
				}
				s.lastError = oauth.SanitizeError(err)
			}
			s.mu.Unlock()
			if sameIdentity {
				s.broadcast(ipcPush{Event: "snapshot", Data: s.Snapshot()})
			}
		}
	}()
	return nil
}

// prepareShutdownLocked stops the daemon and parks any Mode B lease into
// offline-park.json before clearing auth.json (never destroying its RT).
// Requires s.opMu to be held.
func (s *LocalIPCServer) prepareShutdownLocked() error {
	s.stopDaemonLocked()
	s.mu.Lock()
	d := s.daemon
	if s.isEnrolledLocked() {
		s.connectionState = "disconnected"
	}
	s.mu.Unlock()
	if d != nil {
		return d.PrepareShutdown()
	}
	if s.Desktop != nil {
		_ = s.Desktop.Flush()
	}
	return nil
}

// stopDaemonLocked requires s.opMu to be held.
func (s *LocalIPCServer) stopDaemonLocked() {
	s.mu.Lock()
	cancel := s.daemonCancel
	done := s.daemonDone
	d := s.daemon
	s.daemonCancel = nil
	s.daemonDone = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
	if d != nil && d.HTTPClient != nil {
		d.HTTPClient.CloseIdleConnections()
	}
}

// runVoluntaryReturnLocked requires s.opMu to be held.
func (s *LocalIPCServer) runVoluntaryReturnLocked(ctx context.Context) error {
	s.mu.Lock()
	gen := s.identityGen
	d := s.daemon
	srvURL := s.cfg.ServerURL
	running := s.daemonCancel != nil
	var hc *http.Client
	var bearerTok string
	var hcErr error
	if !running && s.isEnrolledLocked() {
		hc, bearerTok, hcErr = s.buildClientLocked()
	}
	homes := DiscoverCodexHomes(s.cfg.CodexHomes)
	s.mu.Unlock()

	if d == nil || strings.TrimSpace(srvURL) == "" {
		return errors.New("设备尚未登录")
	}
	if !running {
		if hcErr != nil || hc == nil {
			return errors.New("无法建立服务端连接，无法归还租约")
		}
		defer hc.CloseIdleConnections()
		d = s.newDaemon(gen, srvURL, hc, bearerTok, homes)
	}
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return d.VoluntaryReturn(rctx)
}

// Snapshot builds a sanitized, zero-token snapshot for local UI rendering.
func (s *LocalIPCServer) Snapshot() LocalSnapshot {
	s.mu.Lock()
	cfg := s.cfg
	d := s.daemon
	s.mu.Unlock()

	homes := DiscoverCodexHomes(cfg.CodexHomes)
	w := NewCodexWriter(homes, s.stateDir)
	var st LocalState
	var hasPending, personalSwitch bool
	var retStage string
	if d != nil {
		st, hasPending, personalSwitch, retStage = d.LocalRuntimeInfo()
	}

	// Sync before copying logs so a newly detected personal login appears in the same snapshot.
	personal, _ := s.syncPersonalWith(w, st, hasPending)
	personalSlots, activePersonalID := personal.Slots, personal.ActiveID
	if personalSlots == nil {
		personalSlots = []PersonalSlotMeta{}
	}

	s.mu.Lock()
	connState := s.connectionState
	lastErr := s.lastError
	desktopHint := s.desktopHint
	cloudGrants := append([]store.DeviceGrantView{}, s.cloudGrants...)
	logs := append([]LocalLogEntry{}, s.logs...)
	authMode := s.authModeLocked()
	enrolled := authMode != ""
	swapState := s.swapState
	s.mu.Unlock()
	if !enrolled || swapState.TenantAccessMode == "" {
		swapState = RemoteSwapState{TenantAccessMode: store.AccessPoolFree}
	}
	activeRef := ActiveAccountRef{Source: "none"}
	if activePersonalID != "" {
		activeRef = ActiveAccountRef{Source: "personal", ID: activePersonalID}
	} else if st.GrantID != "" && !personalSwitch && !st.ReturnWiped && !st.OfflineWiped {
		activeRef = ActiveAccountRef{Source: "cloud", ID: st.GrantID}
	}

	homeStatuses := make([]HomeStatus, 0, len(homes))
	for i, h := range homes {
		hs := HomeStatus{Path: h, IsPrimary: i == 0}
		if m, err := ReadMarker(h); err == nil && m.ManagedBy == managedBy {
			hs.MarkerPhase = m.Phase
			hs.MarkerGrantID = m.GrantID
		}
		if _, err := os.Stat(filepath.Join(w.homeStashDir(h), "auth.json.bak")); err == nil {
			hs.HasBackup = true
		}
		homeStatuses = append(homeStatuses, hs)
	}

	appInfo := DetectAppInfo(homes)
	desktopRunning := IsDesktopAppRunning()
	appInfo.DesktopAppRunning = desktopRunning

	return LocalSnapshot{
		Enrolled:         enrolled,
		AuthMode:         authMode,
		ConnectionState:  connState,
		LastError:        lastErr,
		Config:           cfg,
		Identity:         InspectIdentity(s.identityPath),
		Grant:            toGrantSnapshot(st),
		CloudGrants:      cloudGrants,
		PersonalAccounts: personalSlots,
		ActiveAccount:    activeRef,
		HasPendingUpload: hasPending,
		OfflineWiped:     st.OfflineWiped,
		PersonalSwitch:   personalSwitch,
		HasStash:         w.HasStash() || len(personalSlots) > 0,
		ReturnStage:      retStage,
		Homes:            homeStatuses,
		AppInfo:          appInfo,
		DesktopRunning:   desktopRunning,
		DesktopHint:      desktopHint,
		Logs:             logs,
		TenantAccessMode: swapState.TenantAccessMode,
		CanRequestSwap:   swapState.CanRequestSwap,
		PendingSwap:      swapState.PendingSwap,
	}
}

func (s *LocalIPCServer) servePeer(ctx context.Context, conn *net.UnixConn) {
	peer := &ipcPeer{conn: conn, enc: json.NewEncoder(conn)}
	s.mu.Lock()
	if ctx.Err() != nil {
		s.mu.Unlock()
		conn.Close()
		return
	}
	s.peers[peer] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.peers, peer)
		s.mu.Unlock()
		conn.Close()
	}()

	_ = peer.writeJSON(ipcPush{Event: "snapshot", Data: s.Snapshot()})

	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 0, 64*1024), 512*1024)
	for scanner.Scan() {
		if ctx.Err() != nil {
			return
		}
		var req ipcRequest
		if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
			_ = peer.writeJSON(ipcResponse{OK: false, Error: "请求格式无效"})
			continue
		}
		data, err := s.dispatch(ctx, req.Method, req.Params)
		resp := ipcResponse{ID: req.ID, OK: err == nil, Data: data}
		if err != nil {
			resp.Error = oauth.SanitizeError(err)
		}
		if werr := peer.writeJSON(resp); werr != nil {
			return
		}
	}
}

func (s *LocalIPCServer) dispatch(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	switch method {
	case "get_snapshot":
		return s.Snapshot(), nil

	case "check_update":
		return s.checkUpdate(ctx, raw)

	case "apply_update":
		// Downloads run without opMu; only the shutdown hand-off serializes.
		return s.applyUpdate(ctx, raw)

	case "dismiss_desktop_hint":
		s.mu.Lock()
		s.desktopHint = false
		s.mu.Unlock()
		snap := s.Snapshot()
		s.broadcast(ipcPush{Event: "snapshot", Data: snap})
		return snap, nil

	case "export_diagnostics":
		snap := s.Snapshot()
		return map[string]any{
			"exportedAt":        time.Now().UTC().Format(time.RFC3339),
			"os":                runtime.GOOS,
			"arch":              runtime.GOARCH,
			"authMode":          snap.AuthMode,
			"connection":        snap.ConnectionState,
			"lastError":         oauth.SanitizeText(snap.LastError),
			"identity":          snap.Identity,
			"grant":             snap.Grant,
			"cloudGrantCount":   len(snap.CloudGrants),
			"personalSlotCount": len(snap.PersonalAccounts),
			"activeAccount":     snap.ActiveAccount,
			"hasStash":          snap.HasStash,
			"offlineWiped":      snap.OfflineWiped,
			"personalSwitch":    snap.PersonalSwitch,
			"homes":             snap.Homes,
			"appInfo":           snap.AppInfo,
			"logs":              snap.Logs,
		}, nil
	}

	// All state-changing methods are serialized across peers.
	s.opMu.Lock()
	defer s.opMu.Unlock()

	switch method {
	case "login":
		var p struct {
			Username string `json:"username"`
			Password string `json:"password"`
			Name     string `json:"name"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, errors.New("参数格式无效")
		}
		username := strings.TrimSpace(p.Username)
		if username == "" || p.Password == "" {
			return nil, errors.New("请输入账号和密码")
		}
		s.mu.Lock()
		srvURL := strings.TrimRight(strings.TrimSpace(s.cfg.ServerURL), "/")
		if srvURL == "" {
			srvURL = defaultServerURLFromEnv()
		}
		caPath := s.cfg.CAPath
		insecureLocal := s.cfg.InsecureLocal
		homes := DiscoverCodexHomes(s.cfg.CodexHomes)
		name := strings.TrimSpace(p.Name)
		if name == "" {
			name = s.cfg.DeviceName
		}
		if name == "" {
			name, _ = os.Hostname()
		}
		s.mu.Unlock()

		if _, err := ValidateServerURL(srvURL, insecureLocal); err != nil {
			return nil, err
		}
		hc, err := NewBearerClient("", caPath)
		if err != nil {
			return nil, err
		}
		defer hc.CloseIdleConnections()

		rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		devID, tenantName, token, err := Login(rctx, srvURL, hc, username, p.Password, name, homes)
		cancel()
		if err != nil {
			return nil, err
		}

		// Store revocable device token strictly with 0600 permissions.
		if err := atomicWriteFile(s.tokenPath, []byte(token+"\n"), 0600); err != nil {
			return nil, err
		}

		s.mu.Lock()
		s.identityGen++
		s.cfg.ServerURL = srvURL
		s.cfg.DeviceName = name
		s.cfg.Username = strings.ToLower(username)
		s.cfg.DeviceID = devID
		s.cfg.TenantName = tenantName
		s.cfg.CodexHomes = homes
		if strings.TrimSpace(s.cfg.PortalURL) == "" {
			s.cfg.PortalURL = srvURL + "/"
		}
		s.cloudGrants = []store.DeviceGrantView{}
		s.swapState = RemoteSwapState{}
		_ = s.saveConfigLocked()
		s.appendLogLocked("login", fmt.Sprintf("已登录 (%s)", username))
		s.mu.Unlock()

		if err := s.startDaemonLocked(); err != nil {
			return nil, err
		}
		snap := s.Snapshot()
		s.broadcast(ipcPush{Event: "snapshot", Data: snap})
		return snap, nil

	case "logout":
		return s.handleLogoutOrResetLocked(ctx, true)

	case "enroll":
		var p struct {
			ServerURL     string   `json:"serverUrl"`
			CAPath        string   `json:"caPath"`
			Name          string   `json:"name"`
			Code          string   `json:"code"`
			PortalURL     string   `json:"portalUrl"`
			CodexHomes    []string `json:"codexHomes"`
			InsecureLocal bool     `json:"insecureLocal"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, errors.New("参数格式无效")
		}
		p.ServerURL = strings.TrimRight(strings.TrimSpace(p.ServerURL), "/")
		if p.ServerURL == "" {
			p.ServerURL = defaultServerURLFromEnv()
		}
		if _, err := ValidateServerURL(p.ServerURL, p.InsecureLocal); err != nil {
			return nil, err
		}
		code := strings.TrimSpace(p.Code)
		if code == "" {
			return nil, errors.New("请输入注册码")
		}
		name := strings.TrimSpace(p.Name)
		if name == "" {
			name, _ = os.Hostname()
		}
		// If previous device cert was revoked, archive it so enroll creates a fresh Ed25519 identity.
		s.mu.Lock()
		wasRevoked := s.connectionState == "revoked"
		s.mu.Unlock()
		if wasRevoked {
			if _, err := os.Stat(s.identityPath); err == nil {
				_ = os.Rename(s.identityPath, fmt.Sprintf("%s.archived-%d", s.identityPath, time.Now().Unix()))
			}
		}
		cert, _, err := LoadOrCreateIdentity(s.identityPath, true)
		if err != nil {
			return nil, err
		}
		hc, err := NewMTLSClient(cert, strings.TrimSpace(p.CAPath))
		if err != nil {
			return nil, err
		}
		defer hc.CloseIdleConnections()
		s.mu.Lock()
		homes := s.cfg.CodexHomes
		if len(p.CodexHomes) > 0 {
			homes = DiscoverCodexHomes(p.CodexHomes)
		}
		s.mu.Unlock()

		rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		devID, tenantName, err := Enroll(rctx, p.ServerURL, hc, code, name, homes)
		cancel()
		if err != nil {
			return nil, err
		}
		_ = removeFile(s.tokenPath)

		s.mu.Lock()
		s.identityGen++
		s.cfg.ServerURL = p.ServerURL
		s.cfg.CAPath = strings.TrimSpace(p.CAPath)
		s.cfg.DeviceName = name
		s.cfg.Username = ""
		s.cfg.DeviceID = devID
		s.cfg.TenantName = tenantName
		s.cfg.InsecureLocal = p.InsecureLocal
		s.cfg.CodexHomes = homes
		if strings.TrimSpace(p.PortalURL) != "" {
			s.cfg.PortalURL = strings.TrimSpace(p.PortalURL)
		}
		s.cloudGrants = []store.DeviceGrantView{}
		s.swapState = RemoteSwapState{}
		_ = s.saveConfigLocked()
		s.appendLogLocked("enroll", fmt.Sprintf("设备已绑定 (%s)", tenantName))
		s.mu.Unlock()

		if err := s.startDaemonLocked(); err != nil {
			return nil, err
		}
		snap := s.Snapshot()
		s.broadcast(ipcPush{Event: "snapshot", Data: snap})
		return snap, nil

	case "connect":
		if err := s.startDaemonLocked(); err != nil {
			return nil, err
		}
		snap := s.Snapshot()
		s.broadcast(ipcPush{Event: "snapshot", Data: snap})
		return snap, nil

	case "prepare_shutdown":
		if err := s.prepareShutdownLocked(); err != nil {
			return nil, err
		}
		snap := s.Snapshot()
		s.broadcast(ipcPush{Event: "snapshot", Data: snap})
		return snap, nil

	case "disconnect":
		s.stopDaemonLocked()
		s.mu.Lock()
		if s.isEnrolledLocked() {
			s.connectionState = "disconnected"
		}
		s.mu.Unlock()
		snap := s.Snapshot()
		s.broadcast(ipcPush{Event: "snapshot", Data: snap})
		return snap, nil

	case "pull_now":
		s.mu.Lock()
		d := s.daemon
		enrolled := s.isEnrolledLocked()
		s.mu.Unlock()
		if d == nil || !enrolled {
			return nil, errors.New("请先登录")
		}
		if d.TriggerPullNow() {
			changed, _ := s.refreshCloudGrants(ctx)
			snap := s.Snapshot()
			if changed {
				s.broadcast(ipcPush{Event: "snapshot", Data: snap})
			}
			return snap, nil
		}
		if _, err := s.refreshCloudGrants(ctx); err != nil {
			return nil, err
		}
		s.mu.Lock()
		s.appendLogLocked("sync", "已同步远端状态")
		s.mu.Unlock()
		snap := s.Snapshot()
		s.broadcast(ipcPush{Event: "snapshot", Data: snap})
		return snap, nil

	case "switch_account":
		var p struct {
			Source string `json:"source"` // cloud | personal
			ID     string `json:"id"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, errors.New("参数格式无效")
		}
		p.Source = strings.TrimSpace(p.Source)
		p.ID = strings.TrimSpace(p.ID)
		if (p.Source != "cloud" && p.Source != "personal") || p.ID == "" {
			return nil, errors.New("请指定有效的目标账号")
		}

		s.mu.Lock()
		d := s.daemon
		srvURL := s.cfg.ServerURL
		enrolled := s.isEnrolledLocked()
		homes := DiscoverCodexHomes(s.cfg.CodexHomes)
		s.mu.Unlock()
		if d == nil {
			return nil, errors.New("服务未就绪")
		}
		w := NewCodexWriter(homes, s.stateDir)
		cur, hasPending, _, _ := d.LocalRuntimeInfo()

		// Step 0: Pre-validate target BEFORE returning any active Mode B lease!
		switch p.Source {
		case "personal":
			if !s.personalStash.HasSlot(w, p.ID) {
				return nil, errors.New("目标本机账号不存在")
			}
		case "cloud":
			if !enrolled || srvURL == "" {
				return nil, errors.New("请先登录")
			}
			if cur.Mode == store.GrantLease && cur.GrantID == p.ID && !cur.Returning {
				return s.Snapshot(), nil
			}
			s.mu.Lock()
			preHC, _, err := s.buildClientLocked()
			s.mu.Unlock()
			if err != nil {
				return nil, err
			}
			rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			remoteGrants, gErr := FetchRemoteGrants(rctx, srvURL, preHC)
			cancel()
			preHC.CloseIdleConnections()
			if gErr != nil {
				return nil, fmt.Errorf("检查目标云端账号失败: %w", gErr)
			}
			s.mu.Lock()
			s.cloudGrants = remoteGrants
			s.mu.Unlock()
			foundValid := false
			for _, g := range remoteGrants {
				if g.ID == p.ID && g.Kind == store.GrantShare && (g.Status == store.GrantStatusStandby || g.Status == store.GrantStatusActive) {
					foundValid = true
					break
				}
			}
			if !foundValid {
				return nil, errors.New("目标云端账号不可用或已失效")
			}
		}

		// Step 1: Never leave an active/returning Mode B lease without completing two-phase return first.
		if (cur.Mode == store.GrantLease && cur.GrantID != "") || hasPending {
			if p.Source == "cloud" && p.ID == cur.GrantID && !cur.Returning && !hasPending {
				return s.Snapshot(), nil
			}
			if err := s.runVoluntaryReturnLocked(ctx); err != nil {
				snap := s.Snapshot()
				s.broadcast(ipcPush{Event: "snapshot", Data: snap})
				return nil, fmt.Errorf("归还当前独占租约失败，已中止切换: %w", err)
			}
			cur, hasPending, _, _ = d.LocalRuntimeInfo()
		}

		// Step 2: Execute target switch cleanly.
		switch p.Source {
		case "cloud":
			// Preserve any live unmanaged personal login before cloud takeover.
			_, _ = s.syncPersonalWith(w, cur, hasPending)
			if err := d.SetPausedCloud(false); err != nil {
				return nil, err
			}

			s.mu.Lock()
			hc, _, err := s.buildClientLocked()
			s.mu.Unlock()
			if err != nil {
				return nil, err
			}
			defer hc.CloseIdleConnections()

			rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			activeID, pushed, grants, err := SwitchRemoteGrant(rctx, srvURL, hc, p.ID)
			cancel()
			if err != nil {
				return nil, err
			}
			s.mu.Lock()
			s.cloudGrants = grants
			s.mu.Unlock()

			if activeID != p.ID {
				return nil, errors.New("服务端未激活目标账号，请重试")
			}
			applied := false
			dl := time.Now().Add(4 * time.Second)
			for time.Now().Before(dl) {
				if d.CurrentState().GrantID == p.ID {
					applied = true
					break
				}
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(30 * time.Millisecond):
				}
			}
			if !applied {
				snap := s.Snapshot()
				s.broadcast(ipcPush{Event: "snapshot", Data: snap})
				if !pushed {
					return nil, errors.New("服务端已切换，设备当前离线，上线后将自动同步")
				}
				return nil, errors.New("服务端已切换，但本地尚未收到推送，请稍后刷新")
			}

			s.mu.Lock()
			s.appendLogLocked("switch", "已切换至云端账号")
			s.mu.Unlock()

		case "personal":
			pausedRemote := true
			if enrolled && srvURL != "" && cur.GrantID != "" && cur.Mode == store.GrantShare {
				pausedRemote = false
				s.mu.Lock()
				hc, _, hcErr := s.buildClientLocked()
				s.mu.Unlock()
				if hcErr == nil {
					rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
					_, _, grants, swErr := SwitchRemoteGrant(rctx, srvURL, hc, "")
					cancel()
					hc.CloseIdleConnections()
					if swErr == nil {
						pausedRemote = true
						s.mu.Lock()
						s.cloudGrants = grants
						s.mu.Unlock()
					} else if strings.Contains(swErr.Error(), "独占租约") {
						// A concurrent Mode B lease arrived while pausing: abort immediately!
						return nil, swErr
					}
				}
			}
			// Atomically verify on actor that no Mode B lease arrived concurrently, stop running
			// desktop apps, clear Mode A share state, write personal slot, and relaunch desktop apps.
			meta, err := d.SwitchToPersonal(s.personalStash, w, p.ID, !pausedRemote)
			if err != nil {
				return nil, err
			}
			label := meta.Email
			if label == "" {
				label = "本机账号"
			}
			s.mu.Lock()
			s.appendLogLocked("switch", fmt.Sprintf("已切换至本机账号 (%s)", label))
			s.mu.Unlock()
		}

		snap := s.Snapshot()
		s.broadcast(ipcPush{Event: "snapshot", Data: snap})
		return snap, nil

	case "remove_personal_slot":
		var p struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, errors.New("参数格式无效")
		}
		s.mu.Lock()
		d := s.daemon
		homes := DiscoverCodexHomes(s.cfg.CodexHomes)
		s.mu.Unlock()
		var cur LocalState
		var hasPending bool
		if d != nil {
			cur, hasPending, _, _ = d.LocalRuntimeInfo()
		}
		w := NewCodexWriter(homes, s.stateDir)
		if err := s.personalStash.RemoveSlot(w, p.ID, cur, hasPending); err != nil {
			return nil, err
		}
		s.mu.Lock()
		s.appendLogLocked("personal", "已移除本机账号")
		s.mu.Unlock()
		snap := s.Snapshot()
		s.broadcast(ipcPush{Event: "snapshot", Data: snap})
		return snap, nil

	case "request_swap":
		return s.handleRequestSwap(ctx, raw)

	case "voluntary_return":
		err := s.runVoluntaryReturnLocked(ctx)
		if err == nil {
			_, _ = s.refreshCloudGrants(ctx)
		}
		snap := s.Snapshot()
		s.broadcast(ipcPush{Event: "snapshot", Data: snap})
		if err != nil {
			return nil, err
		}
		return snap, nil

	case "renew_cert":
		// Stop old daemon FIRST so old cert cannot race a 401 revocation wipe while renewing.
		s.stopDaemonLocked()
		s.mu.Lock()
		srvURL := s.cfg.ServerURL
		cert, _, err := LoadOrCreateIdentity(s.identityPath, false)
		caPath := s.cfg.CAPath
		s.mu.Unlock()
		if err != nil || srvURL == "" {
			return nil, errors.New("无法加载当前设备证书")
		}
		hc, err := NewMTLSClient(cert, caPath)
		if err != nil {
			return nil, err
		}
		defer hc.CloseIdleConnections()

		rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		newFP, err := RenewIdentity(rctx, srvURL, hc, s.identityPath)
		cancel()
		if err != nil {
			_ = s.startDaemonLocked()
			return nil, err
		}
		s.mu.Lock()
		s.identityGen++
		s.appendLogLocked("renew", "设备证书已续期")
		s.mu.Unlock()
		if err := s.startDaemonLocked(); err != nil {
			return nil, err
		}
		snap := s.Snapshot()
		s.broadcast(ipcPush{Event: "snapshot", Data: snap})
		return map[string]any{"fingerprint": newFP, "snapshot": snap}, nil

	case "restore_personal":
		s.mu.Lock()
		d := s.daemon
		srvURL := s.cfg.ServerURL
		enrolled := s.isEnrolledLocked()
		s.mu.Unlock()
		if d == nil {
			return nil, errors.New("服务未就绪")
		}
		cur, hasPending, _, _ := d.LocalRuntimeInfo()
		if (cur.Mode == store.GrantLease && cur.GrantID != "") || hasPending {
			return nil, errors.New("当前为独占租约，请先归还以确保凭据不丢失")
		}
		pausedRemote := true
		if enrolled && srvURL != "" && cur.GrantID != "" && cur.Mode == store.GrantShare {
			pausedRemote = false
			s.mu.Lock()
			hc, _, hcErr := s.buildClientLocked()
			s.mu.Unlock()
			if hcErr == nil {
				rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				_, _, grants, swErr := SwitchRemoteGrant(rctx, srvURL, hc, "")
				cancel()
				hc.CloseIdleConnections()
				if swErr == nil {
					pausedRemote = true
					s.mu.Lock()
					s.cloudGrants = grants
					s.mu.Unlock()
				} else if strings.Contains(swErr.Error(), "独占租约") {
					return nil, swErr
				}
			}
		}
		restored, err := d.RestoreLocalForExpected(cur.GrantID, !pausedRemote)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		if restored {
			s.appendLogLocked("restore", "已退出托管并恢复原登录")
		} else {
			s.appendLogLocked("restore", "无托管记录，未改动现有登录")
		}
		s.mu.Unlock()
		snap := s.Snapshot()
		s.broadcast(ipcPush{Event: "snapshot", Data: snap})
		return map[string]any{"restored": restored, "snapshot": snap}, nil

	case "update_codex_homes":
		var p struct {
			Homes []string `json:"homes"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, errors.New("参数格式无效")
		}
		homes := DiscoverCodexHomes(p.Homes)
		if len(homes) == 0 {
			return nil, errors.New("至少保留一个有效目录")
		}
		s.mu.Lock()
		d := s.daemon
		oldHomes := DiscoverCodexHomes(s.cfg.CodexHomes)
		wasRunning := s.daemonCancel != nil
		s.mu.Unlock()

		var cur LocalState
		var hasPending bool
		if d != nil {
			cur, hasPending, _, _ = d.LocalRuntimeInfo()
		}
		if ((cur.Mode == store.GrantLease && cur.GrantID != "") || hasPending) &&
			len(oldHomes) > 0 && oldHomes[0] != homes[0] {
			return nil, errors.New("当前存在独占租约，请先归还后再修改主目录")
		}
		// Restore any removed secondary homes that still hold managed Mode A credentials.
		for _, oldH := range oldHomes {
			if !slices.Contains(homes, oldH) {
				if m, err := ReadMarker(oldH); err == nil && m.ManagedBy == managedBy {
					wOld := NewCodexWriter([]string{oldH}, s.stateDir)
					if _, rErr := wOld.WipeAndRestoreForGrant(m.GrantID); rErr != nil {
						return nil, fmt.Errorf("恢复已移除目录失败 (%s): %w", oldH, rErr)
					}
				}
			}
		}

		s.mu.Lock()
		prevHomes := append([]string{}, s.cfg.CodexHomes...)
		s.cfg.CodexHomes = homes
		err := s.saveConfigLocked()
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
		if wasRunning {
			if err := s.startDaemonLocked(); err != nil {
				s.mu.Lock()
				s.cfg.CodexHomes = prevHomes
				_ = s.saveConfigLocked()
				s.mu.Unlock()
				return nil, err
			}
		} else {
			s.mu.Lock()
			s.daemon = s.newDaemon(s.identityGen, s.cfg.ServerURL, nil, "", homes)
			s.mu.Unlock()
		}
		snap := s.Snapshot()
		s.broadcast(ipcPush{Event: "snapshot", Data: snap})
		return snap, nil

	case "update_preferences":
		var p struct {
			NotifyExpiry   *bool   `json:"notifyExpiry"`
			BackgroundMode *bool   `json:"backgroundMode"`
			PortalURL      *string `json:"portalUrl"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, errors.New("参数格式无效")
		}
		s.mu.Lock()
		if p.NotifyExpiry != nil {
			s.cfg.NotifyExpiry = *p.NotifyExpiry
		}
		if p.BackgroundMode != nil {
			s.cfg.BackgroundMode = *p.BackgroundMode
		}
		if p.PortalURL != nil {
			s.cfg.PortalURL = strings.TrimSpace(*p.PortalURL)
		}
		err := s.saveConfigLocked()
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
		snap := s.Snapshot()
		s.broadcast(ipcPush{Event: "snapshot", Data: snap})
		return snap, nil

	case "reset_identity":
		return s.handleLogoutOrResetLocked(ctx, false)

	default:
		return nil, fmt.Errorf("未知操作: %s", method)
	}
}

// handleLogoutOrResetLocked requires s.opMu to be held.
// Refuses to destroy an unreturned Mode B lease unless the device was already confirmed revoked.
func (s *LocalIPCServer) handleLogoutOrResetLocked(ctx context.Context, isLogout bool) (any, error) {
	s.mu.Lock()
	d := s.daemon
	srvURL := s.cfg.ServerURL
	connState := s.connectionState
	enrolled := s.isEnrolledLocked()
	s.mu.Unlock()

	if d != nil {
		cur, hasPending, _, _ := d.LocalRuntimeInfo()
		if connState != "revoked" && ((cur.Mode == store.GrantLease && cur.GrantID != "") || hasPending) {
			return nil, errors.New("当前存在未归还的独占租约，请先归还后再退出登录")
		}
	}

	// Best-effort remote logout to free device quota slot on server before clearing local credentials.
	if enrolled && srvURL != "" && connState != "revoked" {
		s.mu.Lock()
		hc, _, hcErr := s.buildClientLocked()
		s.mu.Unlock()
		if hcErr == nil {
			rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			loErr := Logout(rctx, srvURL, hc)
			cancel()
			hc.CloseIdleConnections()
			if loErr != nil && strings.Contains(loErr.Error(), "独占租约") {
				return nil, loErr
			}
		}
	}

	s.stopDaemonLocked()
	if d != nil {
		stNow, _, _, _ := d.LocalRuntimeInfo()
		var wipeErr error
		if stNow.OfflineWiped {
			_, wipeErr = d.Writer.WipeAndRestore()
		} else {
			wipeErr = d.desktopRun(false, func() error {
				_, wErr := d.Writer.WipeAndRestore()
				return wErr
			})
		}
		if wipeErr != nil {
			return nil, fmt.Errorf("恢复本地登录失败: %w", wipeErr)
		}
		if err := d.ClearLocalState(); err != nil {
			return nil, err
		}
	}
	if err := removeFile(s.tokenPath); err != nil {
		return nil, err
	}
	if _, err := os.Stat(s.identityPath); err == nil {
		archived := fmt.Sprintf("%s.archived-%d", s.identityPath, time.Now().Unix())
		if err := os.Rename(s.identityPath, archived); err != nil {
			return nil, err
		}
	}
	_ = removeFile(s.identityPath + ".pending")

	s.mu.Lock()
	s.identityGen++
	s.cfg.DeviceID = ""
	s.cfg.TenantName = ""
	s.cfg.Username = ""
	s.cloudGrants = []store.DeviceGrantView{}
	s.swapState = RemoteSwapState{}
	s.connectionState = "unenrolled"
	s.lastError = ""
	if err := s.saveConfigLocked(); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if isLogout {
		s.appendLogLocked("logout", "已退出登录")
	} else {
		s.appendLogLocked("reset", "已解除当前设备绑定")
	}
	s.mu.Unlock()
	snap := s.Snapshot()
	s.broadcast(ipcPush{Event: "snapshot", Data: snap})
	return snap, nil
}
