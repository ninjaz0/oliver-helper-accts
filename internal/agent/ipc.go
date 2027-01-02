package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"

	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agentusage"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// DefaultServerURL is the built-in Control Plane endpoint for the macOS desktop client.
var DefaultServerURL = "https://accts.nevas.dev"

// UIConfig stores non-sensitive desktop client preferences in <stateDir>/ui-config.json (0600).
type UIConfig struct {
	BindingID             string   `json:"bindingId,omitempty"`
	ReportServerURL       string   `json:"reportServerUrl,omitempty"`
	UsageLegacyEstimation bool     `json:"usageLegacyEstimation,omitempty"`
	UsageDedicatedHomes   []string `json:"usageDedicatedHomes,omitempty"`
	TenantID              string   `json:"tenantId,omitempty"`
	ServerURL             string   `json:"serverUrl"`
	CAPath                string   `json:"caPath,omitempty"`
	DeviceName            string   `json:"deviceName,omitempty"`
	Username              string   `json:"username,omitempty"`
	TenantName            string   `json:"tenantName,omitempty"`
	DeviceID              string   `json:"deviceId,omitempty"`
	PortalURL             string   `json:"portalUrl,omitempty"`
	CodexHomes            []string `json:"codexHomes,omitempty"`
	InsecureLocal         bool     `json:"insecureLocal,omitempty"`
	AutoSendCrashReports  bool     `json:"autoSendCrashReports"`
	NotifyExpiry          bool     `json:"notifyExpiry"`
	QuotaRemindersOff     bool     `json:"quotaRemindersOff"`
	BackgroundMode        bool     `json:"backgroundMode"`
	Theme                 string   `json:"theme,omitempty"` // "" | "system" | "light" | "dark"
}

// GrantSnapshot is the whitelisted, non-sensitive grant view exposed to local UI clients.
// Deliberately excludes LastRTHash and all credential-derived fields.
type GrantSnapshot struct {
	DeviceSeq        int64  `json:"deviceSeq,omitempty"`
	GrantID          string `json:"grantId"`
	AccountID        string `json:"accountId"`
	Mode             string `json:"mode"` // share | lease
	Generation       int64  `json:"generation"`
	Email            string `json:"email"`
	PlanType         string `json:"planType"`
	ATExpiresAt      string `json:"atExpiresAt"`
	EndsAt           string `json:"endsAt"` // Last delivery cutoff. Use CurrentGrantExpiry for reminders.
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
		DeviceSeq:        st.DeviceSeq,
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

// LocalSnapshot is the complete non-sensitive state pushed to local desktop UI clients.
// Never contains access_token, refresh_token, id_token, token hashes, device tokens, or private keys.
type LocalSnapshot struct {
	Bulletins       *Bulletins  `json:"bulletins,omitempty"`
	CLIProbeStatus  string      `json:"cliProbeStatus,omitempty"`
	DesktopUnknown  bool        `json:"-"` // nobody could say whether ChatGPT is installed
	InventoryAt     string      `json:"inventoryAt,omitempty"`
	Version         string      `json:"version"`
	HomesVersion    string      `json:"homesVersion"`
	Exit            *ExitStatus `json:"exit,omitempty"`
	InventoryStatus string      `json:"inventoryStatus"`
	BindingStatus   string      `json:"bindingStatus"`
	ServerConfirmed bool        `json:"serverConfirmed"`

	*store.ExclusiveState
	QuotaSessionAt int64 `json:"quotaSessionAt,omitempty"` // first online card sync, server milliseconds
	// Shop: this user can buy here. RenewOrders maps cards to the orders that
	// can be renewed.
	Shop             bool                       `json:"shop,omitempty"`
	RenewOrders      map[string]string          `json:"renewOrders,omitempty"`
	SigninWaits      []string                   `json:"signinWaits,omitempty"` // cards that somebody has signed in to, and the server has not heard of it
	Usage            *agentusage.StatusSnapshot `json:"usage,omitempty"`
	Budgets          []RemoteBudget             `json:"budgets,omitempty"`
	Lifecycle        LifecycleSnapshot          `json:"lifecycle"`
	SchemaVersion    int                        `json:"schemaVersion"`
	Enrolled         bool                       `json:"enrolled"`
	AuthMode         string                     `json:"authMode"`        // "" | password
	ConnectionState  string                     `json:"connectionState"` // unenrolled | disconnected | connecting | online | reconnecting | cert_expired | revoked | login_required
	LastError        string                     `json:"lastError,omitempty"`
	Config           UIConfig                   `json:"config"`
	Grant            GrantSnapshot              `json:"grant"`
	CloudGrants      []store.DeviceGrantView    `json:"cloudGrants"`
	CloudListHint    string                     `json:"cloudListHint,omitempty"`
	PersonalAccounts []PersonalSlotMeta         `json:"personalAccounts"`
	ActiveAccount    ActiveAccountRef           `json:"activeAccount"`
	HasPendingUpload bool                       `json:"hasPendingUpload"`
	OfflineWiped     bool                       `json:"offlineWiped"`
	PersonalSwitch   bool                       `json:"personalSwitch"`
	HasStash         bool                       `json:"hasStash"`
	ReturnStage      string                     `json:"returnStage,omitempty"` // "" | uploading | wiping | confirming | done | failed
	Homes            []HomeStatus               `json:"homes"`
	AppInfo          store.AppInfo              `json:"appInfo"`
	DesktopRunning   bool                       `json:"desktopRunning"`
	Logs             []LocalLogEntry            `json:"logs"`
	TenantAccessMode string                     `json:"tenantAccessMode"` // single | pool_free | pool_managed
	CanRequestSwap   bool                       `json:"canRequestSwap"`
	PendingSwap      bool                       `json:"pendingSwap"`
	View             SnapshotView               `json:"view"`

	UsageCheckPending bool `json:"usageCheckPending,omitempty"`
	// ClientUpdate is what the server wants this computer to run, nil if it has
	// not said anything.
	ClientUpdate *UpdatePolicy `json:"clientUpdate,omitempty"`
	// Address is nil while nothing recent is known.
	Address *AddressQuality `json:"address,omitempty"`
	Pause   *AddressPause   `json:"pause,omitempty"`
	// SigninPause is why the server refuses a sign-in here. Nothing is paused.
	SigninPause *AddressPause `json:"signinPause,omitempty"`
	// AddressUntil is a local deadline in Unix milliseconds, also for cached windows.
	AddressUntil int64 `json:"addressUntil,omitempty"`
	// PauseOver: the login may come back and has not yet.
	PauseOver bool `json:"pauseOver,omitempty"`
	// UpdateLocked: the shell has ended hosting until the update.
	UpdateLocked bool `json:"updateLocked,omitempty"`
}

// LocalIPCServer hosts a 0600 same-UID Unix Domain Socket controlling one resident Daemon.
// It is a thin transport wrapper around Core: every exported Core field and method
// (Desktop, PersonalWatchInterval, Snapshot, Call,
// Subscribe, Ready) is promoted through the embedded *Core.
type LocalIPCServer struct {
	*Core
	socketPath string
}

func (s *LocalIPCServer) HasViewers() bool { return s.viewers.Load() > 0 }

// NewLocalIPCServer initializes the local IPC server for stateDir.
func NewLocalIPCServer(stateDir, socketPath string, explicitHomes []string) (*LocalIPCServer, error) {
	c, err := NewCore(stateDir, explicitHomes)
	if err != nil {
		return nil, err
	}
	if socketPath == "" {
		socketPath = DefaultSocketPath(stateDir)
	}
	c.HostMode = "background"
	return &LocalIPCServer{Core: c, socketPath: socketPath}, nil
}

// SocketPath returns the Unix socket path this server binds.
func (s *LocalIPCServer) SocketPath() string { return s.socketPath }

// newDaemon wires a Daemon to this core's desktop manager, personal stash, and event pump.
func (c *Core) newDaemon(gen, run uint64, serverURL string, hc *http.Client, bearerToken string, homes []string) *Daemon {
	d := NewDaemon(serverURL, hc, c.stateDir, homes)
	d.Writer.beforeWrite = c.beforeWrite
	d.Now = c.Now
	d.pullV2 = make(chan struct{}, 1)
	d.BearerToken = bearerToken
	d.PersonalStash = c.personalStash
	d.OnEvent = func(ev DaemonEvent) {
		c.enqueueEvent(gen, run, ev)
	}
	return d
}

func defaultServerURLFromEnv() string {
	if env := strings.TrimRight(strings.TrimSpace(os.Getenv("OLIVER_ACCTS_SERVER_URL")), "/"); env != "" {
		return env
	}
	return DefaultServerURL
}

// The Customer Portal is served at the server root.
func defaultPortalURLFromEnv() string {
	if base := defaultServerURLFromEnv(); base != "" {
		return base + "/"
	}
	return ""
}

func (c *Core) configPath() string {
	return filepath.Join(c.stateDir, "ui-config.json")
}

func (c *Core) loadConfig() error {
	return c.readConfig(false)
}

// Only the writer reloading under the state lock may persist the migration.
// Observers and startup previews still need the corrected URL in memory.
func (c *Core) readConfig(persistPortal bool) error {
	// A preceding writer may have removed fields (in particular on logout).
	// Decode onto defaults, never onto the pre-lock snapshot.
	c.cfg = c.configDefaults
	c.cfg.CodexHomes = slices.Clone(c.configDefaults.CodexHomes)
	raw, err := readOptionalFile(c.configPath())
	c.unconfirmedServer = err != nil || raw != nil || strings.TrimSpace(c.cfg.ServerURL) == ""
	if err != nil || raw == nil {
		return err
	}
	// A partially decoded file must not change consent or the destination.
	next := c.cfg
	next.ServerURL = ""
	next.PortalURL = ""
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &next) != nil {
		return errors.New(badState)
	}
	c.cfg = next
	c.unconfirmedServer = strings.TrimSpace(c.cfg.ServerURL) == ""
	if c.unconfirmedServer {
		if c.readDeviceToken() != "" {
			return errors.New(badState)
		}
		c.cfg.ServerURL = c.configDefaults.ServerURL
	}
	base := strings.TrimRight(strings.TrimSpace(c.cfg.ServerURL), "/")
	portal := strings.TrimSpace(c.cfg.PortalURL)
	if portal == "" && base != "" {
		c.cfg.PortalURL = base + "/"
	} else if !c.unconfirmedServer && base != "" && (portal == base+"/portal/" || portal == "/portal/") {
		c.cfg.PortalURL = base + "/"
		if persistPortal {
			// Keep unknown preferences and do not write defaults into the file.
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(raw, &fields); err != nil {
				return err
			}
			fields["portalUrl"], _ = json.Marshal(c.cfg.PortalURL)
			updated, err := json.MarshalIndent(fields, "", "  ")
			if err != nil {
				return err
			}
			if err := atomicWriteFile(c.configPath(), updated, 0600); err != nil {
				return err
			}
		}
	}
	if len(c.cfg.CodexHomes) == 0 {
		c.cfg.CodexHomes = slices.Clone(c.configDefaults.CodexHomes)
	}
	c.cfg.CodexHomes = DiscoverCodexHomes(c.cfg.CodexHomes)
	c.cfg.UsageDedicatedHomes = dedicatedSubset(c.cfg.UsageDedicatedHomes, c.cfg.CodexHomes)
	if c.cfg.DeviceName == "" {
		c.cfg.DeviceName = c.configDefaults.DeviceName
	}
	return nil
}

