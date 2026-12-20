package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

var (
	// ErrCoreNotReady is returned by Call while Run has not (yet) acquired the state
	// lock, or after Run has stopped.
	ErrCoreNotReady = errors.New("后台服务尚未就绪")
	// ErrCoreLocked is returned by Call (and WaitReady) when the most recent Run could
	// not acquire the stateDir lock, typically because another OliverACCTS instance or
	// `accts-agent run` is using the same data directory.
	ErrCoreLocked = errors.New("另一个 OliverACCTS 或 accts-agent run 正在运行")
	// ErrCoreRunning is returned by Run when another Run on the same Core is active.
	ErrCoreRunning = errors.New("后台服务已在运行")
)

// CoreMethods is the complete whitelist of operations accepted by Core.Call.
// Every transport (Unix socket, Wails in-process bindings) goes through this list.
var CoreMethods = []string{
	"get_snapshot",
	"check_update",
	"apply_update",
	"dismiss_desktop_hint",
	"export_diagnostics",
	"login",
	"logout",
	"enroll",
	"connect",
	"prepare_shutdown",
	"disconnect",
	"pull_now",
	"switch_account",
	"remove_personal_slot",
	"request_swap",
	"voluntary_return",
	"renew_cert",
	"restore_personal",
	"update_codex_homes",
	"update_preferences",
	"reset_identity",
}

// IsAllowedCoreMethod reports whether method is in CoreMethods.
func IsAllowedCoreMethod(method string) bool {
	return slices.Contains(CoreMethods, method)
}

type taggedDaemonEvent struct {
	gen uint64
	ev  DaemonEvent
}

type coreSubscriber struct {
	fn     func(event string, data any)
	active atomic.Bool
}

// Core owns the resident Daemon, the stateDir lock, personal-account watching and
// all UI operations. It is transport-agnostic: the Unix socket server (ServeUnix) and
// in-process desktop shells both drive it through Run, Call, Subscribe and Snapshot.
type Core struct {
	stateDir      string
	identityPath  string
	tokenPath     string
	personalStash *PersonalStash
	Desktop       *DesktopManager

	// PersonalWatchInterval is how often the primary CODEX_HOME login files are stat-polled
	// for automatic personal-account detection. Set before Run.
	PersonalWatchInterval time.Duration

	// UpdateHTTPClient overrides the HTTPS client used for self-update
	// downloads (tests). UpdateLauncher overrides spawning the detached
	// bundle swapper; it receives the swapper's positional arguments.
	UpdateHTTPClient *http.Client
	UpdateLauncher   func(args []string) error
	updating         atomic.Bool

	// opMu serializes all state-changing calls across concurrent UI clients.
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

	eventCh         chan taggedDaemonEvent
	grantsRefreshCh chan struct{}
	runCtx          context.Context

	// Lifecycle, guarded by mu. stateCh is closed and replaced on every change so
	// WaitReady can block without polling. calls tracks in-flight work admitted while
	// ready; Run drains it before releasing the state lock.
	running   bool
	ready     bool
	attempts  uint64 // Run invocations that got past the running check
	lockErr   error
	lockErrAt uint64 // attempt that produced lockErr
	stateCh   chan struct{}
	calls     sync.WaitGroup
	stopHooks map[uint64]func()
	hookSeq   uint64

	subMu  sync.Mutex
	subs   map[uint64]*coreSubscriber
	subSeq uint64
}

// NewCore loads ui-config.json from stateDir and prepares an idle Core. It does not
// take the stateDir lock; call Run for that.
func NewCore(stateDir, identityPath string, explicitHomes []string) (*Core, error) {
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return nil, err
	}
	_ = os.Chmod(stateDir, 0700)
	if identityPath == "" {
		identityPath = filepath.Join(stateDir, "device.pem")
	}
	c := &Core{
		stateDir:              stateDir,
		identityPath:          identityPath,
		tokenPath:             filepath.Join(stateDir, "device-token"),
		personalStash:         NewPersonalStash(stateDir),
		Desktop:               NewDesktopManager(nil),
		PersonalWatchInterval: 2 * time.Second,
		connectionState:       "unenrolled",
		cloudGrants:           []store.DeviceGrantView{},
		eventCh:               make(chan taggedDaemonEvent, 128),
		grantsRefreshCh:       make(chan struct{}, 1),
		stateCh:               make(chan struct{}),
		stopHooks:             make(map[uint64]func()),
		subs:                  make(map[uint64]*coreSubscriber),
		cfg: UIConfig{
			ServerURL:      defaultServerURLFromEnv(),
			CAPath:         strings.TrimSpace(os.Getenv("OLIVER_ACCTS_CA")),
			InsecureLocal:  strings.TrimSpace(os.Getenv("OLIVER_ACCTS_INSECURE_LOCAL")) == "1",
			PortalURL:      defaultPortalURLFromEnv(),
			NotifyExpiry:   true,
			BackgroundMode: true,
		},
	}
	c.loadConfig()
	if strings.TrimSpace(c.cfg.ServerURL) == "" {
		c.cfg.ServerURL = defaultServerURLFromEnv()
	}
	if strings.TrimSpace(c.cfg.PortalURL) == "" {
		c.cfg.PortalURL = defaultPortalURLFromEnv()
	}
	if len(explicitHomes) > 0 && len(c.cfg.CodexHomes) == 0 {
		c.cfg.CodexHomes = DiscoverCodexHomes(explicitHomes)
	}
	if len(c.cfg.CodexHomes) == 0 {
		c.cfg.CodexHomes = DiscoverCodexHomes(nil)
	}
	if c.cfg.DeviceName == "" {
		if h, err := os.Hostname(); err == nil {
			c.cfg.DeviceName = h
		}
	}
	c.daemon = c.newDaemon(c.identityGen, c.cfg.ServerURL, nil, "", c.cfg.CodexHomes)
	if c.authModeLocked() != "" {
		c.connectionState = "disconnected"
	}
	return c, nil
}

