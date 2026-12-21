package agent

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

const (
	busyLogin    = "登录可能仍在使用，请退出相关应用后重试"
	changedLogin = "登录或配置已变化，无法确认归属，已保留现场"
	badState     = "本机状态损坏或版本不受支持，已禁止自动写入"
	oldServer    = "服务端版本过旧，请升级服务端后重试"
	pendingHint  = "本机已停止，联网后需打开 ACCTS 完成归还"
	lostHint     = "授权已隔离，请联系管理员"
)

type TargetGrant struct {
	ServerURL string `json:"serverUrl"`
	TenantID  string `json:"tenantId"`
	DeviceID  string `json:"deviceId"`
	GrantID   string `json:"grantId"`
	Mode      string `json:"mode"`
}
type HomeOpState struct {
	Phase   string `json:"phase"`
	GrantID string `json:"grantId,omitempty"`
}
type LocalOp struct {
	ID    string                 `json:"id"`
	Kind  string                 `json:"kind"`
	Phase string                 `json:"phase"`
	Homes map[string]HomeOpState `json:"homes"`
}
type PendingReturn struct {
	DeviceID        string    `json:"deviceId"`
	GrantID         string    `json:"grantId"`
	AccountID       string    `json:"accountId"`
	Stage           string    `json:"stage"`
	FinalGeneration int64     `json:"finalGeneration"`
	Reason          string    `json:"reason"`
	ReceiptStatus   string    `json:"receiptStatus"`
	UpdatedAt       time.Time `json:"updatedAt"`
}
type HomeConflict struct {
	Path            string    `json:"path"`
	Reason          string    `json:"reason"`
	DetectedAt      time.Time `json:"detectedAt"`
	ExpectedAuthSHA string    `json:"expectedAuthSha"`
	ExpectedAbsent  bool      `json:"expectedAbsent"`
}
type HomeBaseline struct {
	AuthSHA      string    `json:"authSha"`
	ConfigSHA    string    `json:"configSha"`
	AuthAbsent   bool      `json:"authAbsent"`
	ConfigAbsent bool      `json:"configAbsent"`
	RecordedAt   time.Time `json:"recordedAt"`
}
type Lifecycle struct {
	Version       int                     `json:"version"`
	Intent        string                  `json:"intent"`
	Epoch         uint64                  `json:"epoch"`
	TargetGrant   *TargetGrant            `json:"targetGrant"`
	Op            *LocalOp                `json:"op"`
	PendingReturn *PendingReturn          `json:"pendingReturn"`
	Conflicts     map[string]HomeConflict `json:"conflicts"`
	Baselines     map[string]HomeBaseline `json:"baselines"`
	LastStopID    string                  `json:"lastStopId,omitempty"`
	Receipt       string                  `json:"receipt,omitempty"`
}
type LifecycleSnapshot struct {
	Intent                string            `json:"intent"`
	Epoch                 uint64            `json:"epoch"`
	HostMode              string            `json:"hostMode"`
	Phase                 string            `json:"phase"`
	PendingReturn         *PendingReturn    `json:"pendingReturn"`
	Conflicts             map[string]string `json:"conflicts"`
	StopProgress          string            `json:"stopProgress"`
	ServerUpgradeRequired bool              `json:"serverUpgradeRequired"`
	ProtocolVersion       int               `json:"protocolVersion"`
}