func (c *Core) saveConfigLocked() error {
	raw, err := json.MarshalIndent(c.cfg, "", "  ")
	if err != nil {
		return err
	}
	if err = atomicWriteFile(c.configPath(), raw, 0600); err == nil {
		c.unconfirmedServer = strings.TrimSpace(c.cfg.ServerURL) == ""
	}
	return err
}

func (c *Core) readDeviceToken() string {
	raw, err := readRegularFile(c.tokenPath)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func (c *Core) authModeLocked() string {
	if c.unconfirmedServer || strings.TrimSpace(c.cfg.ServerURL) == "" {
		return ""
	}
	if c.readDeviceToken() != "" {
		return "password"
	}
	return ""
}

func (c *Core) isEnrolledLocked() bool {
	return c.authModeLocked() != ""
}

// Re-check at upload time. A saved login can still exist after the device
// state endpoint has rejected it. Keep state refresh available for recovery.
func (c *Core) canAuthenticateUploadLocked() bool {
	return !c.unconfirmedServer && c.connectionState != "login_required" &&
		c.connectionState != "revoked" && c.connectionState != "cert_expired"
}

func (c *Core) enqueueEvent(gen, run uint64, ev DaemonEvent) {
	item := taggedDaemonEvent{gen: gen, run: run, ev: ev}
	select {
	case c.eventCh <- item:
	default:
		// Never drop terminal/connection state transitions: evict oldest buffered item if full.
		select {
		case <-c.eventCh:
		default:
		}
		select {
		case c.eventCh <- item:
		default:
		}
	}
}

func (c *Core) appendLogLocked(kind, detail string) {
	detail = localDiagnostic(strings.TrimSpace(detail))
	if detail == "" {
		return
	}
	level := "INFO"
	if kind == "error" {
		level = "ERROR"
	}
	_ = ProcessLog(c.stateDir, "agent").Line(level, kind, detail)
	c.logs = append([]LocalLogEntry{{
		At:     time.Now().UTC().Format(time.RFC3339),
		Kind:   kind,
		Detail: detail,
	}}, c.logs...)
	if len(c.logs) > 50 {
		c.logs = c.logs[:50]
	}
}

func (c *Core) eventPump(ctx context.Context) {
	// The collector is created once before starting this run's pump.
	usageChanges := c.usage.Changes()
	for {
		select {
		case <-ctx.Done():
			return
		case item := <-c.eventCh:
			c.handleDaemonEvent(item.gen, item.run, item.ev)
		case <-usageChanges:
			c.emit("snapshot", c.desktopSnapshot(c.DesktopRunning()))
		}
	}
}

func (c *Core) triggerGrantsRefresh() {
	select {
	case c.grantsRefreshCh <- struct{}{}:
	default:
	}
}

// ClientPresenceInterval leaves room for a missed poll within the portal's
// 45-second online window. An active stream already sends heartbeats.
const ClientPresenceInterval = 15 * time.Second

// A bounded display-only report, never a heartbeat or proof of return.
func (c *Core) localExecutionState() string {
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	if c.invalidLife {
		return ""
	}
	if len(c.life.Conflicts) > 0 {
		return "conflict"
	}
	switch c.desk.phase {
	case "cleanup", "waiting_cleanup":
		return "cleanup"
	case "install", "waiting_install", "personal", "waiting_personal":
		return "switching"
	}
	if c.life.Op != nil {
		return "unconfirmed"
	}
	c.mu.Lock()
	d := c.daemon
	c.mu.Unlock()
	if d == nil {
		return ""
	}
	st := d.CurrentState()
	if st.GrantID == "" || st.OfflineWiped || st.ReturnWiped {
		return "clean"
	}
	return "installed"
}
func (c *Core) refreshIdlePresence() {
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.invalidLife && !c.upgradeRequired &&
		(c.connectionState == "disconnected" || c.connectionState == "reconnecting" || c.connectionState == "login_required") && c.isEnrolledLocked() {
		c.triggerGrantsRefresh()
	}
}

func (c *Core) grantsRefreshLoop(ctx context.Context) {
	ticker := time.NewTicker(ClientPresenceInterval)
	defer ticker.Stop()
	kept := time.NewTicker(c.KeptReturnInterval)
	defer kept.Stop()
	retry := false
	var soon <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-soon:
			soon = nil
			c.triggerGrantsRefresh()
		case <-ticker.C:
			c.expireUpdateLock()
			c.refreshIdlePresence()
			// The stream does not tell when the address of this computer gets
			// another quality, or whether there is one to show at all.
			c.lifeMu.Lock()
			waitingCleanup := c.desk.phase == "waiting_cleanup" && c.life.TargetGrant != nil
			c.lifeMu.Unlock()
			c.mu.Lock()
			if c.connectionState == "cert_expired" || c.connectionState == "revoked" {
				c.cards.nudge() // A previous attempt to confirm revocation may have failed.
			}
			if waitingCleanup || c.connectionState == "online" {
				c.triggerGrantsRefresh()
			}
			c.mu.Unlock()
		case <-kept.C:
			c.lifeMu.Lock()
			c.returnKept()
			c.lifeMu.Unlock()
		case epoch := <-c.returnRequests:
			// The stream cannot join itself. Retry on the serialized command
			// path after the restricted connection has been retired.
			c.opMu.Lock()
			c.lifeMu.Lock()
			current := epoch == c.life.Epoch && c.life.PendingReturn != nil && c.desk.phase != "waiting_cleanup" && c.life.Op == nil
			c.lifeMu.Unlock()
			if current && ctx.Err() == nil {
				_, _ = c.stopHosting(ctx, "", "", true)
			}
			c.opMu.Unlock()
		case <-c.grantsRefreshCh:
			changed, read, err := c.readCloudGrants(ctx)
			retry = err != nil
			soon = nil
			c.mu.Lock()
			if q := c.addressLocked(); !retry && c.connectionState == "online" && q != nil && q.Soon {
				soon = time.After(addressSoon)
			}
			c.mu.Unlock()
			if read.answer == grantsRefused {
				c.lifeMu.Lock()
				pending := c.life.PendingReturn != nil || len(c.life.Conflicts) != 0 ||
					c.desk.phase == "waiting_install" || c.desk.phase == "waiting_cleanup"
				c.lifeMu.Unlock()
				if pending {
					c.opMu.Lock()
					c.settleRevoked(ctx)
					c.opMu.Unlock()
					changed = true
				}
			}
			if c.escalateWaitingCleanup(ctx, read) || c.keepWaitingLogin(ctx, read) {
				changed = true
			}
			if !retry {
				c.followExclusive(ctx)
				c.followMoved(ctx)
				c.resumeBudget(ctx)
				c.acknowledgeBudgetCleanup(ctx)
				c.postUpdateOutcome(ctx)
			}
			if changed {
				c.emit("snapshot", c.Snapshot())
			}
		}
	}
}

func (c *Core) supersedeGrantReadsLocked() {
	c.stateRefreshSeq++
	c.appliedStateRefreshSeq = c.stateRefreshSeq
	// A pre-wipe state read cannot confirm availability or cancel a new
	// wait. Require a subsequent accepted response for either decision.
	c.budgetStateFresh = false
}

// A matched stream event can retire a row before the next GET completes.
// Invalidate older reads too, even if this grant hasn't appeared in the
// list yet. The on-disk state is still needed for cleanup or lease return.
func (c *Core) retireCloudGrant(ctx context.Context, d *Daemon, id string) {
	c.mu.Lock()
	if ctx.Err() != nil || c.daemon != d || id == "" {
		c.mu.Unlock()
		return
	}
	c.supersedeGrantReadsLocked()
	before := len(c.cloudGrants)
	c.cloudGrants = slices.DeleteFunc(c.cloudGrants, func(g store.DeviceGrantView) bool { return g.ID == id })
	changed := before != len(c.cloudGrants)
	c.mu.Unlock()
	if changed {
		// The event pump publishes immediately and requests a fresh list
		// without blocking the stream on an app probe or network request.
		d.emit(DaemonEvent{Kind: "grant", Detail: "云端授权已变更"})
	} else {
		c.triggerGrantsRefresh()
	}
}

func effectiveSwapState(st RemoteSwapState) RemoteSwapState {
	if st.TenantAccessMode == "" {
		st.TenantAccessMode = store.AccessPoolFree
	}
	return st
}

// applyRemoteProfileLocked merges non-empty profile fields returned by GET /agent/v1/state
// into UIConfig.
func (c *Core) applyRemoteProfileLocked(authMode string, remote RemoteDeviceState) bool {
	changed := false
	if id := strings.TrimSpace(remote.DeviceID); id != "" && c.cfg.DeviceID != id {
		c.cfg.DeviceID = id
		changed = true
	}
	if name := strings.TrimSpace(remote.DeviceName); name != "" && c.cfg.DeviceName != name {
		c.cfg.DeviceName = name
		changed = true
	}
	if tenant := strings.TrimSpace(remote.TenantName); tenant != "" && c.cfg.TenantName != tenant {
		c.cfg.TenantName = tenant
		changed = true
	}
	if authMode == "password" {
		if user := strings.TrimSpace(remote.Username); user != "" && c.cfg.Username != user {
			c.cfg.Username = user
			changed = true
		}
	}
	return changed
}

