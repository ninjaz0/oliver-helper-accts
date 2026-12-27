package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agentusage"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/report"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

var (
	// ErrCoreNotReady is returned by Call while Run has not (yet) acquired the state
	// lock, or after Run has stopped.
	ErrCoreNotReady = errors.New("后台服务尚未就绪")
	// ErrCoreLocked is returned by Call (and WaitReady) when the most recent Run could
	// not acquire the stateDir lock, typically because another OliverACCTS instance or
	// another process is using the same data directory.
	ErrCoreLocked = errors.New("另一个 Oliver ACCTS 正在运行")
	// ErrCoreRunning is returned by Run when another Run on the same Core is active.
	ErrCoreRunning = errors.New("后台服务已在运行")
)

// CoreMethods is the complete whitelist of operations accepted by Core.Call.
// Every transport (Unix socket, Wails in-process bindings) goes through this list.
var CoreMethods = []string{
	"hello", "stop_hosting", "retry_pending_return", "resolve_conflict", "set_hosting_intent",
	"stop_hosting_if_match", "retry_pending_return_if_match", "update_preferences_if_match",
	"get_snapshot", "checkup_state",
	"prepare_update", "set_update_lock",
	"retry_desktop",
	"export_diagnostics", "retry_crash_report", "get_pending_crashes", "dismiss_crash", "preview_report", "submit_report", "get_report_outbox", "delete_queued_report",
	"login", "login_at_server", "logout_if_match", "return_if_match", "switch_account_if_match", "set_codex_homes_if_match",
	"logout",
	"connect",
	"prepare_shutdown",
	"disconnect",
	"pull_now",
	"switch_account",
	"remove_personal_slot",
	"request_swap", "set_exclusive_current", "set_exclusive_auto_switch", "exclusive_secret", "refresh_exclusive", "ip_continue",
	"announcements", "announcement_read",
	"shop_get", "shop_buy", "shop_payment", "shop_seen", "shop_payment_link", "register", "register_at_server", "can_register",
	"exclusive_login_start", "exclusive_login_status", "exclusive_login_secret", "exclusive_login_fail", "exclusive_login_cancel",
	"voluntary_return",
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
	run uint64 // the stream that it comes from, 0 for a daemon that only holds state
	ev  DaemonEvent
}

type delivery struct {
	event string
	data  any
}
type coreSubscriber struct {
	queue  chan delivery
	stop   chan struct{}
	fn     func(event string, data any)
	active atomic.Bool
}