// StateDir returns the data directory this Core manages.
func (c *Core) StateDir() string { return c.stateDir }

// Run acquires the stateDir lock, captures any pre-existing personal login, starts the
// event pump, grants refresher and personal watcher, auto-connects if enrolled, and
// blocks until ctx is cancelled. On shutdown it stops the daemon, flushes Desktop,
// drains in-flight calls and releases the lock. Run returns nil after a normal
// shutdown and may be called again afterwards.
func (c *Core) Run(ctx context.Context) error {
	return c.run(ctx, nil)
}

// run is Run with an optional beforeReady hook that executes while the state lock is
// held, after the initial personal sync and before the daemon starts. A hook error
// aborts startup (releasing the lock) and is returned.
func (c *Core) run(ctx context.Context, beforeReady func() error) error {
	c.mu.Lock()
	if c.running {
		c.mu.Unlock()
		return ErrCoreRunning
	}
	c.running = true
	c.attempts++
	attempt := c.attempts
	c.lockErr = nil
	c.signalStateLocked()
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.running = false
		c.ready = false
		c.signalStateLocked()
		c.mu.Unlock()
	}()

	unlock, err := AcquireStateLock(c.stateDir)
	if err != nil {
		c.mu.Lock()
		c.lockErr = err
		c.lockErrAt = attempt
		c.mu.Unlock()
		return err
	}
	// Runs last: stop hooks (socket removal) happen while the lock is still held.
	defer unlock()
	defer c.runStopHooks()

	c.mu.Lock()
	c.runCtx = ctx
	shouldStart := c.isEnrolledLocked()
	c.mu.Unlock()

	// Capture any pre-existing personal login BEFORE the cloud daemon can push over auth.json.
	watchFP := c.personalFingerprint()
	initial, err := c.syncPersonal()
	if err != nil {
		c.mu.Lock()
		c.appendLogLocked("error", oauth.SanitizeError(err))
		c.mu.Unlock()
	}
	watchKey := personalSyncKey(initial)
	if err != nil {
		watchFP = personalFingerprint{} // Retry on the first watcher tick.
	}

	if beforeReady != nil {
		if err := beforeReady(); err != nil {
			return err
		}
	}

	var wg sync.WaitGroup
	wg.Go(func() { c.eventPump(ctx) })
	wg.Go(func() { c.grantsRefreshLoop(ctx) })
	wg.Go(func() { c.personalWatchLoop(ctx, watchFP, watchKey) })

	c.opMu.Lock()
	if shouldStart {
		if err := c.startDaemonLocked(); err != nil {
			c.mu.Lock()
			c.lastError = oauth.SanitizeError(err)
			c.appendLogLocked("error", c.lastError)
			c.mu.Unlock()
		}
	}
	c.mu.Lock()
	c.ready = ctx.Err() == nil
	c.signalStateLocked()
	c.mu.Unlock()
	c.opMu.Unlock()

	<-ctx.Done()

	c.mu.Lock()
	c.ready = false
	c.signalStateLocked()
	c.mu.Unlock()

	c.opMu.Lock()
	c.stopDaemonLocked()
	if c.Desktop != nil {
		_ = c.Desktop.Flush()
	}
	c.opMu.Unlock()
	wg.Wait()
	c.calls.Wait()
	return nil
}

// signalStateLocked wakes WaitReady callers. Requires c.mu.
func (c *Core) signalStateLocked() {
	close(c.stateCh)
	c.stateCh = make(chan struct{})
}