func emptyLife() Lifecycle {
	return Lifecycle{Version: 1, Intent: "stopped", Conflicts: map[string]HomeConflict{}, Baselines: map[string]HomeBaseline{}}
}
func validIntent(s string) bool { return s == "auto" || s == "stopped" || s == "session" }
func loadLifecycle(dir string) (Lifecycle, error) {
	l := emptyLife()
	b, err := readOptionalFile(filepath.Join(dir, "lifecycle.json"))
	if err != nil || b == nil {
		return l, err
	}
	var disk Lifecycle
	if json.Unmarshal(b, &disk) != nil || disk.Version != 1 || !validIntent(disk.Intent) || disk.Epoch == ^uint64(0) {
		return l, errors.New(badState)
	}
	if disk.Conflicts == nil {
		disk.Conflicts = l.Conflicts
	}
	if disk.Baselines == nil {
		disk.Baselines = l.Baselines
	}
	for h := range disk.Baselines {
		if !filepath.IsAbs(h) || resolveHome(filepath.Clean(h)) != h {
			return l, errors.New(badState)
		}
	}
	if op := disk.Op; op != nil {
		if op.ID == "" || op.Homes == nil {
			return l, errors.New(badState)
		}
		for h := range op.Homes {
			if !filepath.IsAbs(h) || resolveHome(filepath.Clean(h)) != h {
				return l, errors.New(badState)
			}
		}
	}
	if p := disk.PendingReturn; p != nil && (p.GrantID == "" || p.AccountID == "" || p.Reason != "stop" && p.Reason != "user_return") {
		return l, errors.New(badState)
	}
	return disk, nil
}
func (c *Core) lifecycleSnapshot() LifecycleSnapshot {
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	l := c.life
	s := LifecycleSnapshot{ProtocolVersion: 2, HostMode: c.HostMode, Intent: l.Intent, Epoch: l.Epoch, Conflicts: map[string]string{}, Phase: "idle", ServerUpgradeRequired: c.upgradeRequired}
	if l.PendingReturn != nil {
		p := *l.PendingReturn
		s.PendingReturn = &p
		s.Phase = "pending_return"
	}
	if c.confirm != nil {
		s.Phase = "active"
	}
	if l.Op != nil {
		s.Phase = l.Op.Phase
	}
	for path, conf := range l.Conflicts {
		s.Conflicts[path] = conf.Reason
		s.Phase = "conflict"
	}
	if c.stopping.Load() {
		s.StopProgress = "running"
	} else if l.LastStopID != "" && l.Intent == "stopped" {
		if l.Op != nil || len(l.Conflicts) > 0 {
			s.StopProgress = "unconfirmed"
		} else {
			s.StopProgress = "done"
		}
	} else {
		s.StopProgress = ""
	}
	return s
}

// lifeMu serializes lifecycle transitions and the local parts of v2
// callbacks. Never hold it during network I/O or while joining workers.
func (c *Core) saveLife() error {
	// stopHosting and clearChoice advance Epoch before their first write.
	if c.usageEvidence.Epoch != c.life.Epoch || c.usageEvidence.Active && !c.permitted() {
		c.freezeUsage()
	}
	if c.invalidLife {
		return errors.New(badState)
	}
	b, err := json.MarshalIndent(c.life, "", "  ")
	if err == nil {
		err = atomicWriteFile(filepath.Join(c.stateDir, "lifecycle.json"), b, 0600)
	}
	if err != nil {
		c.invalidate()
	}
	return err
}
func (c *Core) invalidate() {
	c.invalidLife = true
	c.conflict(c.stateDir, badState)
}
func (c *Core) conflict(h, reason string) error {
	c.freezeUsage()
	b := c.life.Baselines[h]
	c.life.Conflicts[h] = HomeConflict{h, reason, time.Now(), b.AuthSHA, b.AuthAbsent}
	c.mu.Lock()
	c.lastError = reason
	c.desktopHint = reason == busyLogin
	c.mu.Unlock()
	return errors.New(reason)
}
func (c *Core) lifeHomes() []string {
	c.mu.Lock()
	homes := slices.Clone(c.cfg.CodexHomes)
	c.mu.Unlock()
	homes = append(homes, slices.Sorted(maps.Keys(c.life.Baselines))...)
	if op := c.life.Op; op != nil {
		homes = append(homes, slices.Sorted(maps.Keys(op.Homes))...)
	}
	return DiscoverCodexHomes(homes)
}
func (c *Core) initializeLocal() error {
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	c.confirm = nil
	c.invalidLife = false
	c.upgradeRequired = false
	l, err := loadLifecycle(c.stateDir)
	c.life = l
	c.mu.Lock()
	cfgErr := c.loadConfig()
	c.cfg.CodexHomes = DiscoverCodexHomes(c.cfg.CodexHomes)
	d := c.newDaemon(c.identityGen, c.cfg.ServerURL, nil, "", c.cfg.CodexHomes)
	if c.authModeLocked() != "" {
		c.connectionState = "disconnected"
	} else {
		c.connectionState = "unenrolled"
	}
	c.daemon = d
	c.mu.Unlock()
	_, stashErr := c.personalStash.loadLocked()
	if err != nil || cfgErr != nil || stashErr != nil || d.loadErr != nil || (d.state.GrantID != "" && (d.state.AccountID == "" || d.state.Mode != "lease" && d.state.Mode != "share")) {
		c.invalidate()
		return nil
	}
	if len(c.cfg.CodexHomes) == 0 {
		c.invalidate()
		return nil
	}
	if err = c.locks.acquire(c.lifeHomes()); err != nil {
		return err
	}
	if c.LegacyV1 {
		return nil
	}
	if p := c.life.PendingReturn; p != nil {
		if p.DeviceID != "" && p.DeviceID != c.cfg.DeviceID || d.state.GrantID != "" && (p.GrantID != d.state.GrantID || p.AccountID != d.state.AccountID) {
			c.invalidate()
			return nil
		}
		if p.ReceiptStatus == "returned" && len(c.life.Conflicts) == 0 {
			if err := d.ClearLocalState(); err != nil {
				return err
			}
			c.life.PendingReturn = nil
			if err := c.saveLife(); err != nil {
				return err
			}
		} else {
			c.mu.Lock()
			c.lastError = pendingHint
			if p.ReceiptStatus == "lease_lost" {
				c.lastError = lostHint
			} else if p.Stage == "confirming" {
				c.lastError = "归还结果待核实"
			}
			c.mu.Unlock()
		}
	}
	if d.state.Returning && c.life.PendingReturn == nil {
		c.queueReturn(d.state, "user_return")
	}
	return c.cleanup(d)
}