// Core owns the resident Daemon, the stateDir lock, personal-account watching and
// all UI operations. It is transport-agnostic: the Unix socket server (ServeUnix) and
// in-process desktop shells both drive it through Run, Call, Subscribe and Snapshot.
type Core struct {
	usage                 *agentusage.Runtime
	usageRev              atomic.Uint64
	usageRunID            string
	usageEvidence         agentusage.Evidence
	usageChangingIdentity atomic.Bool

	reports      Reporter
	reportWake   chan struct{}
	HostMode     string
	SystemLaunch bool
	stopping     atomic.Bool
	beforeWrite  func(string) error // tests only
	Now, NowMono func() time.Time
	// Steady is for terms, see steadyClock. Unlike NowMono it goes on during sleep.
	Steady func() time.Time
	// AskFirst is how long a login may stay while the server is asked about it.
	AskFirst                     time.Duration
	DesktopRunning               func() bool
	lifeMu                       sync.Mutex
	life                         Lifecycle
	invalidLife, upgradeRequired bool
	confirm                      *confirmation
	asking                       *asking // see ask_first.go
	cleaning                     int     // cleanups under way, which let go of lifeMu now and then
	parent                       atomic.Bool
	viewers                      atomic.Int32
	locks                        homeLocks
	cancelStream                 context.CancelFunc
	cancelRun                    context.CancelFunc
	runDone                      chan struct{}

	stateDir      string
	tokenPath     string
	personalStash *PersonalStash
	Desktop       *DesktopManager
	desk          desktopTransition

	// PersonalWatchInterval is how often the primary CODEX_HOME login files are stat-polled
	// for automatic personal-account detection. Set before Run.
	PersonalWatchInterval time.Duration
	// KeptReturnInterval is how often a return goes on by itself after the
	// person signed in over a lease.
	KeptReturnInterval time.Duration

	// OpenAI is where this computer renews its own logins to exclusive cards.
	OpenAI *oauth.Client
	cards  *cardKeeper

	// handoff stops all changes while an update replaces this program.
	// keepHosted leaves the hosted login in place at the end of Run, and resumed
	// tells that this Core still has to go on with one. See update_ticket.go.
	handoff    atomic.Bool
	keepHosted atomic.Bool
	resumed    bool // guarded by lifeMu
	// The last session ended because its shell crashed, see Lifecycle.SessionLost.
	sessionLost bool  // guarded by lifeMu
	leaving     bool  // guarded by lifeMu, the shell quits in order
	lastEnd     click // guarded by lifeMu, when somebody has last stopped hosting or quit
	// The same for each card: when it was cancelled, and when asked for.
	cancelledAt, wantedAt map[string]click // guarded by lifeMu
	unsaved               bool             // guarded by lifeMu, the state is good, but the disk has not taken it
	// moved is the Epoch in which the server had another account, see followMoved.
	moved uint64 // guarded by lifeMu
	// updateLocked ends hosting until this program has been updated.
	updateLocked   bool          // guarded by lifeMu
	updateLockEnds time.Time     // unless the shell renews it, guarded by lifeMu
	clientUpdate   *UpdatePolicy // guarded by mu
	uptime         func() time.Duration
	awake          func() time.Duration // like uptime, without sleep; always 0 where it is not needed or known

	// opMu serializes all state-changing calls across concurrent UI clients.
	opMu sync.Mutex

	mu                     sync.Mutex
	cfg                    UIConfig
	unconfirmedServer      bool
	configDefaults         UIConfig
	daemon                 *Daemon
	daemonCancel           context.CancelFunc
	daemonDone             chan struct{}
	daemonRun              uint64 // counts the streams, the last one is the current one
	daemonOver             uint64 // the last stream that returned by itself
	identityGen            uint64
	stateRefreshSeq        uint64
	appliedStateRefreshSeq uint64
	connectionState        string
	lastError              string
	cloudGrants            []store.DeviceGrantView
	budgets                []RemoteBudget
	budgetCleanup          []budgetCleanup
	budgetCleanedGrant     string
	budgetResumeID         string
	budgetStateFresh       bool
	swapState              RemoteSwapState
	exclusive              *store.ExclusiveState
	bulletins              bulletinCache
	shopOpen               bool
	renewOrders            map[string]string
	shop                   shopState
	quotaSessionAt         int64
	cardsAsked             time.Time // when the state above was requested, zero if it does not count any more
	cardsSeq               uint64    // of that request, see stateRefreshSeq
	secretEpoch            uint64    // invalidate pending field reads on a pause or identity change
	address                *AddressQuality
	pause                  *AddressPause
	pauseOver              bool          // one has ended, and the login is not back yet
	signinPause            *AddressPause // why the server refuses a sign-in, though nothing is paused
	signinHeard            sentAt        // when it was asked about that, or refused one
	signinTold             bool          // it is a server that says so
	addressRead            sentAt        // of both, including elapsed sleep
	addressEnds            time.Time     // when that is outdated, by the clock that windows go by
	quotaWanted            []string      // cards whose quota the administrator is waiting for
	serverSkew             time.Duration // server minus local clock, from the last state read
	serverSkewKnown        bool
	listServerTime         time.Time // when the server made cloudGrants, zero if unknown
	listSent               sentAt    // when they were requested
	promoteEpoch           uint64    // a session that has yet to be handed to the background, see set_hosting_intent
	logs                   []LocalLogEntry

	egressWake chan struct{}
	egressHold bool // the login is changing, guarded by mu

	eventCh         chan taggedDaemonEvent
	returnRequests  chan uint64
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

	sinks  map[uint64]func(string, any)
	subMu  sync.Mutex
	subs   map[uint64]*coreSubscriber
	subSeq uint64
}

