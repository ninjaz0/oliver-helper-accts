package agent

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	// The person signed in over the lease. Nobody has to ask for the return.
	Kept bool `json:"kept,omitempty"`
}
type HomeConflict struct {
	Path            string    `json:"path"`
	Reason          string    `json:"reason"`
	DetectedAt      time.Time `json:"detectedAt"`
	ExpectedAuthSHA string    `json:"expectedAuthSha"`
	ExpectedAbsent  bool      `json:"expectedAbsent"`
}
type HomeBaseline struct {
	PersonalSHA  string    `json:"personalSha,omitempty"`
	StoreSHA     string    `json:"storeSha,omitempty"`
	AuthSHA      string    `json:"authSha"`
	ConfigSHA    string    `json:"configSha"`
	AuthAbsent   bool      `json:"authAbsent"`
	ConfigAbsent bool      `json:"configAbsent"`
	RecordedAt   time.Time `json:"recordedAt"`
}
type Lifecycle struct {
	// A restart cannot give an interrupted startup check another interval.
	RecoveryCheck bool `json:"recoveryCheck,omitempty"`
	// Reserve the remaining time before checking. An unexpected exit cannot
	// safely distinguish a brief check from one that exhausted its allowance.
	CheckSpent     time.Duration           `json:"checkSpent,omitempty"`
	BudgetWait     *budgetWait             `json:"budgetWait,omitempty"`
	ReplacingGrant string                  `json:"replacingGrant,omitempty"`
	Version        int                     `json:"version"`
	Intent         string                  `json:"intent"`
	Epoch          uint64                  `json:"epoch"`
	TargetGrant    *TargetGrant            `json:"targetGrant"`
	Op             *LocalOp                `json:"op"`
	PendingReturn  *PendingReturn          `json:"pendingReturn"`
	Conflicts      map[string]HomeConflict `json:"conflicts"`
	Baselines      map[string]HomeBaseline `json:"baselines"`
	LastStopID     string                  `json:"lastStopId,omitempty"`
	Receipt        string                  `json:"receipt,omitempty"`
	// Set when the user leaves the cloud account on this device. The device
	// then ignores the server's exclusive selection until a new login or an
	// explicit cloud selection, even if the remote pause never arrived.
	ExclusiveHold bool `json:"exclusiveHold,omitempty"`
	// A session hosts until its user quits. After a crash it may go on, but not
	// once the computer was started again: SessionBoot is when that was, in Unix
	// seconds. Lost: the shell of a session process disappeared without quitting.
	SessionBoot int64 `json:"sessionBoot,omitempty"`
	SessionUp   int64 `json:"sessionUp,omitempty"` // how long it was on when this was saved
	SessionLost bool  `json:"sessionLost,omitempty"`
	// Quit are the ends that the user of a session has asked for, each question by
	// its own name. Until they ask for an account again, or take all of them back, no
	// program hosts, however this one ends, see QuitSession.
	Quit []string `json:"quit,omitempty"`
	// NotNow are cards whose sign-in, or whose installation, the user has cancelled.
	// Nothing installs these, others are, until somebody asks for one again or
	// another one has been installed here. See cancelled.
	NotNow []string `json:"notNow,omitempty"`
	// HoldsOlder is only on the disk: ExclusiveHold is there for programs up to
	// 0.7.3, which do not know Quit and NotNow.
	HoldsOlder bool `json:"holdsOlder,omitempty"`
}
type LifecycleSnapshot struct {
	WaitingForAccount     bool              `json:"waitingForAccount,omitempty"`
	Intent                string            `json:"intent"`
	Epoch                 uint64            `json:"epoch"`
	HostMode              string            `json:"hostMode"`
	Phase                 string            `json:"phase"`
	PendingReturn         *PendingReturn    `json:"pendingReturn"`
	Conflicts             map[string]string `json:"conflicts"`
	StopProgress          string            `json:"stopProgress"`
	DesktopPhase          string            `json:"desktopPhase,omitempty"`
	ServerUpgradeRequired bool              `json:"serverUpgradeRequired"`
	ProtocolVersion       int               `json:"protocolVersion"`
	ExclusiveHold         bool              `json:"exclusiveHold,omitempty"`
}