func baseline(auth, cfg []byte) HomeBaseline {
	return HomeBaseline{optionalSHA(auth), optionalSHA(cfg), auth == nil, cfg == nil, time.Now()}
}
func (b HomeBaseline) matches(auth, cfg []byte) bool {
	return b.AuthAbsent == (auth == nil) && b.ConfigAbsent == (cfg == nil) && b.AuthSHA == optionalSHA(auth) && b.ConfigSHA == optionalSHA(cfg)
}
func readHome(h string) ([]byte, []byte, error) {
	a, ae := readOptionalFile(filepath.Join(h, "auth.json"))
	b, be := readOptionalFile(filepath.Join(h, "config.toml"))
	return a, b, errors.Join(ae, be)
}
func (c *Core) checkHomes(d *Daemon) error {
	return c.verifyFiles(d, c.DesktopRunning())
}
func (c *Core) verifyFiles(d *Daemon, running bool) error {
	st := d.CurrentState()
	for _, h := range c.lifeHomes() {
		a, b, err := readHome(h)
		m, me := ReadMarker(h)
		if running {
			c.conflict(h, busyLogin)
			continue
		}
		if err == nil && errors.Is(me, os.ErrNotExist) && c.life.Baselines[h].matches(a, b) && (st.OfflineWiped || st.GrantID == "" || !slices.Contains(d.Writer.TargetHomes(st.Mode), h)) {
			continue
		}
		if err == nil && me == nil && m.Phase == phaseManaged && !st.OfflineWiped && isProvenOwnedByGrant(m, a, st) && optionalSHA(b) == m.ConfigManagedSHA256 {
			continue
		}
		c.conflict(h, changedLogin)
	}
	if len(c.life.Conflicts) > 0 {
		return errors.Join(errors.New(changedLogin), c.saveLife())
	}
	return nil
}

func (c *Core) beginOp(kind, gid string, homes []string) error {
	c.freezeUsage()
	if c.life.Op == nil {
		c.life.Op = &LocalOp{ID: rand.Text(), Kind: kind, Phase: kind, Homes: map[string]HomeOpState{}}
	}
	for _, h := range homes {
		if _, ok := c.life.Op.Homes[h]; !ok {
			c.life.Op.Homes[h] = HomeOpState{kind, gid}
		}
	}
	return c.saveLife()
}