// NewCore loads ui-config.json from stateDir and prepares an idle Core. It does not
// take the stateDir lock; call Run for that.
func NewCore(stateDir string, explicitHomes []string) (*Core, error) {
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return nil, err
	}
	_ = os.Chmod(stateDir, 0700)
	return loadCore(stateDir, explicitHomes), nil
}

func loadCore(stateDir string, explicitHomes []string) *Core {
	c := &Core{
		HostMode:              "embedded",
		life:                  emptyLife(),
		locks:                 homeLocks{},
		DesktopRunning:        isPlatformDesktopAppRunning,
		Now:                   time.Now,
		NowMono:               time.Now,
		Steady:                steadyClock(time.Now, steadyUptime),
		AskFirst:              askFirst,
		uptime:                computerUptime,
		awake:                 awakeUptime,
		stateDir:              stateDir,
		tokenPath:             filepath.Join(stateDir, "device-token"),
		personalStash:         NewPersonalStash(stateDir),
		Desktop:               NewDesktopManager(nil),
		PersonalWatchInterval: 2 * time.Second,
		KeptReturnInterval:    5 * time.Minute,
		connectionState:       "unenrolled",
		cloudGrants:           []store.DeviceGrantView{},
		egressWake:            make(chan struct{}, 1),
		eventCh:               make(chan taggedDaemonEvent, 128),
		returnRequests:        make(chan uint64, 1),
		grantsRefreshCh:       make(chan struct{}, 1),
		stateCh:               make(chan struct{}),
		stopHooks:             make(map[uint64]func()),
		sinks:                 map[uint64]func(string, any){},
		subs:                  make(map[uint64]*coreSubscriber),
		configDefaults: UIConfig{
			ServerURL:      defaultServerURLFromEnv(),
			CAPath:         strings.TrimSpace(os.Getenv("OLIVER_ACCTS_CA")),
			InsecureLocal:  strings.TrimSpace(os.Getenv("OLIVER_ACCTS_INSECURE_LOCAL")) == "1",
			PortalURL:      defaultPortalURLFromEnv(),
			NotifyExpiry:   true,
			BackgroundMode: true,
		},
	}
	c.OpenAI = newOpenAI()
	c.cards = newCardKeeper(c)
	c.reports.Dir = stateDir
	c.reports.Core = c
	c.reportWake = make(chan struct{}, 1)
	c.configDefaults.CodexHomes = DiscoverCodexHomes(explicitHomes)
	c.configDefaults.DeviceName, _ = os.Hostname()
	c.invalidLife = c.loadConfig() != nil
	c.daemon = c.newDaemon(c.identityGen, 0, c.cfg.ServerURL, nil, "", c.cfg.CodexHomes)
	if c.authModeLocked() != "" {
		c.connectionState = "disconnected"
	}
	return c
}

// StateDir returns the data directory this Core manages.
func (c *Core) StateDir() string { return c.stateDir }