// Ready reports whether Run currently holds the state lock and accepts calls.
func (c *Core) Ready() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ready
}

// WaitReady blocks until Run holds the state lock and accepts calls. It returns
// ErrCoreLocked if a Run attempt that was in progress when WaitReady was called, or
// started afterwards, fails to take the lock; otherwise it returns ctx.Err(). A lock
// failure from an attempt that had already finished is ignored, so the common
// `go c.Run(ctx); c.WaitReady(ctx)` pattern never observes a stale error.
func (c *Core) WaitReady(ctx context.Context) error {
	c.mu.Lock()
	minAttempt := c.attempts
	if !c.running {
		minAttempt++
	}
	c.mu.Unlock()
	for {
		c.mu.Lock()
		ready, running, lockErr, lockErrAt, ch := c.ready, c.running, c.lockErr, c.lockErrAt, c.stateCh
		c.mu.Unlock()
		if ready {
			return nil
		}
		if lockErr != nil && !running && lockErrAt >= minAttempt {
			return ErrCoreLocked
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
	}
}

// enter admits one unit of work while Core is ready; Run waits for every admitted
// unit to call release before it releases the state lock.
func (c *Core) enter() (release func(), err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.ready {
		if c.lockErr != nil && !c.running {
			return nil, ErrCoreLocked
		}
		return nil, ErrCoreNotReady
	}
	c.calls.Add(1)
	var once sync.Once
	return func() { once.Do(c.calls.Done) }, nil
}

// addStopHook registers fn to run when the current Run shuts down, while the state
// lock is still held. The returned func unregisters it.
func (c *Core) addStopHook(fn func()) (remove func()) {
	c.mu.Lock()
	c.hookSeq++
	id := c.hookSeq
	c.stopHooks[id] = fn
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		delete(c.stopHooks, id)
		c.mu.Unlock()
	}
}

func (c *Core) runStopHooks() {
	c.mu.Lock()
	hooks := make([]func(), 0, len(c.stopHooks))
	for _, fn := range c.stopHooks {
		hooks = append(hooks, fn)
	}
	clear(c.stopHooks)
	c.mu.Unlock()
	for _, fn := range hooks {
		fn()
	}
}

// Call executes one whitelisted operation. It fails with ErrCoreNotReady or
// ErrCoreLocked unless Run holds the state lock. Every other error is passed through
// oauth.SanitizeError so no transport can leak credentials. Some methods (check_update)
// return partial data alongside an error.
func (c *Core) Call(ctx context.Context, method string, params json.RawMessage) (any, error) {
	if !IsAllowedCoreMethod(method) {
		return nil, errors.New(oauth.SanitizeText(fmt.Sprintf("未知操作: %s", method)))
	}
	release, err := c.enter()
	if err != nil {
		return nil, err
	}
	defer release()
	data, err := c.dispatch(ctx, method, params)
	if err != nil {
		return data, errors.New(oauth.SanitizeError(err))
	}
	return data, nil
}

// Subscribe registers fn for every event Core emits ("snapshot", "update_progress",
// "connection", "grant", "return_progress", "cert_expired", "revoked", ...). fn runs
// synchronously on the emitting goroutine without any Core lock held; it must not
// block for long and must not call mutating Call methods synchronously (the emitter
// may hold the operation lock). unsubscribe is idempotent and safe to call from fn.
func (c *Core) Subscribe(fn func(event string, data any)) (unsubscribe func()) {
	if fn == nil {
		return func() {}
	}
	sub := &coreSubscriber{fn: fn}
	sub.active.Store(true)
	c.subMu.Lock()
	c.subSeq++
	id := c.subSeq
	c.subs[id] = sub
	c.subMu.Unlock()
	return func() {
		if !sub.active.Swap(false) {
			return
		}
		c.subMu.Lock()
		delete(c.subs, id)
		c.subMu.Unlock()
	}
}

// emit delivers one event to a snapshot of the current subscribers without holding
// c.mu or c.subMu, so subscribers may re-enter Snapshot or unsubscribe.
func (c *Core) emit(event string, data any) {
	c.subMu.Lock()
	ids := make([]uint64, 0, len(c.subs))
	for id := range c.subs {
		ids = append(ids, id)
	}
	slices.Sort(ids) // deterministic, registration order
	subs := make([]*coreSubscriber, 0, len(ids))
	for _, id := range ids {
		subs = append(subs, c.subs[id])
	}
	c.subMu.Unlock()
	for _, sub := range subs {
		if sub.active.Load() {
			c.deliver(sub, event, data)
		}
	}
}

func (c *Core) deliver(sub *coreSubscriber, event string, data any) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("core subscriber panic on %q: %s", event, oauth.SanitizeText(fmt.Sprint(r)))
		}
	}()
	sub.fn(event, data)
}