// cleanup is resumable even if the previous process never ran a shutdown
// handler. Pin expected originals before consuming any backup or marker.
func (c *Core) cleanup(d *Daemon) error {
	c.freezeUsage()
	c.confirm = nil
	if c.invalidLife {
		return errors.New(badState)
	}
	homes := c.lifeHomes()
	st := d.CurrentState()
	if err := c.beginOp("restoring", st.GrantID, homes); err != nil {
		return err
	}
	running := c.DesktopRunning()
	codexWriteMu.Lock()
	defer codexWriteMu.Unlock()
	leaseHome := ""
	for _, h := range homes {
		if m, err := ReadMarker(h); err == nil && m.Mode == "lease" {
			if leaseHome != "" {
				c.conflict(leaseHome, changedLogin)
				c.conflict(h, changedLogin)
			}
			leaseHome = h
		}
	}
	for _, h := range homes {
		progress := c.life.Op.Homes[h]
		if conflict, blocked := c.life.Conflicts[h]; blocked {
			c.mu.Lock()
			c.lastError = conflict.Reason
			c.desktopHint = conflict.Reason == busyLogin
			c.mu.Unlock()
			continue
		}
		err := c.recoverHome(h, d, &st, progress, running)
		if err != nil {
			c.conflict(h, err.Error())
		} else {
			c.life.Op.Homes[h] = HomeOpState{"clean", progress.GrantID}
		}
		if err := c.saveLife(); err != nil {
			return err
		}
	}
	if len(c.life.Conflicts) > 0 {
		return c.saveLife()
	}
	if st.GrantID != "" {
		st.OfflineWiped = true
		if st.Mode == "lease" && d.offlinePark == nil && !st.ReturnWiped && st.ReturnUploadedGen == 0 {
			c.conflict(homes[0], changedLogin)
			return c.saveLife()
		}
		var err error
		d.serial(func() { d.state = st; d.cachedShare = nil; err = d.saveLocalStateLocked() })
		if err != nil {
			return err
		}
	}
	c.life.Op = nil
	return c.saveLife()
}
func (c *Core) recoverHome(h string, d *Daemon, st *LocalState, progress HomeOpState, running bool) error {
	unknown := errors.New(changedLogin)
	auth, cfg, err := readHome(h)
	if err != nil {
		return unknown
	}
	m, err := ReadMarker(h)
	b, recorded := c.life.Baselines[h]
	if errors.Is(err, os.ErrNotExist) {
		if auth != nil {
			var doc CodexAuthFile
			if json.Unmarshal(auth, &doc) != nil || doc.Tokens.RefreshToken == vault.PlaceholderRefreshToken || c.personalStash.isManagedRefreshToken(auth, *st) {
				return unknown
			}
		}
		if recorded && (c.life.TargetGrant != nil || c.life.PendingReturn != nil || progress.Phase == "clean" || progress.Phase == "restoring_files") && !b.matches(auth, cfg) {
			return unknown
		}
		if st.GrantID != "" && !st.OfflineWiped && !st.ReturnWiped && slices.Contains(d.Writer.TargetHomes(st.Mode), h) && (!recorded || !b.matches(auth, cfg)) && progress.Phase != "applying" && progress.Phase != "clean" {
			return unknown
		}
		c.life.Baselines[h] = baseline(auth, cfg)
		return nil
	}
	if err != nil || m.ManagedBy != managedBy || m.Version < 0 || m.Version > 1 || m.GrantID == "" || m.AccountID == "" || m.Mode != "share" && m.Mode != "lease" || m.Phase != phaseManaged && m.Phase != phasePreparing && m.Phase != phaseRestoring {
		return unknown
	}
	if running {
		return errors.New(busyLogin)
	}

	if progress.Phase == "clean" || progress.GrantID != "" && progress.GrantID != m.GrantID {
		return unknown
	}
	if t := c.life.TargetGrant; t != nil && (t.GrantID != m.GrantID || t.Mode != m.Mode) {
		return unknown
	}
	if st.GrantID == "" || progress.Phase == "applying" && progress.GrantID == m.GrantID && st.OfflineWiped && st.Mode == "share" && st.GrantID != m.GrantID {
		*st = LocalState{GrantID: m.GrantID, AccountID: m.AccountID, Mode: m.Mode, Generation: m.Generation, ChatGPTUserID: m.ChatGPTUserID, ChatGPTAccountID: m.ChatGPTAccountID, LastRTHash: m.RefreshSHA256}
	}
	if st.GrantID != m.GrantID || st.Mode != m.Mode || st.AccountID != m.AccountID {
		return unknown
	}
	stash := d.Writer.homeStashDir(h)
	saved, ae := readOptionalFile(filepath.Join(stash, "auth.json.bak"))
	savedCfg, ce := readOptionalFile(filepath.Join(stash, "config.toml.bak"))
	if ae != nil || ce != nil {
		return unknown
	}
	if m.Phase == phaseRestoring && m.Version == 1 {
		if saved == nil && optionalSHA(auth) == m.OriginalAuthSHA {
			saved = auth
		}
		if savedCfg == nil && optionalSHA(cfg) == m.OriginalConfigSHA {
			savedCfg = cfg
		}
	}
	if m.Version == 0 && !m.ConfigCreatedByAgent && savedCfg == nil && m.Phase != phaseRestoring {
		return unknown
	}
	if m.Version == 1 && (optionalSHA(saved) != m.OriginalAuthSHA || optionalSHA(savedCfg) != m.OriginalConfigSHA) {
		return unknown
	}
	if optionalSHA(cfg) != m.ConfigManagedSHA256 && (m.Phase == phaseManaged || optionalSHA(cfg) != optionalSHA(savedCfg)) {
		return unknown
	}
	if m.Phase != phaseManaged && optionalSHA(auth) == optionalSHA(saved) {
		if m.Mode == "lease" && m.Phase == phasePreparing && d.offlinePark == nil && progress.Phase == "applying" {
			// Interrupted before publishing new credentials. No lease was installed.
			*st = LocalState{}
		} else if m.Mode == "lease" && d.offlinePark == nil && !st.ReturnWiped {
			return unknown
		}
	} else {
		toPark := auth
		if !isProvenOwnedByGrant(m, auth, *st) {
			// The durable queue can be one rename ahead of the marker. Never
			// use it to claim a different live login or replay an older version.
			p := d.pendingUpload
			if m.Mode != "lease" || p == nil || p.Generation <= m.Generation || p.Generation != st.Generation || p.GrantID != m.GrantID || p.AccountID != m.AccountID || optionalSHA(auth) != m.AuthSHA256 || !m.matchesLease(auth) {
				return unknown
			}
			toPark, err = json.Marshal(CodexAuthFile{Tokens: CodexAuthTokens{AccessToken: p.AccessToken, RefreshToken: p.RefreshToken, IDToken: p.IDToken, AccountID: p.ChatGPTAccountID}})
			if err != nil || !m.matchesLease(toPark) || hashToken(p.RefreshToken) != st.LastRTHash {
				return unknown
			}
		}
		if m.Mode == "lease" {
			if st.ChatGPTUserID == "" {
				st.ChatGPTUserID = m.ChatGPTUserID
			}
			if st.ChatGPTAccountID == "" {
				st.ChatGPTAccountID = m.ChatGPTAccountID
			}
			if err := parkLease(d, st, toPark); err != nil {
				return errors.New("无法安全暂存独占登录，已保留现场")
			}
		}
	}
	c.life.Baselines[h] = baseline(saved, savedCfg)
	c.life.Op.Homes[h] = HomeOpState{"restoring_files", m.GrantID}
	if err := c.saveLife(); err != nil {
		return err
	}
	if checkUnchanged(filepath.Join(h, "auth.json"), auth) != nil || checkUnchanged(filepath.Join(h, "config.toml"), cfg) != nil {
		return unknown
	}
	// Pin the same bytes that were just verified and (for a lease) parked.
	if optionalSHA(auth) != optionalSHA(saved) {
		m.AuthSHA256 = optionalSHA(auth)
	} else {
		m.AuthSHA256 = ""
	}
	if err := m.write(h, phaseRestoring); err != nil {
		return unknown
	}
	restored, err := d.Writer.restoreHome(h, m)
	if err != nil {
		return unknown
	}
	st.RestoredBackup = st.RestoredBackup || restored
	a, b2, err := readHome(h)
	if err != nil || !c.life.Baselines[h].matches(a, b2) {
		return unknown
	}
	return nil
}