// Run owns both lock sets from cold recovery through local shutdown.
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
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	c.cancelRun = cancel
	c.runDone = make(chan struct{})
	c.running = true
	c.attempts++
	attempt := c.attempts
	c.lockErr = nil
	c.signalStateLocked()
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		close(c.runDone)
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
	defer c.locks.release()
	defer c.runStopHooks()
	if err := checkUpdateJournal(c.stateDir); err != nil {
		return err
	}
	c.mu.Lock()
	c.runCtx = ctx
	c.mu.Unlock()
	c.lifeMu.Lock()
	c.desk.phase, c.desk.personal, c.desk.cloud, c.desk.retry = "", "", "", false
	c.desk.pending, c.desk.reopenAt = nil, time.Time{}
	c.desk.firstLease = nil
	c.lifeMu.Unlock()
	c.keepHosted.Store(false)
	c.handoff.Store(false)
	if err := c.initializeLocal(takeTicket(c.stateDir)); err != nil {
		c.mu.Lock()
		c.lockErr = err
		c.lockErrAt = attempt
		c.mu.Unlock()
		return err
	}

	// An explicit stop survives launchd restarts. initializeLocal already
	// completed crash recovery under both locks. Never start observers here.
	if c.SystemLaunch && c.life.Intent != "auto" && !c.invalidLife {
		return nil
	}

	c.mu.Lock()
	c.initUsageLocked()
	shouldStart := !c.invalidLife && c.isEnrolledLocked() && c.canResume(c.cfg)
	c.mu.Unlock()

	// Capture any pre-existing personal login BEFORE the cloud daemon can push over auth.json.
	watchFP := c.personalFingerprint()
	initial, err := c.syncPersonal()
	if err != nil {
		c.mu.Lock()
		c.appendLogLocked("error", localError(err))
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

	c.usage.Start(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { c.reportLoop(ctx) })
	wg.Go(func() { c.deadlineLoop(ctx) })
	wg.Go(func() { c.desktopLoop(ctx) })
	wg.Go(func() { c.eventPump(ctx) })
	wg.Go(func() { c.grantsRefreshLoop(ctx) })
	wg.Go(func() { c.personalWatchLoop(ctx, watchFP, watchKey) })
	wg.Go(func() { c.cards.run(ctx) })
	wg.Go(func() { newEgressCollector(c.stateDir, c.egressLogin, c.egressWake).run(ctx) })

	c.opMu.Lock()
	if shouldStart {
		if err := c.startDaemonLocked(); err != nil {
			c.mu.Lock()
			c.lastError = localError(err)
			c.appendLogLocked("error", c.lastError)
			c.mu.Unlock()
		}
	} else {
		// Logged in but not hosting: show 「未托管」 with the read-only cloud
		// account list instead of 「未登录」 and an empty list.
		c.mu.Lock()
		enrolled := !c.invalidLife && c.isEnrolledLocked()
		if enrolled && (c.connectionState == "unenrolled" || c.connectionState == "") {
			c.connectionState = "disconnected"
		}
		c.mu.Unlock()
		if enrolled {
			c.triggerGrantsRefresh()
		}
	}
	c.mu.Lock()
	c.ready = ctx.Err() == nil
	c.signalStateLocked()
	c.mu.Unlock()
	c.opMu.Unlock()
	c.continueResumed()

	<-ctx.Done()
	c.usage.Stop()
	late := time.After(usageWait)

	c.mu.Lock()
	c.ready = false
	c.signalStateLocked()
	c.mu.Unlock()

	c.Desktop.CancelPending()
	c.opMu.Lock()
	if c.keepHosted.Load() {
		// The program after the update goes on with the hosted login.
		c.stopDaemonLocked()
	} else if err := c.prepareShutdownLocked(false); err != nil {
		log.Printf("本地收尾未完成: %s", localError(err))
	}
	c.opMu.Unlock()
	wg.Wait()
	c.calls.Wait()
	select {
	case <-c.usage.Done():
	case <-late:
	}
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

// Apply the same privacy rules to snapshots and IPC as to disk logs.
func localDiagnostic(text string) string {
	return oauth.SanitizeText(report.Diagnostic(text))
}

func localError(err error) string {
	var path *os.PathError
	var link *os.LinkError
	if errors.As(err, &path) || errors.As(err, &link) {
		return "无法读写本机文件，请检查文件是否被占用、权限和可用空间。"
	}
	return localDiagnostic(err.Error())
}

// Call executes one whitelisted operation. It fails with ErrCoreNotReady or
// ErrCoreLocked unless Run holds the state lock. Every other error is passed through
// localError so no transport can leak credentials. Some methods (check_update)
// return partial data alongside an error.
func (c *Core) Call(ctx context.Context, method string, params json.RawMessage) (any, error) {
	if !IsAllowedCoreMethod(method) {
		return nil, errors.New("未知操作")
	}
	release, err := c.enter()
	if err != nil {
		return nil, err
	}
	defer release()
	c.mu.Lock()
	run := c.runCtx
	c.mu.Unlock()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(run, cancel)()
	data, err := c.dispatch(ctx, method, params)
	if err != nil {
		text := localError(err)
		_ = ProcessLog(c.stateDir, "agent").Line("ERROR", "ipc", method+" "+text)
		return data, errors.New(text)
	}
	return data, nil
}

// Subscribe isolates each consumer. A saturated queue drops only that
// consumer's events, never a deadline check or another subscriber.
func (c *Core) Subscribe(fn func(string, any)) func() {
	if fn == nil {
		return func() {}
	}
	sub := &coreSubscriber{fn: fn, queue: make(chan delivery, 32), stop: make(chan struct{})}
	sub.active.Store(true)
	c.subMu.Lock()
	c.subSeq++
	id := c.subSeq
	c.subs[id] = sub
	c.subMu.Unlock()
	go func() {
		for sub.active.Load() {
			select {
			case <-sub.stop:
				return
			case item := <-sub.queue:
				if sub.active.Load() {
					c.deliver(sub, item.event, item.data)
				}
			}
		}
	}()
	return func() {
		if !sub.active.Swap(false) {
			return
		}
		c.subMu.Lock()
		delete(c.subs, id)
		c.subMu.Unlock()
		close(sub.stop)
	}
}

func (c *Core) emit(event string, data any) {
	c.subMu.Lock()
	defer c.subMu.Unlock()
	for _, enqueue := range c.sinks {
		enqueue(event, data)
	}
	for _, sub := range c.subs {
		select {
		case sub.queue <- delivery{event, data}:
		default:
		}
	}
}

// usageWait is how long the end of a Core leaves the usage worker, from the
// moment it was told to stop. The worker allows itself a second for a last pass.
// One that is stalled must not keep the program from ending.
var usageWait = 1500 * time.Millisecond

const (
	// EndPatience is how long a program waits for its Core to end.
	EndPatience = 5 * time.Second
	// RenewalPatience is how long it waits while a login is being renewed. OpenAI
	// usually answers within two seconds. Whoever quits must not get the
	// impression that nothing happens, so it is not as long as a renewal may take.
	RenewalPatience = 15 * time.Second
)

// AwaitEnd waits for done for the usual time, and for as long as busy, but not
// for longer than most in all.
func AwaitEnd(ctx context.Context, done <-chan struct{}, usual, most time.Duration, busy func() bool) bool {
	limit, enough := time.After(most), time.After(usual)
	for was := false; ; {
		select {
		case <-done:
			return true
		case <-ctx.Done():
			return false
		case <-limit:
			return false
		case <-enough:
			now := busy()
			if !now && !was {
				return false
			}
			// It needs a moment to end after that, too.
			was, enough = now, time.After(time.Second)
		}
	}
}

// ShutdownLocal requests the same local-only exit as process cancellation.
func (c *Core) ShutdownLocal(ctx context.Context) error {
	c.mu.Lock()
	if !c.running {
		c.mu.Unlock()
		return nil
	}
	c.ready = false
	c.cancelRun()
	done := c.runDone
	c.mu.Unlock()
	if !AwaitEnd(ctx, done, EndPatience, RenewalPatience, c.Renewing) {
		return cmp.Or(ctx.Err(), context.DeadlineExceeded)
	}
	return nil
}

func (c *Core) deliver(sub *coreSubscriber, event string, data any) {
	defer func() {
		if r := recover(); r != nil {
			RecordCrash(c.stateDir, "agent", "recovered_panic", 0, fmt.Sprint(r)+"\n"+string(debug.Stack()))
			select {
			case c.reportWake <- struct{}{}:
			default:
			}
			log.Printf("core subscriber panic on %q: %s", event, oauth.SanitizeText(fmt.Sprint(r)))
		}
	}()
	sub.fn(event, data)
}