// grantRead tells what one request for the grant list established. The zero
// value is for a request that was not made, failed, or was overtaken by a newer
// one or a change of identity. The cached list then proves nothing new.
type grantRead struct {
	answer grantAnswer
	gen    uint64 // the identity that asked
	seq    uint64 // the last accepted read then, a newer one replaces this answer
	// certain: it is an answer of the server itself. A proxy can refuse as well.
	certain bool
}
type grantAnswer int

const (
	grantsListed  grantAnswer = iota + 1 // The list is the server's current one.
	grantsRefused                        // 401 or 403 for the current credentials.
)

func (c *Core) refreshCloudGrants(ctx context.Context) (bool, error) {
	changed, _, err := c.readCloudGrants(ctx)
	return changed, err
}

// readCloudGrants must be called without lifeMu.
func (c *Core) readCloudGrants(ctx context.Context) (bool, grantRead, error) {
	var none grantRead
	c.mu.Lock()
	gen := c.identityGen
	c.stateRefreshSeq++
	reqSeq := c.stateRefreshSeq
	srvURL := c.cfg.ServerURL
	authMode := c.authModeLocked()
	var hc *http.Client
	var err error
	if authMode != "" {
		hc, _, err = c.buildClientLocked()
	}
	c.mu.Unlock()
	if authMode == "" || err != nil {
		c.mu.Lock()
		changed := c.clearBulletinsLocked(gen, reqSeq)
		c.mu.Unlock()
		return changed, none, err
	}
	defer hc.CloseIdleConnections()
	reqSent, asked := c.clock(), c.Now().Round(0)
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	remote, err := fetchRemoteDeviceState(rctx, srvURL, hc, c.localExecutionState())
	cancel()
	if errors.Is(err, errStateUnauthorized) {
		c.mu.Lock()
		if c.identityGen != gen || c.cfg.ServerURL != srvURL || reqSeq < c.appliedStateRefreshSeq || c.authModeLocked() != authMode {
			c.mu.Unlock()
			return false, none, err
		}
		c.supersedeGrantReadsLocked()
		// A failed list request is not a return receipt or proof that the
		// local login was restored. Only stream cleanup can mark revoked.
		changed := c.clearBulletinsLocked(gen, c.appliedStateRefreshSeq) || len(c.cloudGrants) > 0 || len(c.budgets) > 0 || c.swapState != (RemoteSwapState{}) || c.exclusive != nil
		c.cloudGrants = []store.DeviceGrantView{}
		c.swapState = RemoteSwapState{}
		c.forgetCardsLocked()
		c.budgets, c.budgetCleanup = nil, nil
		switch c.connectionState {
		case "disconnected", "unenrolled", "":
			c.connectionState = "login_required"
			changed = true
		}
		c.cards.nudge()
		read := grantRead{grantsRefused, gen, c.appliedStateRefreshSeq, remote.revoked}
		c.mu.Unlock()
		return changed, read, err
	}
	if err != nil {
		c.mu.Lock()
		changed := c.clearBulletinsLocked(gen, reqSeq)
		c.mu.Unlock()
		return changed, none, err
	}
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	if remote.DeviceID != "" && remote.DeviceID != c.cfg.DeviceID {
		return c.clearBulletinsLocked(gen, reqSeq), none, errors.New("设备身份不匹配")
	}
	if c.identityGen != gen || reqSeq < c.appliedStateRefreshSeq || c.connectionState == "revoked" || c.authModeLocked() != authMode {
		return false, none, nil
	}
	c.appliedStateRefreshSeq = reqSeq
	bulletinsChanged := c.hearBulletinsLocked(remote, reqSeq, reqSent)
	grantsChanged := !slices.Equal(c.cloudGrants, remote.Grants)
	budgetsChanged := !slices.Equal(c.budgets, remote.Budgets)
	if c.usage != nil && budgetsChanged && startsBudgetCheck(c.budgets, remote.Budgets) {
		c.usage.RequestStatus()
	}
	c.budgets, c.budgetCleanup = remote.Budgets, remote.BudgetCleanup
	c.budgetResumeID = remote.BudgetResumeID
	c.budgetStateFresh = true
	if c.lastError == errBudgetExhausted.Error() && !slices.ContainsFunc(c.budgets, func(b RemoteBudget) bool { return b.Status == "exhausted" }) {
		c.lastError = ""
		budgetsChanged = true
	}
	if c.connectionState == "login_required" {
		c.connectionState = "disconnected"
		grantsChanged = true
	}
	swapChanged := effectiveSwapState(c.swapState) != effectiveSwapState(remote.RemoteSwapState)
	if remote.ExclusiveState != nil && remote.UserKind != store.UserKindExclusive {
		remote.ExclusiveState = nil
	}
	grantsChanged = grantsChanged || !reflect.DeepEqual(c.exclusive, remote.ExclusiveState) || c.shopOpen != remote.Shop || !maps.Equal(c.renewOrders, remote.RenewOrders)
	c.shopOpen, c.renewOrders = remote.Shop, remote.RenewOrders
	grantsChanged = c.quotaSyncLocked(asked, remote.ServerTime, remote.ExclusiveState != nil) || grantsChanged
	if remote.ExclusiveState != nil && !reflect.DeepEqual(c.exclusive, remote.ExclusiveState) && c.HostMode != "none" {
		if err := rememberCardNames(c.stateDir, remote.ExclusiveState); err != nil {
			log.Printf("保存账号显示名失败: %s", localError(err))
		}
	}
	c.exclusive, c.quotaWanted, c.cardsAsked, c.cardsSeq = remote.ExclusiveState, remote.QuotaWanted, asked, reqSeq
	c.cards.nudge()
	addressChanged := c.hearAddressLocked(remote.Address, remote.Pause, reqSent)
	addressChanged = c.hearSigninLocked(remote.SigninPause, reqSent) || addressChanged
	if at, err := time.Parse(time.RFC3339Nano, remote.ServerTime); err == nil {
		c.serverSkew, c.serverSkewKnown = time.Until(at), true
		c.listServerTime, c.listSent = at, reqSent
		// A cleanup that waits since before this process started has no
		// deadline yet.
		if t := c.life.TargetGrant; t != nil && c.desk.phase == "waiting_cleanup" && c.desk.waitConfirm == nil {
			if term, ok := activeTerm(remote.Grants, t.GrantID); ok && !term.IsZero() {
				c.desk.waitConfirm = &confirmation{grantID: t.GrantID, mode: t.Mode, sent: reqSent, serverTime: at, serverEndsAt: term}
			}
		}
	} else {
		c.listServerTime = time.Time{}
	}
	c.cloudGrants = remote.Grants
	updateChanged := !reflect.DeepEqual(c.clientUpdate, remote.ClientUpdate)
	c.clientUpdate = remote.ClientUpdate
	c.swapState = remote.RemoteSwapState
	profileChanged := c.applyRemoteProfileLocked(authMode, remote)
	if profileChanged && c.HostMode != "none" {
		if err := c.saveConfigLocked(); err != nil {
			log.Printf("保存本地配置失败: %s", localError(err))
		}
	}
	return bulletinsChanged || grantsChanged || swapChanged || profileChanged || budgetsChanged || updateChanged || addressChanged, grantRead{grantsListed, gen, reqSeq, true}, nil
}

func (c *Core) handleDaemonEvent(gen, run uint64, ev DaemonEvent) {
	shouldRefreshGrants := false
	broadcastSnapshot := true
	c.mu.Lock()
	// Only a running stream emits connection events. One still queued when that
	// stream returned must not replace the final state with a connection that no
	// longer exists. What it said still belongs in the log.
	over := run != 0 && (run == c.daemonOver || run != c.daemonRun)
	if ev.Kind == "connection" && (over || gen != c.identityGen) {
		_ = ProcessLog(c.stateDir, "agent").Line("INFO", "connection", "late "+ev.State+" "+ev.Detail)
	}
	if gen != c.identityGen || ev.Kind == "connection" && over {
		c.mu.Unlock()
		return
	}
	switch ev.Kind {
	case "connection":
		c.connectionState = ev.State
		if ev.State != "online" {
			c.quotaSessionAt = 0
		}
		level := "INFO"
		if ev.State != "online" {
			level = "WARN"
		} else {
			select {
			case c.reportWake <- struct{}{}:
			default:
			}
		}
		_ = ProcessLog(c.stateDir, "agent").Line(level, "connection", ev.State+" "+ev.Detail)
		if ev.State == "online" {
			c.lastError = ""
			shouldRefreshGrants = true
		} else if ev.Detail != "" {
			c.lastError = localDiagnostic(ev.Detail)
		}
	case "cert_expired":
		c.connectionState = "cert_expired"
		c.cards.nudge()
		c.lastError = "证书已过期"
		c.appendLogLocked("cert_expired", "登录凭证已过期，本地登录未受影响")
	case "revoked":
		c.connectionState = "revoked"
		c.cards.nudge()
		c.cloudGrants = []store.DeviceGrantView{}
		c.swapState = RemoteSwapState{}
		c.forgetCardsLocked()
		c.budgets, c.budgetCleanup = nil, nil
		c.lastError = ev.Detail
		c.appendLogLocked("revoked", ev.Detail)
	case "personal_switch":
		c.appendLogLocked("personal_switch", ev.Detail)
	case "personal_detected":
		c.appendLogLocked("personal", ev.Detail)
	case "offline_wiped":
		c.appendLogLocked("offline_wiped", ev.Detail)
	case "desktop_restarted":
		if ev.Detail != "" {
			c.appendLogLocked("desktop", ev.Detail)
		}
	case "desktop_restart_failed":
		c.appendLogLocked("desktop", "自动重启桌面端失败，请手动重启")
	case "grant":
		c.appendLogLocked("grant", ev.Detail)
		shouldRefreshGrants = true
	case "grants_updated":
		shouldRefreshGrants = true
		broadcastSnapshot = false
	case "return_progress":
		c.appendLogLocked("return", ev.Detail)
		if ev.Stage == "done" {
			shouldRefreshGrants = true
		}
	}
	c.mu.Unlock()

	if shouldRefreshGrants {
		c.triggerGrantsRefresh()
	}
	c.emit(ev.Kind, ev)
	if broadcastSnapshot {
		c.emit("snapshot", c.Snapshot())
	}
}