func (l *Lifecycle) discardLegacyBusy() {
	for h, conflict := range l.Conflicts {
		if conflict.Reason == busyLogin {
			delete(l.Conflicts, h)
		}
	}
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
	if disk.HoldsOlder {
		disk.ExclusiveHold, disk.HoldsOlder = false, false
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
	s := LifecycleSnapshot{DesktopPhase: c.desktopStatusLocked(), ProtocolVersion: 2, HostMode: c.HostMode, Intent: l.Intent, Epoch: l.Epoch, Conflicts: map[string]string{}, Phase: "idle", ServerUpgradeRequired: c.upgradeRequired}
	s.WaitingForAccount = l.BudgetWait != nil && c.permitted()
	s.ExclusiveHold = l.ExclusiveHold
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
	if w := c.life.BudgetWait; w != nil && (w.Epoch != c.life.Epoch || c.life.Intent == "stopped" || c.life.TargetGrant != nil || len(c.life.Conflicts) != 0) {
		c.life.BudgetWait = nil
	}
	// stopHosting and clearChoice advance Epoch before their first write.
	if c.usageEvidence.Epoch != c.life.Epoch || c.usageEvidence.Active && !c.permitted() {
		c.freezeUsage()
	}
	if c.invalidLife {
		return errors.New(badState)
	}
	err := c.writeLife()
	if err != nil {
		c.unsaved = true
		c.invalidate()
	}
	return err
}

// writeLife is saveLife for what can be tried again. Called with lifeMu held.
func (c *Core) writeLife() error {
	c.life.SessionBoot, c.life.SessionUp = 0, 0
	if c.life.Intent == "session" && len(c.life.Quit) == 0 {
		c.life.SessionBoot, c.life.SessionUp = c.bootTime(), int64(c.uptime()/time.Second)
	}
	disk := c.life
	if len(disk.Quit) > 0 || len(disk.NotNow) > 0 && !c.usesAccount() {
		disk.TargetGrant = nil // Those would go on with it once an update is over.
	}
	if len(disk.Quit) > 0 || len(disk.NotNow) > 0 {
		disk.HoldsOlder = !disk.ExclusiveHold
		disk.ExclusiveHold = true
	}
	if _, ok := disk.Conflicts[c.stateDir]; ok { // see invalidate
		disk.Conflicts = maps.Clone(disk.Conflicts)
		delete(disk.Conflicts, c.stateDir)
	}
	b, err := json.MarshalIndent(disk, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(c.stateDir, "lifecycle.json")
	if c.beforeWrite != nil {
		if err = c.beforeWrite(path); err != nil {
			return err
		}
	}
	return atomicWriteFile(path, b, 0600)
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
	c.mu.Unlock()
	return errors.New(reason)
}
func (c *Core) lifeHomes() []string {
	c.mu.Lock()
	homes := slices.Clone(c.cfg.CodexHomes)
	c.mu.Unlock()
	for _, h := range slices.Sorted(maps.Keys(c.life.Baselines)) {
		if _, err := os.Stat(h); errors.Is(err, os.ErrNotExist) && !slices.Contains(homes, h) {
			if _, conflict := c.life.Conflicts[h]; conflict {
				homes = append(homes, h)
			}
			continue
		}
		homes = append(homes, h)
	}
	if op := c.life.Op; op != nil {
		homes = append(homes, slices.Sorted(maps.Keys(op.Homes))...)
	}
	return DiscoverCodexHomes(homes)
}
func (c *Core) initializeLocal(ticket *updateTicket) error {
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	c.confirm, c.asking = nil, nil
	c.resumed = false
	c.invalidLife, c.unsaved = false, false
	c.upgradeRequired = false
	l, err := loadLifecycle(c.stateDir)
	c.life = l
	same := c.sameSession()
	c.sessionLost, c.life.SessionLost = same && l.SessionLost, false
	c.mu.Lock()
	cfgErr := c.readConfig(true)
	c.cfg.CodexHomes = DiscoverCodexHomes(c.cfg.CodexHomes)
	d := c.newDaemon(c.identityGen, 0, c.cfg.ServerURL, nil, "", c.cfg.CodexHomes)
	if c.authModeLocked() != "" {
		c.connectionState = "disconnected"
	} else {
		c.connectionState = "unenrolled"
	}
	c.daemon = d
	if w := c.life.BudgetWait; w != nil && (c.life.Intent != "auto" || c.HostMode == "session" || !w.matches(c.cfg, c.life.Epoch)) {
		c.life.BudgetWait = nil
	}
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
	d.serial(func() { err = d.recoverPush() })
	if err != nil {
		return err
	}
	if d.state.Cleanup != nil {
		if err = d.resumeCleanup(); err != nil {
			return err
		}
		if d.state.ReturnWiped {
			return nil
		}
	}
	// RC1 persisted a process observation as a file ownership conflict.
	// Keep the journal, expected contents and all actual ownership failures.
	c.life.discardLegacyBusy()
	c.dropSolvedConflicts(d.state)
	if p := c.life.PendingReturn; p != nil {
		if p.DeviceID != "" && p.DeviceID != c.cfg.DeviceID || d.state.GrantID != "" && (p.GrantID != d.state.GrantID || p.AccountID != d.state.AccountID) {
			c.invalidate()
			return nil
		}
		if p.ReceiptStatus == "returned" || p.ReceiptStatus == "revoked" {
			if err := c.cleanup(d, true); err != nil {
				return err
			}
			if len(c.life.Conflicts) > 0 || c.life.Op != nil {
				return nil
			}
			if p.ReceiptStatus == "revoked" {
				if err := d.keepPark(); err != nil {
					return err
				}
			}
			if err := d.ClearLocalState(); err != nil {
				return err
			}
			c.life.PendingReturn = nil
			return c.saveLife()
		} else {
			c.mu.Lock()
			c.lastError = pendingHint
			if p.ReceiptStatus == "lease_lost" {
				c.lastError = lostHint
			} else if p.Stage == "confirming" {
				c.lastError = "归还结果待核实"
			}
			c.mu.Unlock()
			c.returnKept()
		}
	}
	if d.state.Returning && c.life.PendingReturn == nil {
		c.queueReturn(d.state, "user_return")
	}
	// Whoever has quit gets their own login back, whatever else could go on.
	ended := func() error {
		c.life.SessionLost, c.life.RecoveryCheck = false, false
		return c.cleanup(d, false)
	}
	if len(c.life.Quit) > 0 {
		return ended()
	}
	// The ticket of an update knows how much of an unfinished check is left.
	handled, err := c.resumeUpdate(ticket, d)
	if err != nil || handled && c.asking == nil {
		return err
	}
	if !handled && (c.HostMode == "embedded" || c.HostMode == "session") && l.restarted(c.uptime()) {
		c.life.Quit = []string{"restart"} // Turning the computer off ends a session as well.
		return ended()
	}
	if !handled && (c.life.RecoveryCheck || !c.askFirstAtStart(d) && !(same && c.askFirstInSession(d))) {
		return c.cleanup(d, false)
	}
	c.life.RecoveryCheck = true
	return c.saveLife()
}

func baseline(auth, cfg []byte) HomeBaseline {
	b := HomeBaseline{AuthSHA: optionalSHA(auth), ConfigSHA: optionalSHA(cfg), AuthAbsent: auth == nil, ConfigAbsent: cfg == nil, RecordedAt: time.Now()}
	// A desktop token refresh is acceptable only with the same complete
	// account + user identity. Hash-only or email-only slots cannot prove it.
	if id, ui, acc, ok := personalIdentity(auth); ok && ui.ChatGPTUserID != "" && acc != "" && ui.ChatGPTAccountID == acc {
		b.PersonalSHA = fileSHA256([]byte(id))
	}
	if store, err := credentialStore(cfg); err == nil {
		b.StoreSHA = fileSHA256([]byte("absent"))
		if store.present() {
			b.StoreSHA = fileSHA256([]byte("present:" + store.value))
		}
	}
	return b
}

// Only refresh a completed baseline. Recovery in the middle of a rename
// still requires the exact bytes pinned in the journal.
func (c *Core) acceptsBaseline(h string, auth, cfg []byte, st LocalState) bool {
	b, ok := c.life.Baselines[h]
	if !ok {
		return false
	}
	if b.matches(auth, cfg) {
		return true
	}
	if op := c.life.Op; op != nil && (op.Homes[h].Phase == "restoring_files" || op.Homes[h].Phase == "applying") {
		return false
	}
	next := baseline(auth, cfg)
	sameConfig := b.matchesConfig(cfg) || b.StoreSHA != "" && next.StoreSHA == b.StoreSHA
	sameLogin := b.AuthAbsent == next.AuthAbsent && b.AuthSHA == next.AuthSHA ||
		b.PersonalSHA != "" && next.PersonalSHA == b.PersonalSHA && !c.personalStash.isManagedRefreshToken(auth, st)
	if !sameConfig || !sameLogin {
		return false
	}
	c.life.Baselines[h] = next
	return true
}
func (b HomeBaseline) matches(auth, cfg []byte) bool {
	return b.AuthAbsent == (auth == nil) && b.AuthSHA == optionalSHA(auth) && b.matchesConfig(cfg)
}
func (b HomeBaseline) matchesConfig(cfg []byte) bool {
	return b.ConfigAbsent == (cfg == nil) && b.ConfigSHA == optionalSHA(cfg)
}
func readHome(h string) ([]byte, []byte, error) {
	a, ae := readOptionalFile(filepath.Join(h, "auth.json"))
	b, be := readOptionalFile(filepath.Join(h, "config.toml"))
	return a, b, errors.Join(ae, be)
}
func (c *Core) verifyFiles(d *Daemon) error {
	st := d.CurrentState()
	for _, h := range c.lifeHomes() {
		a, b, err := readHome(h)
		m, me := ReadMarker(h)
		// An unfinished save or a possible copy can delay confirmation. A
		// home already handed back to its owner needs no conflict resolution.
		if c.keptLogin() && errors.Is(me, os.ErrNotExist) && st.OfflineWiped {
			if err != nil || !c.isLocalLogin(a, st) {
				return errors.New(pendingHint)
			}
			continue
		}
		if err == nil && errors.Is(me, os.ErrNotExist) && c.acceptsBaseline(h, a, b, st) && (st.OfflineWiped || st.GrantID == "" || !slices.Contains(d.Writer.TargetHomes(st.Mode), h)) {
			continue
		}
		if err == nil && me == nil && m.Phase == phaseManaged && !st.OfflineWiped && isProvenOwnedByGrant(m, a, st) && m.acceptsConfig(b) {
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
	c.recordOp(kind, gid, homes)
	return c.saveLife()
}

func (c *Core) recordOp(kind, gid string, homes []string) {
	if kind == "applying" && c.life.Op == nil && c.usageEvidence.GrantID == gid && c.usageEvidence.Epoch == c.life.Epoch {
		if !c.usageEvidence.OpInProgress {
			c.pauseUsage(gid)
		}
	} else {
		c.freezeUsage()
	}
	if c.life.Op == nil {
		c.life.Op = &LocalOp{ID: rand.Text(), Kind: kind, Phase: kind, Homes: map[string]HomeOpState{}}
	}
	for _, h := range homes {
		if _, ok := c.life.Op.Homes[h]; !ok {
			c.life.Op.Homes[h] = HomeOpState{kind, gid}
		}
	}
}

// cleanup is resumable even if the previous process never ran a shutdown
// handler. Pin expected originals before consuming any backup or marker.
// ended means that the hosted login is over or the user explicitly asked for it.
func (c *Core) cleanup(d *Daemon, ended bool) error { return c.cleanupFor(d, ended, ended) }

// cleanupFor lets a caller that goes on to host insist on files as they were
// left, see releases.
func (c *Core) cleanupFor(d *Daemon, ended, release bool) error {
	c.freezeUsage()
	// Asking the app to quit releases lifeMu. An answer that arrives then can
	// still bring the deadline of a deferred cleanup forward.
	if ended {
		c.desk.waitConfirm = nil
	} else if c.confirm != nil {
		c.desk.waitConfirm = c.confirm
	}
	if a := c.asking; a != nil {
		// The program ends in order, or something else interrupts the check. The
		// next one may use what is left. Only a crash cannot tell how much that is.
		a.advance(c.clock())
		c.life.CheckSpent, c.life.RecoveryCheck = a.total, false
	}
	c.confirm, c.asking = nil, nil
	c.desk.hold = (c.desk.follow || !ended && c.life.TargetGrant != nil) && c.life.PendingReturn == nil && c.life.Intent != "stopped" && !c.handoff.Load() &&
		(c.HostMode != "session" || c.parent.Load())
	c.cleaning++
	err := c.restoreHomes(d, false, ended, release)
	c.cleaning--
	c.desk.hold = false
	if c.life.Op == nil {
		c.desk.waitConfirm = nil
	}
	return err
}

// restoreHomes is also used within a confirmed identity change. In that case
// the caller already owns the desktop transition and the new confirmation.
func (c *Core) restoreHomes(d *Daemon, desktopHeld, interrupt, release bool) error {
	if c.invalidLife {
		return errors.New(badState)
	}
	homes := c.lifeHomes()
	st := d.CurrentState()
	c.recordOp("restoring", st.GrantID, homes)
	// Only a deferred loss of contact may be reconsidered. Remember an
	// escalation before asking the desktop to quit, including across a crash.
	if interrupt && c.life.Op.Kind == "restoring" {
		c.life.Op.Kind = "required_restore"
	}
	if err := c.saveLife(); err != nil {
		return err
	}
	op := c.life.Op
	release = c.releases(st, release)
	if release {
		for _, h := range homes {
			delete(c.life.Conflicts, h)
		}
	}
	leaseHome := ""
	changing, keeping, quit := map[string]bool{}, map[string]bool{}, false
	keeps := func(h string, m *ManagedMarker) bool {
		auth, err := readOptionalFile(filepath.Join(h, "auth.json"))
		return err == nil && c.takenBack(m, auth, st)
	}
	for _, h := range homes {
		m, err := ReadMarker(h)
		if err != nil {
			if release {
				probe := st
				if c.recoverHome(h, d, &probe, c.life.Op.Homes[h], true) != nil {
					touches, _ := c.releaseHome(h, d, st, true)
					quit = quit || touches
				}
			}
			continue
		}
		if _, blocked := c.life.Conflicts[h]; !blocked {
			// Verify ownership and backups before disturbing any app. Repeat
			// the check after quit, including any last-minute lease rotation.
			probe := st
			err := c.recoverHome(h, d, &probe, c.life.Op.Homes[h], true)
			if err != nil && release {
				var touches bool
				if touches, err = c.releaseHome(h, d, st, true); err == nil {
					changing[h] = true
					quit = quit || touches
					continue
				}
			}
			if err != nil {
				c.conflict(h, err.Error())
			} else {
				changing[h] = true
				keeping[h] = keeps(h, m)
				quit = quit || !keeping[h] // ChatGPT may go on with the person's own login
			}
		}
		if m.Mode == "lease" {
			if leaseHome != "" {
				c.conflict(leaseHome, changedLogin)
				c.conflict(h, changedLogin)
			}
			leaseHome = h
		}
	}
	if quit && !desktopHeld {
		if c.desk.phase == "waiting_cleanup" && !c.desk.retry && !interrupt {
			return c.saveLife()
		}
		finish, err := c.enterDesktopLocked(context.Background(), "cleanup", interrupt)
		if errors.Is(err, errDesktopBusy) {
			c.desk.waitRelease = release
			return c.saveLife()
		}
		if err != nil {
			return err
		}
		defer finish()
		next := d.CurrentState()
		if c.life.Op != op || c.invalidLife || next.GrantID != st.GrantID || next.AccountID != st.AccountID || next.Mode != st.Mode {
			return context.Canceled
		}
		st = next
		// A pending return may have appeared while the desktop was closing.
		release = release && c.releases(st, true)
	}
	codexWriteMu.Lock()
	defer codexWriteMu.Unlock()
	for _, h := range homes {
		progress := c.life.Op.Homes[h]
		if conflict, blocked := c.life.Conflicts[h]; blocked {
			c.mu.Lock()
			c.lastError = conflict.Reason
			c.mu.Unlock()
			continue
		}
		if m, e := ReadMarker(h); e == nil && (!changing[h] || keeping[h] && !keeps(h, m)) {
			c.conflict(h, changedLogin)
			continue
		}
		err := c.recoverHome(h, d, &st, progress, false)
		if err != nil && release {
			var touches bool
			if touches, err = c.releaseHome(h, d, st, true); touches && !quit {
				err = errors.New(changedLogin) // ChatGPT was not asked to close for that
			}
			if err == nil {
				_, err = c.releaseHome(h, d, st, false)
			}
		}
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
		// The server confirmed the return, so the copy may already be retired.
		p := c.life.PendingReturn
		settled := p != nil && (p.ReceiptStatus == "returned" || p.ReceiptStatus == "revoked") && p.GrantID == st.GrantID
		if st.Mode == "lease" && !settled && !c.keptLogin() && d.offlinePark == nil && !st.ReturnWiped && st.ReturnUploadedGen == 0 {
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
	c.life.RecoveryCheck = false
	c.life.CheckSpent = 0
	c.life.ReplacingGrant = ""
	return c.saveLife()
}

// isLocalLogin reports whether an auth.json without a marker belongs to this
// computer, so that a takeover may back it up and put it back later. That needs
// no ChatGPT account: it may hold an API key, or nothing after a sign-out. Only
// a login known to come from the server, or an unreadable file, is refused.
func (c *Core) isLocalLogin(auth []byte, st LocalState) bool {
	if auth == nil {
		return true
	}
	var doc CodexAuthFile
	return json.Unmarshal(auth, &doc) == nil && strings.TrimSpace(doc.Tokens.RefreshToken) != vault.PlaceholderRefreshToken && !c.personalStash.isManagedRefreshToken(auth, st)
}

func (c *Core) recoverHome(h string, d *Daemon, st *LocalState, progress HomeOpState, probe bool) error {
	unknown := errors.New(changedLogin)
	auth, cfg, err := readHome(h)
	if err != nil {
		return unknown
	}
	m, err := ReadMarker(h)
	b, recorded := c.life.Baselines[h]
	if errors.Is(err, os.ErrNotExist) {
		if !c.keptLogin() && !c.isLocalLogin(auth, *st) {
			return unknown
		}
		// Whatever the person does with an own login that stays is all right.
		if recorded && !c.keptLogin() && (c.life.TargetGrant != nil || c.life.BudgetWait != nil || c.life.PendingReturn != nil || progress.Phase == "clean" || progress.Phase == "restoring_files") && !c.acceptsBaseline(h, auth, cfg, *st) {
			return unknown
		}
		if st.GrantID != "" && !c.keptLogin() && !st.OfflineWiped && !st.ReturnWiped && slices.Contains(d.Writer.TargetHomes(st.Mode), h) && (!recorded || !b.matches(auth, cfg)) && progress.Phase != "applying" && progress.Phase != "clean" {
			return unknown
		}
		if !probe {
			c.life.Baselines[h] = baseline(auth, cfg)
		}
		return nil
	}
	if err != nil || m.ManagedBy != managedBy || m.Version < 0 || m.Version > 1 || m.GrantID == "" || m.AccountID == "" || m.Mode != "share" && m.Mode != "lease" || m.Phase != phaseManaged && m.Phase != phasePreparing && m.Phase != phaseRestoring {
		return unknown
	}

	// Only the primary home can hold a lease. After a confirmed revocation,
	// let releaseHome preserve a stray copy without parking it as the original.
	if p := c.life.PendingReturn; p != nil && p.ReceiptStatus == "revoked" && m.Mode == "lease" && h != d.Writer.PrimaryHome() {
		return unknown
	}
	if progress.Phase == "clean" || progress.GrantID != "" && progress.GrantID != m.GrantID {
		return unknown
	}
	if t := c.life.TargetGrant; t != nil && (t.GrantID != m.GrantID || t.Mode != m.Mode) {
		// A verified handoff may be interrupted before the old share was
		// restored. Ownership still has to match both local state and marker.
		if c.life.ReplacingGrant != m.GrantID || st.Mode != "share" || st.GrantID != m.GrantID || st.AccountID != m.AccountID || progress.GrantID != st.GrantID {
			return unknown
		}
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
	if c.takenBack(m, auth, *st) {
		if probe {
			return nil
		}
		return c.keepSignIn(h, d, st, auth, cfg)
	}
	// A crash can leave a merged config on disk after consuming the old
	// backup. Only the exact result pinned in the restore journal counts.
	configDone := recorded && progress.Phase == "restoring_files" && m.Phase == phaseRestoring && b.matchesConfig(cfg)
	if !configDone && !m.ConfigCreatedByAgent && savedCfg == nil {
		return unknown
	}
	if m.Version == 1 && (optionalSHA(saved) != m.OriginalAuthSHA ||
		optionalSHA(savedCfg) != m.OriginalConfigSHA && !(configDone && savedCfg == nil)) {
		return unknown
	}
	config := configRestore{before: cfg, after: savedCfg}
	if configDone {
		config.after = cfg
	} else if optionalSHA(cfg) != m.ConfigManagedSHA256 && (m.Phase == phaseManaged || optionalSHA(cfg) != optionalSHA(savedCfg)) {
		if !m.acceptsConfig(cfg) {
			return unknown
		}
		config.after, err = restoreStoreSetting(cfg, savedCfg)
		if err != nil || progress.Phase == "restoring_files" && !b.matchesConfig(config.after) {
			return unknown
		}
	}
	// While the original goes back, a missing login is one that got lost on the
	// way. At any other time the person may have signed out.
	lost := m.Phase == phaseRestoring && auth == nil && saved != nil
	if m.Phase != phaseManaged && optionalSHA(auth) == optionalSHA(saved) || lost {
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
		if probe {
			return nil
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
	if probe {
		return nil
	}
	c.life.Baselines[h] = baseline(saved, config.after)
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
	if err := d.Writer.writeMarker(h, m, phaseRestoring); err != nil {
		return unknown
	}
	restored, err := d.Writer.restoreHomeWithConfig(h, m, &config)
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

// takenBack reports that the person signed in over the account. Before
// and after hosting the original itself is there, which is no sign of that.
func (c *Core) takenBack(m *ManagedMarker, auth []byte, st LocalState) bool {
	if m.Version != 1 || auth == nil || m.Phase != phaseManaged && optionalSHA(auth) == m.OriginalAuthSHA || !c.isLocalLogin(auth, st) {
		return false
	}
	kind := classifyLogin(m, auth, st)
	// Once revoked, leave an ambiguous same-identity login exactly where
	// it is. Only the original backup moves. Never park the live bytes.
	p := c.life.PendingReturn
	return kind == loginPersonal || kind == loginUnclear && m.matchesLease(auth) &&
		p != nil && p.ReceiptStatus == "revoked" && p.GrantID == m.GrantID && p.AccountID == m.AccountID
}

// keepSignIn leaves a home to the person who signed in there. The original
// moves aside, and hosting starts again only when the person says so.
func (c *Core) keepSignIn(h string, d *Daemon, st *LocalState, auth, cfg []byte) error {
	if st.Mode == "lease" {
		// The sign-in has replaced the token that the server waits for. The
		// queue may still have it.
		if parked, err := d.parkQueued(); err != nil || !parked && d.pendingUpload != nil {
			return errors.New("无法安全暂存独占登录，已保留现场")
		}
		c.queueReturn(*st, "stop")
		c.life.PendingReturn.Kept = true
	}
	c.life.Intent, c.life.TargetGrant = "stopped", nil
	c.life.Baselines[h] = baseline(auth, cfg)
	c.life.Op.Homes[h] = HomeOpState{"restoring_files", st.GrantID}
	if err := c.saveLife(); err != nil {
		return err
	}
	if checkUnchanged(filepath.Join(h, "auth.json"), auth) != nil || archiveStash(d.Writer.homeStashDir(h)) != nil ||
		d.Writer.change(filepath.Join(h, managedMarkerFile), nil, false) != nil {
		return errors.New(changedLogin)
	}
	c.returnKept()
	return nil
}

func (c *Core) keptLogin() bool { return c.life.PendingReturn != nil && c.life.PendingReturn.Kept }

// returnKept has the return go on without a click.
func (c *Core) returnKept() {
	if c.keptLogin() && c.life.PendingReturn.ReceiptStatus != "revoked" {
		select {
		case c.returnRequests <- c.life.Epoch:
		default:
		}
	}
}

// leaseGone reports that this computer has no copy of a lease any more, so that
// there is nothing left to give back.
func (c *Core) leaseGone(d *Daemon, p PendingReturn) bool {
	st := d.CurrentState()
	if st.GrantID != "" && (st.GrantID != p.GrantID || st.AccountID != p.AccountID) {
		return false
	}
	for _, path := range []string{d.offlineParkPath(), d.pendingPath()} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	lease := ManagedMarker{Mode: "lease", ChatGPTAccountID: st.ChatGPTAccountID, ChatGPTUserID: st.ChatGPTUserID}
	for _, h := range c.lifeHomes() {
		auth, err := readOptionalFile(filepath.Join(h, "auth.json"))
		if _, marker := ReadMarker(h); err != nil || !errors.Is(marker, os.ErrNotExist) || !c.isLocalLogin(auth, st) {
			return false
		}
		// After ClearLocalState only the final journal write may be left.
		if st.GrantID != "" && classifyLogin(&lease, auth, st) != loginPersonal {
			return false
		}
	}
	return true
}

// dropSolvedConflicts has a start look again at an original that did not get
// back, and at a login that is the person's own by now.
func (c *Core) dropSolvedConflicts(st LocalState) {
	for h := range c.life.Conflicts {
		m, err := ReadMarker(h)
		if err != nil {
			continue
		}
		auth, err := readOptionalFile(filepath.Join(h, "auth.json"))
		if err == nil && (m.Phase == phaseRestoring && (auth == nil || m.ownsAuth(auth)) || c.takenBack(m, auth, st) ||
			m.Version == 1 && m.Phase != phaseManaged && auth != nil && optionalSHA(auth) == m.OriginalAuthSHA) {
			delete(c.life.Conflicts, h)
		}
	}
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