func parkLease(d *Daemon, st *LocalState, raw []byte) error {
	var doc CodexAuthFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		return err
	}
	if hashToken(doc.Tokens.RefreshToken) != st.LastRTHash {
		st.Generation++
		st.ReturnUploadedGen = 0
		st.LastRTHash = hashToken(doc.Tokens.RefreshToken)
		msg := hub.AgentMessage{Type: "rt_upload", GrantID: st.GrantID, AccountID: st.AccountID, Generation: st.Generation, ChatGPTAccountID: st.ChatGPTAccountID, ChatGPTUserID: st.ChatGPTUserID, AccessToken: doc.Tokens.AccessToken, RefreshToken: doc.Tokens.RefreshToken, IDToken: doc.Tokens.IDToken, ATExpiresAt: st.ATExpiresAt}
		b, err := json.Marshal(msg)
		if err != nil {
			return err
		}
		if err = atomicWriteFile(d.pendingPath(), b, 0600); err != nil {
			return err
		}
		d.serial(func() { d.pendingUpload = &msg })
	}
	p := OfflinePark{GrantID: st.GrantID, AccountID: st.AccountID, Generation: st.Generation, ChatGPTAccountID: st.ChatGPTAccountID, ChatGPTUserID: st.ChatGPTUserID, ATExpiresAt: st.ATExpiresAt, ParkedAt: d.now().UTC().Format(time.RFC3339), Tokens: doc.Tokens}
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if err = atomicWriteFile(d.offlineParkPath(), data, 0600); err != nil {
		return err
	}
	if err = checkUnchanged(d.offlineParkPath(), data); err != nil {
		return err
	}
	d.serial(func() { d.offlinePark = &p; d.state = *st; err = d.saveLocalStateLocked() })
	return err
}