func (c *Core) buildClientLocked() (*http.Client, string, error) {
	if c.unconfirmedServer || c.cfg.ServerURL == "" {
		return nil, "", errors.New("请先确认服务器")
	}
	tok := c.readDeviceToken()
	if tok == "" {
		return nil, "", errors.New("请先登录")
	}
	hc, err := NewBearerClient(tok, c.cfg.CAPath)
	return hc, tok, err
}

// forgetStopReceipt drops a finished stop's receipt when the device identity
// changes, so a new login does not inherit 「已停止托管」 from before logout.
// An unfinished stop (op, conflicts or pending return) keeps its receipt.
func (c *Core) forgetStopReceipt() {
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	l := &c.life
	if l.LastStopID == "" && l.Receipt == "" || l.Op != nil || len(l.Conflicts) > 0 || l.PendingReturn != nil {
		return
	}
	l.LastStopID, l.Receipt = "", ""
	if err := c.saveLife(); err != nil {
		log.Printf("保存托管状态失败: %s", localError(err))
	}
}

// A fresh login only reads the account list. An exclusive user installs a
// card on this computer explicitly, like a pool user who selects a grant.
func (c *Core) refreshAfterLogin(ctx context.Context) {
	// Hold even a hosting intent left over from the previous login.
	c.lifeMu.Lock()
	if !c.life.ExclusiveHold || len(c.life.NotNow) > 0 {
		c.life.ExclusiveHold, c.life.NotNow = true, nil
		if err := c.saveLife(); err != nil {
			c.mu.Lock()
			c.lastError = UserErrorText(err.Error())
			c.mu.Unlock()
		}
	}
	c.lifeMu.Unlock()
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	_, err := c.refreshCloudGrants(rctx)
	cancel()
	if err != nil {
		c.triggerGrantsRefresh()
	}
}

// startDaemonLocked requires s.opMu to be held.
func (c *Core) startDaemonLocked() error {
	c.lifeMu.Lock()
	c.mu.Lock()
	resume := c.canResume(c.cfg)
	c.mu.Unlock()
	c.lifeMu.Unlock()
	if !resume {
		return nil
	}
	return c.startStream("")
}

// continueHosting goes on with the account that a change of settings stopped.
// Unlike startDaemonLocked it knows that this process was hosting, so a session
// goes on as well. It reports false if there is nothing to go on with. Requires
// s.opMu to be held.
func (c *Core) continueHosting() (bool, error) {
	c.lifeMu.Lock()
	ok := c.permitted() && c.life.TargetGrant != nil
	c.lifeMu.Unlock()
	if !ok {
		return false, nil
	}
	return true, c.startStream("")
}

func (c *Core) startStream(selected string) error {
	c.lifeMu.Lock()
	epoch := c.life.Epoch
	c.lifeMu.Unlock()
	c.stopDaemonLocked()
	c.lifeMu.Lock()
	c.desk.chosen = c.desk.asked.Load()
	c.lifeMu.Unlock()

	c.mu.Lock()
	if c.runCtx == nil || c.runCtx.Err() != nil {
		c.mu.Unlock()
		return errors.New("服务未运行")
	}
	if _, err := ValidateServerURL(c.cfg.ServerURL, c.cfg.InsecureLocal); err != nil {
		c.mu.Unlock()
		return err
	}
	hc, bearerTok, err := c.buildClientLocked()
	if err != nil {
		c.mu.Unlock()
		return err
	}
	homes := DiscoverCodexHomes(c.cfg.CodexHomes)
	gen := c.identityGen
	c.daemonRun++
	run := c.daemonRun
	d := c.newDaemon(gen, run, c.cfg.ServerURL, hc, bearerTok, homes)
	dctx, cancel := context.WithCancel(c.runCtx)
	done := make(chan struct{})
	c.daemon = d
	c.daemonCancel = cancel
	c.daemonDone = done
	c.connectionState = "connecting"
	c.lastError = ""
	c.mu.Unlock()

	go func() {
		defer close(done)
		err := c.runV2(dctx, d, selected, epoch)
		if err != nil && dctx.Err() == nil {
			c.mu.Lock()
			sameIdentity := c.identityGen == gen
			if sameIdentity {
				c.daemonOver = run
				if c.connectionState != "cert_expired" && c.connectionState != "revoked" {
					c.connectionState = "disconnected"
				}
				if c.lastError = localError(err); errors.Is(err, errSessionQuit) || errors.Is(err, errNotNow) {
					c.lastError = ""
				}
				// Without this a report shows only that connecting began.
				_ = ProcessLog(c.stateDir, "agent").Line("WARN", "connection", c.connectionState+" "+c.lastError)
			}
			c.mu.Unlock()
			if sameIdentity {
				c.refreshIdlePresence()
				c.emit("snapshot", c.Snapshot())
			}
		}
	}()
	return nil
}

// prepareShutdownLocked stops the daemon and parks any Mode B lease into
// offline-park.json before clearing auth.json (never destroying its RT).
// Requires s.opMu to be held.
func (c *Core) prepareShutdownLocked(interrupt bool) error {
	return c.prepareShutdownFor(interrupt, false)
}

func (c *Core) prepareShutdownFor(interrupt, release bool) error {
	c.lifeMu.Lock()
	c.freezeUsage()
	c.lifeMu.Unlock()
	c.stopDaemonLocked()
	c.mu.Lock()
	d := c.daemon
	if c.isEnrolledLocked() {
		c.connectionState = "disconnected"
	}
	c.mu.Unlock()
	c.Desktop.CancelPending()

	if d == nil {
		return nil
	}
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	if err := c.cleanupFor(d, interrupt, release); err != nil {
		return err
	}
	if len(c.life.Conflicts) > 0 {
		return errors.New(changedLogin)
	}
	if c.life.Op != nil {
		return errDesktopBusy
	}
	return nil
}

// stopDaemonLocked requires s.opMu to be held.
func (c *Core) stopDaemonLocked() {
	c.mu.Lock()
	cancel := c.daemonCancel
	done := c.daemonDone
	d := c.daemon
	if cancel != nil {
		c.identityGen++
	}
	c.daemonCancel = nil
	c.daemonDone = nil
	c.mu.Unlock()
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

// ProbeDesktopComponents bypasses the ten-minute cache without making
// regular snapshots wait behind a user-requested CLI probe.
func ProbeDesktopComponents() ([]ComponentView, string) {
	version, status := probeCodex()
	info := store.AppInfo{CodexCLIVersion: version, DesktopAppRunning: IsDesktopAppRunning()}
	known := detectDesktop(&info)
	return components(LocalSnapshot{AppInfo: info, CLIProbeStatus: status, DesktopUnknown: !known, InventoryStatus: "probed"}), time.Now().UTC().Format(time.RFC3339Nano)
}

// Snapshot builds a sanitized, zero-token snapshot for local UI rendering.
func (c *Core) Snapshot() LocalSnapshot {
	return c.snapshotWithInventory(IsDesktopAppRunning)
}

func (c *Core) snapshotWithInventory(running func() bool) LocalSnapshot {
	return c.snapshot(func(homes []string) store.AppInfo {
		info := DetectAppInfo(homes)
		info.DesktopAppRunning = running()
		return info
	})
}

func (c *Core) desktopSnapshot(running bool) LocalSnapshot {
	return c.snapshot(func(homes []string) store.AppInfo {
		info := cachedAppInfo(homes)
		info.DesktopAppRunning = running
		return info
	})
}

// Only the read-only cloud helper omits the inventory. Its caller merges the
// result with the local inventory before publishing it to the UI.
func (c *Core) snapshot(readApps func([]string) store.AppInfo) LocalSnapshot {
	for {
		if s, ok := c.snapshotOnce(readApps); ok {
			return s
		}
	}
}

func (c *Core) snapshotOnce(readApps func([]string) store.AppInfo) (LocalSnapshot, bool) {
	c.mu.Lock()
	gen := c.identityGen
	cfg := c.cfg
	cfg.CodexHomes = slices.Clone(cfg.CodexHomes)
	cfg.UsageDedicatedHomes = slices.Clone(cfg.UsageDedicatedHomes)
	collector := c.usage
	d := c.daemon
	c.mu.Unlock()

	homes := DiscoverCodexHomes(cfg.CodexHomes)
	w := NewCodexWriter(homes, c.stateDir)
	var st LocalState
	var hasPending, personalSwitch bool
	var retStage string
	if d != nil {
		st, hasPending, personalSwitch, retStage = d.LocalRuntimeInfo()
	}

	personal := c.personalStash.list(w)
	personalSlots, activePersonalID := personal.Slots, personal.ActiveID
	if personalSlots == nil {
		personalSlots = []PersonalSlotMeta{}
	}

	c.mu.Lock()
	connState := c.connectionState
	lastErr := c.lastError
	logs := append([]LocalLogEntry{}, c.logs...)
	authMode := c.authModeLocked()
	confirmed := !c.unconfirmedServer
	enrolled := authMode != ""
	swapState := c.swapState
	clientUpdate := c.clientUpdate
	c.mu.Unlock()
	if !enrolled || swapState.TenantAccessMode == "" {
		swapState = RemoteSwapState{TenantAccessMode: store.AccessPoolFree}
	}
	lifecycle := c.lifecycleSnapshot()
	c.lifeMu.Lock()
	updateLocked := c.updateLocked
	c.lifeMu.Unlock()
	activeRef := ActiveAccountRef{Source: "none"}
	if activePersonalID != "" {
		activeRef = ActiveAccountRef{Source: "personal", ID: activePersonalID}
	} else if len(lifecycle.Conflicts) == 0 && lifecycle.DesktopPhase == "" && st.GrantID != "" && !personalSwitch && !st.ReturnWiped && !st.OfflineWiped {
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

	var appInfo store.AppInfo
	if readApps != nil {
		appInfo = readApps(homes)
	}

	// A slow inventory probe must not republish a grant retired meanwhile.
	c.mu.Lock()
	// The app probe may span a logout or a new sign-in. Never pair the
	// previous profile with the new device's cards or IP information.
	if gen != c.identityGen {
		c.mu.Unlock()
		return LocalSnapshot{}, false
	}
	cloudGrants := append([]store.DeviceGrantView{}, c.cloudGrants...)
	bulletins := c.currentBulletinsLocked()
	shopOpen, renewOrders := c.shopOpen, c.renewOrders
	exclusive, address, pause, signinPause := c.exclusive, c.addressLocked(), c.pauseLocked(), c.signinPauseLocked()
	if activeRef.Source == "cloud" {
		c.pauseOver = false
	}
	pauseOver := c.pauseOver && c.addressFreshLocked()
	var addressUntil int64
	if address != nil || pause != nil || pauseOver {
		addressUntil = c.addressEnds.UnixMilli()
	}
	skew, skewKnown := c.serverSkew, c.serverSkewKnown
	quotaSessionAt := c.quotaSessionAt
	budgets := slices.Clone(c.budgets)
	budgetCleaned := st.GrantID != "" && c.budgetCleanedGrant == st.GrantID
	fresh := c.budgetStateFresh
	c.mu.Unlock()
	if budgetCleaned && st.OfflineWiped && connState == "disconnected" && lastErr == errVerdict.Error() {
		lastErr = errBudgetStopped.Error()
	}
	snap := LocalSnapshot{
		ExclusiveState:   exclusive,
		Bulletins:        bulletins,
		Shop:             shopOpen,
		RenewOrders:      renewOrders,
		SigninWaits:      c.cards.waiting(),
		Lifecycle:        lifecycle,
		SchemaVersion:    SnapshotSchemaVersion,
		Enrolled:         enrolled,
		AuthMode:         authMode,
		ConnectionState:  connState,
		LastError:        localDiagnostic(lastErr),
		Config:           cfg,
		Grant:            toGrantSnapshot(st),
		CloudGrants:      cloudGrants,
		QuotaSessionAt:   quotaSessionAt,
		Budgets:          budgets,
		PersonalAccounts: personalSlots,
		ActiveAccount:    activeRef,
		HasPendingUpload: hasPending,
		OfflineWiped:     st.OfflineWiped,
		PersonalSwitch:   personalSwitch,
		HasStash:         w.HasStash() || len(personalSlots) > 0,
		ReturnStage:      retStage,
		Homes:            homeStatuses,
		AppInfo:          appInfo,
		DesktopRunning:   appInfo.DesktopAppRunning,
		Logs:             logs,
		TenantAccessMode: swapState.TenantAccessMode,
		CanRequestSwap:   swapState.CanRequestSwap,
		PendingSwap:      swapState.PendingSwap,
		ClientUpdate:     clientUpdate,
		Address:          address,
		Pause:            pause,
		SigninPause:      signinPause,
		PauseOver:        pauseOver,
		AddressUntil:     addressUntil,
		UpdateLocked:     updateLocked,
	}
	snap.useCardNames(c.stateDir)
	snap.Version, snap.HomesVersion = snapshotVersions(cfg, snap.Grant, lifecycle)
	snap.ServerConfirmed = confirmed
	snap.InventoryStatus = "not_probed"
	if readApps != nil {
		if p := lastInventoryProbe.Load(); p != nil {
			snap.InventoryStatus = "probed"
			snap.CLIProbeStatus = p.Status
			snap.DesktopUnknown = p.DesktopUnknown
			snap.InventoryAt = p.At.Format(time.RFC3339)
		}
	}
	snap.BindingStatus = "none"
	if enrolled {
		snap.BindingStatus = "bound"
	} else if cfg.DeviceID != "" {
		snap.BindingStatus = "unverified"
	}
	if collector != nil {
		status := collector.Snapshot()
		snap.Usage = &status
		snap.UsageCheckPending = c.usageCheckPending(&snap)
	}
	if enrolled && fresh && st.OfflineWiped && connState == "disconnected" && snap.TenantAccessMode == store.AccessPoolFree &&
		len(cloudGrants) == 0 && slices.ContainsFunc(budgets, func(b RemoteBudget) bool { return b.State == "enforce" && b.Status == "ok" }) {
		snap.CloudListHint = "请先在用户门户为这台设备分配授权，再开启托管。"
	}
	snap.View = BuildSnapshotView(snap, time.Now())
	if skewKnown {
		snap.View.ServerTime = time.Now().Add(skew).UTC().Truncate(time.Millisecond).Format(time.RFC3339Nano)
	}
	return snap, true
}

func (c *Core) dispatch(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	switch method {
	case "checkup_state":
		var expected UIConfig
		if json.Unmarshal(raw, &expected) != nil {
			return CheckupState{Result: "unknown"}, nil
		}
		return c.checkupState(ctx, expected), nil
	case "retry_crash_report", "get_pending_crashes", "dismiss_crash", "preview_report", "submit_report", "get_report_outbox", "delete_queued_report":
		var p ReportParams
		if len(raw) > 0 && json.Unmarshal(raw, &p) != nil {
			return nil, errors.New("上报参数无效")
		}
		return c.reports.Call(ctx, method, p)
	}
	// A failed handoff is cancelled by the UI retiring its journal.
	if c.handoff.Load() {
		c.opMu.Lock()
		if r, err := ReadUpdateRecord(c.stateDir); err == nil && r == nil {
			c.withdrawUpdate()
		}
		c.opMu.Unlock()
	}
	if c.handoff.Load() && method != "hello" && method != "export_diagnostics" && method != "get_snapshot" {
		return nil, errors.New("正在更新，请稍后再试")
	}
	switch method {
	case "hello":
		return c.hello(raw)
	case "get_snapshot":
		return c.snapshotWithInventory(desktopRunningForWindow), nil
	case "exclusive_secret", "refresh_exclusive", "ip_continue":
		// These change nothing on this computer, so they neither queue behind
		// an account switch nor wait for a conflict to be resolved.
		c.lifeMu.Lock()
		err := c.usableLocked()
		c.lifeMu.Unlock()
		if err != nil {
			return nil, err
		}
		if method == "exclusive_secret" {
			return c.exclusiveSecret(ctx, raw)
		}
		if method == "ip_continue" {
			return c.continueAddress(ctx, raw)
		}
		return c.refreshExclusive(ctx, raw)

	case "announcements", "announcement_read", "can_register", "shop_get", "shop_buy", "shop_payment", "shop_seen", "shop_payment_link":
		// Nothing of this touches the login on this computer.
		c.lifeMu.Lock()
		err := c.usableLocked()
		c.lifeMu.Unlock()
		if err != nil {
			return nil, err
		}
		if method == "announcements" || method == "announcement_read" {
			return c.announcementRequest(ctx, method, raw)
		}
		if method == "can_register" {
			return map[string]bool{"open": c.canRegister(ctx)}, nil
		}
		return c.shopDispatch(ctx, method, raw)

	case "exclusive_login_start", "exclusive_login_status", "exclusive_login_secret", "exclusive_login_fail", "exclusive_login_cancel":
		c.lifeMu.Lock()
		err := c.usableLocked()
		c.lifeMu.Unlock()
		if err != nil {
			return nil, err
		}
		return c.cardSigninCall(ctx, method, raw)

	case "export_diagnostics":
		snap := c.Snapshot()
		// Diagnostics can also be attached to a remote report. Keep state
		// and counts, excluding local paths, identities and free-form text.
		snap.AppInfo.CodexHomes = nil
		for i := range snap.Homes {
			snap.Homes[i].Path, snap.Homes[i].MarkerGrantID = "", ""
		}
		for i := range snap.Logs {
			snap.Logs[i].Detail = ""
		}
		return map[string]any{
			"exportedAt":        time.Now().UTC().Format(time.RFC3339),
			"os":                runtime.GOOS,
			"arch":              runtime.GOARCH,
			"authMode":          snap.AuthMode,
			"lifecycle":         SanitizedLifecycleDiagnostic(snap.View.Lifecycle),
			"connection":        snap.ConnectionState,
			"hasError":          snap.LastError != "",
			"budgetStopReason":  snap.budgetStopReason(),
			"grantExpiry":       snap.CurrentGrantExpiry(),
			"usageCheckPending": snap.UsageCheckPending,
			"usage":             snap.Usage,
			"grant": GrantSnapshot{
				Mode: snap.Grant.Mode, Generation: snap.Grant.Generation,
				PausedCloud: snap.Grant.PausedCloud, OfflineWiped: snap.Grant.OfflineWiped,
				Returning: snap.Grant.Returning, ReturnWiped: snap.Grant.ReturnWiped,
				RestoredBackup: snap.Grant.RestoredBackup,
			},
			"cloudGrantCount":   len(snap.CloudGrants),
			"personalSlotCount": len(snap.PersonalAccounts),
			"activeAccount":     ActiveAccountRef{Source: snap.ActiveAccount.Source},
			"hasStash":          snap.HasStash,
			"offlineWiped":      snap.OfflineWiped,
			"personalSwitch":    snap.PersonalSwitch,
			"homes":             snap.Homes,
			"appInfo":           snap.AppInfo,
			"logs":              snap.Logs,
		}, nil
	}

	// All state-changing methods are serialized across peers.
	personal := false
	if method == "switch_account" || method == "switch_account_if_match" {
		var p struct{ Source string }
		personal = json.Unmarshal(raw, &p) == nil && p.Source == "personal"
	}
	switch {
	case personal, slices.Contains([]string{"stop_hosting", "stop_hosting_if_match", "voluntary_return", "return_if_match", "logout", "logout_if_match", "reset_identity", "restore_personal"}, method):
		c.lifeMu.Lock()
		c.endedAt(clickOf(raw))
		c.lifeMu.Unlock()
	}
	c.opMu.Lock()
	defer c.opMu.Unlock()
	switch method {
	case "login", "connect", "switch_account", "set_hosting_intent",
		"set_exclusive_current", "set_exclusive_auto_switch", "restore_personal",
		"update_codex_homes", "set_codex_homes_if_match",
		"stop_hosting", "retry_pending_return", "resolve_conflict", "retry_desktop":
		c.desk.asked.Store(true)
		defer c.desk.asked.Store(false)
	}

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if c.handoff.Load() {
		return nil, errors.New("正在更新，请稍后再试")
	}
	c.lifeMu.Lock()
	gateErr := c.usableLocked()
	if isUpdateMethod(method) && !errors.Is(gateErr, ErrCoreNotReady) {
		gateErr = nil // A state that this program cannot use may need the next one.
	}
	c.lifeMu.Unlock()
	if gateErr != nil {
		return nil, gateErr
	}
	selectedLogin, signUp := false, false
	conditionalLogout := false
	switch method {
	case "register", "register_at_server":
		c.mu.Lock()
		enrolled := c.isEnrolledLocked()
		c.mu.Unlock()
		if enrolled {
			return nil, errors.New("请先退出当前账号")
		}
		if method == "register_at_server" {
			if err := c.requireUnbound(); err != nil {
				return nil, err
			}
			selectedLogin = true
		}
		method, signUp = "login", true
	case "login_at_server":
		if err := c.requireUnbound(); err != nil {
			return nil, err
		}
		method = "login"
		selectedLogin = true
	case "stop_hosting_if_match", "retry_pending_return_if_match", "update_preferences_if_match", "logout_if_match", "return_if_match", "switch_account_if_match", "set_codex_homes_if_match":
		if err := c.checkExpected(method, raw); err != nil {
			return nil, err
		}
		if method == "switch_account_if_match" {
			if err := c.startHostingForChoice(ctx, raw); err != nil {
				return nil, err
			}
		}
		conditionalLogout = method == "logout_if_match"
		method = map[string]string{
			"stop_hosting_if_match": "stop_hosting", "retry_pending_return_if_match": "retry_pending_return",
			"update_preferences_if_match": "update_preferences",
			"logout_if_match":             "logout", "return_if_match": "voluntary_return",
			"switch_account_if_match": "switch_account", "set_codex_homes_if_match": "update_codex_homes",
		}[method]
	}
	switch method {
	case "login", "logout", "reset_identity", "retry_pending_return", "resolve_conflict", "stop_hosting":
		c.settleRevoked(ctx)
	}
	switch method {
	case "login", "logout", "reset_identity":
		c.awaitDesktop(ctx)
	}
	if err := c.allowChange(method); err != nil {
		return nil, signOutError(method, err)
	}
	switch method {
	case "login", "logout", "reset_identity":
		if method == "login" {
			c.flushUsage(ctx)
			c.usageChangingIdentity.Store(true)
			defer c.usageChangingIdentity.Store(false)
		}
		// A renewed certificate only replaces the old one at the end.
		if method != "renew_cert" {
			c.holdEgress(true)
		}
		defer c.holdEgress(false)
	}
	switch method {
	case "prepare_update":
		return c.prepareUpdate(raw)
	case "set_update_lock":
		return c.setUpdateLock(raw)
	case "stop_hosting", "set_hosting_intent", "resolve_conflict", "retry_pending_return":
		return c.lifecycleCall(ctx, method, raw)
	case "login":
		var p struct {
			ServerURL string `json:"serverUrl"`
			Username  string `json:"username"`
			Password  string `json:"password"`
			Name      string `json:"name"`
			Invite    string `json:"invite"` // to register
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, errors.New("参数格式无效")
		}
		username := strings.TrimSpace(p.Username)
		if signUp && strings.TrimSpace(p.Invite) == "" {
			return nil, errors.New("请输入邀请码")
		}
		if username == "" || p.Password == "" {
			return nil, errors.New("请输入账号和密码")
		}
		c.mu.Lock()
		srvURL := strings.TrimRight(strings.TrimSpace(c.cfg.ServerURL), "/")
		if !selectedLogin && (c.unconfirmedServer || p.ServerURL != "") {
			c.mu.Unlock()
			return nil, errors.New("请先确认登录服务器")
		}
		caPath := c.cfg.CAPath
		insecureLocal := c.cfg.InsecureLocal
		homes := DiscoverCodexHomes(c.cfg.CodexHomes)
		name := strings.TrimSpace(p.Name)
		if name == "" {
			name = c.cfg.DeviceName
		}
		if name == "" {
			name, _ = os.Hostname()
		}
		c.mu.Unlock()

		if selectedLogin {
			srvURL = strings.TrimRight(strings.TrimSpace(p.ServerURL), "/")
			insecureLocal = false
		}
		if _, err := ValidateServerURL(srvURL, insecureLocal); err != nil {
			return nil, err
		}
		hc, err := NewBearerClient("", caPath)
		if err != nil {
			return nil, err
		}
		defer hc.CloseIdleConnections()

		var in computerLogin
		if signUp {
			in, err = c.signUpComputer(ctx, srvURL, hc, username, p.Password, p.Invite, name, homes)
		} else {
			rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			in, err = loginDevice(rctx, srvURL, hc, username, p.Password, name, homes)
			cancel()
		}
		if err != nil {
			return nil, err
		}

		c.mu.Lock()
		previous := c.cfg
		c.cfg.BindingID = rand.Text()
		if selectedLogin {
			c.cfg.InsecureLocal = false
			c.cfg.PortalURL = srvURL + "/"
		}
		c.cfg.ServerURL = srvURL
		c.cfg.DeviceName = name
		c.cfg.Username = strings.ToLower(username)
		c.cfg.TenantID = in.TenantID
		c.cfg.DeviceID = in.DeviceID
		c.cfg.TenantName = in.TenantName
		c.cfg.CodexHomes = homes
		c.cfg.UsageDedicatedHomes = dedicatedSubset(c.cfg.UsageDedicatedHomes, homes)
		c.syncUsageOptionsLocked()
		if strings.TrimSpace(c.cfg.PortalURL) == "" {
			c.cfg.PortalURL = srvURL + "/"
		}
		// Persist the validated origin before publishing an identity for it.
		if err := c.saveConfigLocked(); err != nil {
			c.cfg = previous
			c.syncUsageOptionsLocked()
			c.mu.Unlock()
			return nil, err
		}
		if err := atomicWriteFile(c.tokenPath, []byte(in.Token+"\n"), 0600); err != nil {
			if selectedLogin {
				if cleanup := removeFile(c.tokenPath); cleanup != nil {
					c.mu.Unlock()
					return nil, errors.Join(err, cleanup)
				}
			}
			c.cfg = previous
			c.syncUsageOptionsLocked()
			rollback := c.saveConfigLocked()
			c.mu.Unlock()
			return nil, errors.Join(err, rollback)
		}
		c.identityGen++
		c.cloudGrants = []store.DeviceGrantView{}
		c.swapState = RemoteSwapState{}
		c.forgetCardsLocked()
		c.budgets, c.budgetCleanup = nil, nil
		c.connectionState = "disconnected"
		c.lastError = ""
		c.appendLogLocked("login", "已登录")
		gen := c.identityGen
		c.mu.Unlock()
		c.keepProof(in.Proof, proofLasts, gen)
		if signUp {
			// Only forget the number once the login is on disk.
			if err := removeFile(c.registrationPath()); err != nil {
				log.Printf("清理注册记录失败: %s", localError(err))
			}
		}
		c.holdEgress(false)
		c.forgetStopReceipt()

		if err := c.startDaemonLocked(); err != nil {
			return nil, err
		}
		c.refreshAfterLogin(ctx)
		snap := c.Snapshot()
		c.emit("snapshot", snap)
		return snap, nil

	case "logout":
		if conditionalLogout {
			if c.daemon.CurrentState().Mode == store.GrantLease {
				return nil, errors.New("请先归还独占租约")
			}
			result, err := c.stopHosting(ctx, "", "stop", false)
			if err != nil {
				return nil, err
			}
			if !result.LocalCleaned && c.desktopWaits() {
				return result, signOutError(method, errDesktopBusy)
			}
			if !result.LocalCleaned || result.PendingReturn != nil {
				return result, errors.New("清理或归还尚未完成")
			}
		}
		if err := c.clearChoice(true); err != nil {
			return nil, signOutError(method, err)
		}
		return c.handleLogoutOrResetLocked(ctx, true)

	case "connect":
		var p ConnectParams
		if len(raw) != 0 && json.Unmarshal(raw, &p) != nil {
			return nil, errors.New("参数格式无效")
		}
		if p.GrantID != "" {
			// A start is never consent to return or replace an existing lease.
			c.mu.Lock()
			d := c.daemon
			disconnected := c.connectionState == "disconnected"
			c.mu.Unlock()
			if !disconnected {
				return c.Snapshot(), nil
			}
			if cur := d.CurrentState(); cur.Mode == store.GrantLease && cur.GrantID != "" && cur.GrantID != p.GrantID {
				return nil, errors.New("请先归还当前账号")
			}
			if err := c.checkCloudGrant(ctx, p.GrantID); err != nil {
				return nil, err
			}
		}
		if err := c.asksAgain(raw); err != nil {
			return nil, err
		}
		return c.selectCloud(p.GrantID)

	case "prepare_shutdown":
		if c.HostMode == "background" {
			return c.Snapshot(), nil
		}
		if err := c.prepareShutdownLocked(true); err != nil {
			return nil, err
		}
		if err := c.finishDesktop(ctx); err != nil {
			return nil, err
		}
		c.leaveSession()
		snap := c.Snapshot()
		c.emit("snapshot", snap)
		return snap, nil

	case "disconnect":
		if err := c.prepareShutdownLocked(true); err != nil {
			return nil, err
		}
		c.mu.Lock()
		if c.isEnrolledLocked() {
			c.connectionState = "disconnected"
		}
		c.mu.Unlock()
		snap := c.Snapshot()
		c.emit("snapshot", snap)
		return snap, nil

	case "pull_now":
		c.mu.Lock()
		d := c.daemon
		enrolled := c.isEnrolledLocked()
		c.mu.Unlock()
		if d == nil || !enrolled {
			return nil, errors.New("请先登录")
		}
		c.lifeMu.Lock()
		if c.confirm != nil && c.confirm.valid(c.clock()) && c.permitted() {
			select {
			case d.pullV2 <- struct{}{}:
			default:
			}
		}
		c.lifeMu.Unlock()
		if changed, err := c.refreshCloudGrants(ctx); err != nil {
			if changed {
				c.emit("snapshot", c.Snapshot())
			}
			return nil, err
		}
		c.mu.Lock()
		c.appendLogLocked("sync", "已同步远端状态")
		c.mu.Unlock()
		snap := c.Snapshot()
		c.emit("snapshot", snap)
		return snap, nil

	case "switch_account":
		return c.switchAccount(ctx, raw)
	case "retry_desktop":
		return c.retryDesktop()
	case "remove_personal_slot":
		var p struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, errors.New("参数格式无效")
		}
		c.mu.Lock()
		d := c.daemon
		homes := DiscoverCodexHomes(c.cfg.CodexHomes)
		c.mu.Unlock()
		var cur LocalState
		var hasPending bool
		if d != nil {
			cur, hasPending, _, _ = d.LocalRuntimeInfo()
		}
		w := NewCodexWriter(homes, c.stateDir)
		if err := c.personalStash.RemoveSlot(w, p.ID, cur, hasPending); err != nil {
			return nil, err
		}
		c.mu.Lock()
		c.appendLogLocked("personal", "已移除本机账号")
		c.mu.Unlock()
		snap := c.Snapshot()
		c.emit("snapshot", snap)
		return snap, nil

	case "set_exclusive_current", "set_exclusive_auto_switch":
		return c.changeExclusive(ctx, method, raw)
	case "request_swap":
		return c.handleRequestSwap(ctx, raw)

	case "voluntary_return":
		return c.returnCurrent(ctx)

	case "restore_personal":
		c.mu.Lock()
		d := c.daemon
		srvURL := c.cfg.ServerURL
		enrolled := c.isEnrolledLocked()
		c.mu.Unlock()
		if d == nil {
			return nil, errors.New("服务未就绪")
		}
		cur, hasPending, _, _ := d.LocalRuntimeInfo()
		if (cur.Mode == store.GrantLease && cur.GrantID != "") || hasPending {
			return nil, errors.New("当前为独占租约，请先归还以确保凭据不丢失")
		}
		if err := c.clearChoice(false); err != nil {
			return nil, err
		}
		pausedRemote := true
		if enrolled && srvURL != "" && cur.GrantID != "" && cur.Mode == store.GrantShare {
			pausedRemote = false
			c.mu.Lock()
			hc, _, hcErr := c.buildClientLocked()
			c.mu.Unlock()
			if hcErr == nil {
				rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				_, _, grants, swErr := SwitchRemoteGrant(rctx, srvURL, hc, "")
				cancel()
				hc.CloseIdleConnections()
				if swErr == nil {
					pausedRemote = true
					c.mu.Lock()
					c.cloudGrants = grants
					c.mu.Unlock()
				} else if strings.Contains(swErr.Error(), "独占租约") {
					return nil, swErr
				}
			}
		}
		restored, err := d.RestoreLocalForExpected(cur.GrantID, !pausedRemote)
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		if restored {
			c.appendLogLocked("restore", "已退出托管并恢复原登录")
		} else {
			c.appendLogLocked("restore", "无托管记录，未改动现有登录")
		}
		c.mu.Unlock()
		snap := c.Snapshot()
		c.emit("snapshot", snap)
		return map[string]any{"restored": restored, "snapshot": snap}, nil

	case "update_codex_homes":
		var p struct {
			Homes []string `json:"homes"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, errors.New("参数格式无效")
		}
		if len(p.Homes) == 0 {
			return nil, errors.New("至少保留一个有效目录")
		}
		homes := DiscoverCodexHomes(p.Homes)
		if len(homes) == 0 {
			return nil, errors.New("至少保留一个有效目录")
		}
		c.mu.Lock()
		d := c.daemon
		oldHomes := DiscoverCodexHomes(c.cfg.CodexHomes)
		wasRunning := c.daemonCancel != nil
		c.mu.Unlock()

		var cur LocalState
		var hasPending bool
		if d != nil {
			cur, hasPending, _, _ = d.LocalRuntimeInfo()
		}
		if ((cur.Mode == store.GrantLease && cur.GrantID != "") || hasPending) &&
			len(oldHomes) > 0 && oldHomes[0] != homes[0] {
			return nil, errors.New("当前存在独占租约，请先归还后再修改主目录")
		}
		if err := preflightHomes(slices.Concat(oldHomes, homes)); err != nil {
			return nil, err
		}
		if err := c.lockNewHomes(homes); err != nil {
			return nil, err
		}
		if err := c.prepareShutdownLocked(true); err != nil {
			return nil, err
		}
		// Restore any removed secondary homes that still hold managed Mode A credentials.
		for _, oldH := range oldHomes {
			if !slices.Contains(homes, oldH) {
				if m, err := ReadMarker(oldH); err == nil && m.ManagedBy == managedBy {
					wOld := NewCodexWriter([]string{oldH}, c.stateDir)
					if _, rErr := wOld.WipeAndRestoreForGrant(m.GrantID); rErr != nil {
						return nil, fmt.Errorf("恢复已移除目录失败 (%s): %w", oldH, rErr)
					}
				}
			}
		}

		c.mu.Lock()
		prevHomes, prevDedicated := c.cfg.CodexHomes, c.cfg.UsageDedicatedHomes
		c.cfg.CodexHomes = homes
		c.cfg.UsageDedicatedHomes = dedicatedSubset(prevDedicated, homes)
		err := c.saveConfigLocked()
		if err != nil {
			c.cfg.CodexHomes, c.cfg.UsageDedicatedHomes = prevHomes, prevDedicated
		}
		c.syncUsageOptionsLocked()
		c.mu.Unlock()
		if err != nil {
			if wasRunning {
				return nil, errors.New("目录未保存，托管已停止。请检查磁盘和权限，再到账号页重新开启托管")
			}
			return nil, errors.New("目录保存失败，请检查磁盘和权限")
		}
		c.lifeMu.Lock()
		previousLife := c.life
		previousLife.Baselines = maps.Clone(c.life.Baselines)
		previousLife.Conflicts = maps.Clone(c.life.Conflicts)
		c.life.Epoch++
		for _, h := range oldHomes {
			if !slices.Contains(homes, h) {
				delete(c.life.Baselines, h)
			}
		}
		for _, h := range homes {
			if _, exists := c.life.Baselines[h]; !exists {
				a, b, e := readHome(h)
				if e != nil {
					err = c.conflict(h, changedLogin)
					break
				}
				c.life.Baselines[h] = baseline(a, b)
			}
		}
		if err == nil {
			err = c.saveLife()
		}
		if err != nil {
			c.life = previousLife
			c.mu.Lock()
			c.cfg.CodexHomes, c.cfg.UsageDedicatedHomes = prevHomes, prevDedicated
			c.syncUsageOptionsLocked()
			rollback := c.saveConfigLocked()
			c.mu.Unlock()
			c.lifeMu.Unlock()
			if rollback != nil {
				return nil, errors.New("目录配置恢复失败，托管已停止。请重启核对目录后到账号页重新开启托管")
			}
			return nil, errors.New("目录变更未完成，托管已停止。请核对目录后到账号页重新开启托管")
		}
		c.lifeMu.Unlock()
		started := false
		if wasRunning {
			started, err = c.continueHosting()
			if err != nil {
				// Both records have committed. Rolling back only the config
				// here would leave the lifecycle baselines pointing at a different set.
				return nil, fmt.Errorf("目录已保存，托管未重新启动，请检查后重试 %w", err)
			}
		}
		if !started {
			c.mu.Lock()
			c.daemon = c.newDaemon(c.identityGen, 0, c.cfg.ServerURL, nil, "", homes)
			c.mu.Unlock()
		}
		snap := c.Snapshot()
		c.emit("snapshot", snap)
		return snap, nil

	case "update_preferences":
		var p struct {
			UsageLegacyEstimation *bool     `json:"usageLegacyEstimation"`
			UsageDedicatedHomes   *[]string `json:"usageDedicatedHomes"`
			AutoSendCrashReports  *bool     `json:"autoSendCrashReports"`
			NotifyExpiry          *bool     `json:"notifyExpiry"`
			QuotaRemindersOff     *bool     `json:"quotaRemindersOff"`
			BackgroundMode        *bool     `json:"backgroundMode"`
			PortalURL             *string   `json:"portalUrl"`
			Theme                 *string   `json:"theme"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, errors.New("参数格式无效")
		}
		var normalizedTheme *string
		if p.Theme != nil {
			t := strings.ToLower(strings.TrimSpace(*p.Theme))
			switch t {
			case "", "system", "light", "dark":
				if t == "" {
					t = "system"
				}
				normalizedTheme = &t
			default:
				return nil, errors.New("不支持的外观主题")
			}
		}
		c.mu.Lock()
		prev := c.cfg
		if p.UsageDedicatedHomes != nil {
			paths := *p.UsageDedicatedHomes
			allowed := dedicatedSubset(paths, c.cfg.CodexHomes)
			if len(allowed) != len(paths) || len(paths) > 0 && !slices.Equal(DiscoverCodexHomes(paths), paths) {
				c.mu.Unlock()
				return nil, errors.New("专用托管目录必须是已配置的凭据目录")
			}
			c.cfg.UsageDedicatedHomes = allowed
		}
		if p.UsageLegacyEstimation != nil {
			c.cfg.UsageLegacyEstimation = *p.UsageLegacyEstimation
		}
		if p.AutoSendCrashReports != nil {
			c.cfg.AutoSendCrashReports = *p.AutoSendCrashReports
		}
		if p.NotifyExpiry != nil {
			c.cfg.NotifyExpiry = *p.NotifyExpiry
		}
		if p.QuotaRemindersOff != nil {
			c.cfg.QuotaRemindersOff = *p.QuotaRemindersOff
		}
		if p.BackgroundMode != nil {
			c.cfg.BackgroundMode = *p.BackgroundMode
		}
		if p.PortalURL != nil {
			c.cfg.PortalURL = strings.TrimSpace(*p.PortalURL)
		}
		if normalizedTheme != nil {
			c.cfg.Theme = *normalizedTheme
		}
		err := c.saveConfigLocked()
		if err != nil {
			c.cfg = prev
		} else if p.UsageDedicatedHomes != nil || p.UsageLegacyEstimation != nil {
			c.syncUsageOptionsLocked()
		}
		c.mu.Unlock()
		if err != nil {
			return nil, err
		}
		snap := c.Snapshot()
		c.emit("snapshot", snap)
		return snap, nil

	case "reset_identity":
		if err := c.clearChoice(true); err != nil {
			return nil, signOutError(method, err)
		}
		return c.handleLogoutOrResetLocked(ctx, false)

	default:
		return nil, fmt.Errorf("未知操作: %s", method)
	}
}

// handleLogoutOrResetLocked requires s.opMu to be held.
// Refuses to destroy an unreturned Mode B lease unless the device was already confirmed revoked.
func (c *Core) handleLogoutOrResetLocked(ctx context.Context, isLogout bool) (any, error) {
	c.mu.Lock()
	d := c.daemon
	srvURL := c.cfg.ServerURL
	connState := c.connectionState
	enrolled := c.isEnrolledLocked()
	c.mu.Unlock()

	if d != nil {
		cur, hasPending, _, _ := d.LocalRuntimeInfo()
		if connState != "revoked" && ((cur.Mode == store.GrantLease && cur.GrantID != "") || hasPending) {
			return nil, errors.New("当前存在未归还的独占租约，请先归还后再退出登录")
		}
	}

	c.flushUsage(ctx)
	c.usageChangingIdentity.Store(true)
	defer c.usageChangingIdentity.Store(false)

	// Best-effort remote logout to free device quota slot on server before clearing local credentials.
	cloudStatus := "not_applicable"
	if enrolled && srvURL != "" && connState != "revoked" {
		cloudStatus = "unconfirmed"
		c.mu.Lock()
		hc, _, hcErr := c.buildClientLocked()
		c.mu.Unlock()
		if hcErr == nil {
			rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			loErr := Logout(rctx, srvURL, hc)
			cancel()
			hc.CloseIdleConnections()
			if loErr == nil {
				cloudStatus = "confirmed"
			}
			if loErr != nil && strings.Contains(loErr.Error(), "独占租约") {
				return nil, loErr
			}
		}
	}

	c.stopDaemonLocked()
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
	c.cards.forget(ctx, cloudStatus == "confirmed" || connState == "revoked")
	if err := removeFile(c.tokenPath); err != nil {
		return nil, err
	}

	c.mu.Lock()
	c.identityGen++
	c.cfg.BindingID = ""
	c.cfg.TenantID = ""
	c.cfg.DeviceID = ""
	c.cfg.TenantName = ""
	c.cfg.Username = ""
	c.cloudGrants = []store.DeviceGrantView{}
	c.swapState = RemoteSwapState{}
	c.forgetCardsLocked()
	c.budgets, c.budgetCleanup = nil, nil
	c.connectionState = "unenrolled"
	c.lastError = ""
	if err := c.saveConfigLocked(); err != nil {
		c.mu.Unlock()
		return nil, err
	}
	if isLogout {
		c.appendLogLocked("logout", "已退出登录")
	} else {
		c.appendLogLocked("reset", "已解除当前设备绑定")
	}
	c.mu.Unlock()
	c.forgetStopReceipt()
	c.lifeMu.Lock()
	c.desk.follow = false // No other card takes over any more.
	c.reopenSoonLocked()
	c.lifeMu.Unlock()
	snap := c.Snapshot()
	snap.Exit = &ExitStatus{true, cloudStatus, "unknown"}
	c.emit("snapshot", snap)
	return snap, nil
}

// A missing target leaves selection to the server's dispatch policy.
type ConnectParams struct {
	GrantID string `json:"grantId"`
}

// Both the start button and an account row must recheck the exact displayed
// grant. Publish a replacement list even if that choice has become invalid.
func (c *Core) checkCloudGrant(ctx context.Context, id string) error {
	changed, err := c.refreshCloudGrants(ctx)
	if err != nil {
		if changed {
			c.emit("snapshot", c.Snapshot())
		}
		return fmt.Errorf("检查目标云端账号失败: %w", err)
	}
	c.mu.Lock()
	foundValid := slices.ContainsFunc(c.cloudGrants, func(g store.DeviceGrantView) bool {
		return g.ID == id && selectableGrant(g)
	})
	c.mu.Unlock()
	if changed || !foundValid {
		c.emit("snapshot", c.Snapshot())
	}
	if !foundValid {
		return errors.New("目标云端账号不可用或已失效")
	}
	return nil
}

// switchAccount is serialized with user actions and deferred desktop retries.
func (c *Core) switchAccount(ctx context.Context, raw json.RawMessage) (any, error) {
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

	c.mu.Lock()
	d := c.daemon
	srvURL := c.cfg.ServerURL
	enrolled := c.isEnrolledLocked()
	homes := DiscoverCodexHomes(c.cfg.CodexHomes)
	c.mu.Unlock()
	if d == nil {
		return nil, errors.New("服务未就绪")
	}
	if err := preflightHomes(homes); err != nil {
		return nil, err
	}
	w := NewCodexWriter(homes, c.stateDir)
	cur := d.CurrentState()

	// Step 0: Pre-validate target BEFORE returning any active Mode B lease!
	switch p.Source {
	case "personal":
		if !c.personalStash.HasSlot(w, p.ID) {
			return nil, errors.New("目标本机账号不存在")
		}
		if err := c.personalStash.canSaveCurrent(w); err != nil {
			return nil, err
		}
	case "cloud":
		if !enrolled || srvURL == "" {
			return nil, errors.New("请先登录")
		}
		if cur.Mode == store.GrantLease && cur.GrantID == p.ID && !cur.Returning && !cur.OfflineWiped {
			return c.Snapshot(), nil
		}
		if err := c.checkCloudGrant(ctx, p.ID); err != nil {
			return nil, err
		}
	}

	if p.Source == "personal" && c.personalStash.list(w).ActiveID == p.ID && cur.GrantID == "" {
		return c.Snapshot(), nil
	}
	if p.Source == "cloud" && cur.GrantID == p.ID && !cur.OfflineWiped && !cur.Returning {
		c.lifeMu.Lock()
		live := c.confirm != nil && c.confirm.valid(c.clock()) && c.permitted()
		c.lifeMu.Unlock()
		if live {
			return c.Snapshot(), nil
		}
	}
	if cur.Mode == "lease" && cur.GrantID != p.ID {
		if _, err := c.returnCurrent(ctx); err != nil {
			if errors.Is(err, errDesktopBusy) {
				c.lifeMu.Lock()
				if p.Source == "personal" {
					c.desk.personal = p.ID
				} else {
					c.desk.cloud = p.ID
				}
				c.lifeMu.Unlock()
			}
			return nil, err
		}
	}
	if p.Source == "cloud" {
		if err := c.asksAgain(raw); err != nil {
			return nil, err
		}
		return c.selectCloud(p.ID)
	}
	// Pause further pushes first. Complete the remote request before
	// touching the desktop, so a slow request cannot cause two restarts.
	c.stopDaemonLocked()
	cur = d.CurrentState()
	pausedRemote := true
	if enrolled && srvURL != "" && cur.GrantID != "" && cur.Mode == store.GrantShare {
		pausedRemote = false
		c.mu.Lock()
		hc, _, hcErr := c.buildClientLocked()
		c.mu.Unlock()
		if hcErr == nil {
			rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			_, _, grants, swErr := SwitchRemoteGrant(rctx, srvURL, hc, "")
			cancel()
			hc.CloseIdleConnections()
			if swErr == nil {
				pausedRemote = true
				c.mu.Lock()
				c.cloudGrants = grants
				c.mu.Unlock()
			} else if strings.Contains(swErr.Error(), "独占租约") {
				// A concurrent Mode B lease arrived while pausing: abort immediately!
				return nil, swErr
			}
		}
	}
	// Atomically verify on actor that no Mode B lease arrived concurrently, stop running
	// desktop apps, clear Mode A share state, write personal slot, and relaunch desktop apps.
	if e := c.clearChoice(false); e != nil {
		if errors.Is(e, errDesktopBusy) {
			c.lifeMu.Lock()
			c.desk.personal = p.ID
			c.lifeMu.Unlock()
		}
		return nil, e
	}
	if _, err := c.switchPersonal(ctx, d, w, p.ID, !pausedRemote); err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.appendLogLocked("switch", "已切换至本机账号")
	c.mu.Unlock()

	snap := c.Snapshot()
	c.emit("snapshot", snap)
	return snap, nil
}

// useCardNames matches by card ID. The installed grant can predate a change
// of visibility, and at startup the server may not have replied yet.
func (s *LocalSnapshot) useCardNames(dir string) {
	// The server reads the grants and the accounts one after the other, so a
	// change in between gives both names at once. The account has the later one.
	if s.ExclusiveState != nil {
		for i := range s.CloudGrants {
			g := &s.CloudGrants[i]
			for _, a := range s.ExclusiveAccounts {
				if a.ID == g.AccountID && a.Email != g.Email {
					g.Email, g.Label = a.Email, store.TenantAccountName(a.Email)
				}
			}
		}
	}
	if !store.IsExclusiveID(s.Grant.AccountID) {
		return
	}
	if s.ExclusiveState != nil {
		for _, a := range s.ExclusiveAccounts {
			if a.ID == s.Grant.AccountID {
				s.Grant.Email = a.Email
				return
			}
		}
	}
	if names, err := offlineCardNames(dir); err != nil {
		s.Grant.Email = store.ExclusiveAlias(s.Grant.AccountID)
	} else if name := names[s.Grant.AccountID]; name != "" {
		s.Grant.Email = name
	}
}

// The installed grant may still contain an old email. Cache only the server's
// aliases, separately from the credentials and the hosting lifecycle.
func offlineCardNames(dir string) (map[string]string, error) {
	names := map[string]string{}
	raw, err := readRegularFile(filepath.Join(dir, "card-names.json"))
	if errors.Is(err, os.ErrNotExist) {
		return names, nil
	}
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(raw, &names); err != nil || names == nil {
		return nil, errors.New("无法读取账号显示名")
	}
	return names, nil
}

func rememberCardNames(dir string, state *store.ExclusiveState) error {
	names, err := offlineCardNames(dir)
	if err != nil {
		return err
	}
	changed := false
	for _, a := range state.ExclusiveAccounts {
		if a.HideInfo && names[a.ID] != a.Email {
			names[a.ID] = a.Email
			changed = true
		} else if !a.HideInfo && names[a.ID] != "" {
			delete(names, a.ID)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	raw, err := json.Marshal(names)
	if err != nil {
		return err
	}
	return atomicWriteFile(filepath.Join(dir, "card-names.json"), raw, 0600)
}
