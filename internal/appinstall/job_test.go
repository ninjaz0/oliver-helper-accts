package appinstall

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// desk is a computer that only exists in this test.
type desk struct {
	*Job
	mu      sync.Mutex
	app     Found
	open    bool
	codex   bool
	states  []State
	opened  []string
	began   []string
	placing func(context.Context) (Found, error)
	clock   time.Time
}

var there = Found{State: Installed, Name: "ChatGPT", Version: "1", Path: "/Applications/ChatGPT.app"}

func newDesk(t *testing.T, system string, o *origin) *desk {
	d := &desk{app: Found{State: Missing}, clock: time.Now()}
	d.placing = func(context.Context) (Found, error) { d.with(func() { d.app = there }); return there, nil }
	d.Job = &Job{
		name: "ChatGPT", system: system, direct: system == "darwin", page: macImage, general: downloadPage, other: otherBrowser, fits: func() bool { return true }, sweep: func() {}, firstRun: time.Minute,
		find:    func() (f Found) { d.with(func() { f = d.app }); return },
		another: func() (b bool) { d.with(func() { b = d.codex }); return },
		Running: func() (b bool) { d.with(func() { b = d.open }); return },
		now:     func() (n time.Time) { d.with(func() { n = d.clock }); return },
		launch:  func(p string) error { d.with(func() { d.began = append(d.began, p) }); return nil },
		Open:    func(a string) error { d.with(func() { d.opened = append(d.opened, a) }); return nil },
		Changed: func(s State) { d.with(func() { d.states = append(d.states, s) }) },
		place:   func(ctx context.Context, _ string) (Found, error) { return d.placing(ctx) },
	}
	dir := t.TempDir()
	if o != nil {
		d.image = o.download(dir)
	} else {
		d.image = &download{url: "https://example.invalid/", dir: dir, name: imageName}
	}
	t.Cleanup(d.Close)
	return d
}

func (d *desk) with(fn func()) { d.mu.Lock(); defer d.mu.Unlock(); fn() }

func (d *desk) phase(t *testing.T, want string) State {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		s, told := d.State(), State{}
		d.with(func() {
			if n := len(d.states); n > 0 {
				told = d.states[n-1]
			}
		})
		if s == told && s.Phase == want && (want == Downloading || want == Installing || !d.busy()) {
			return s
		}
		if time.Now().After(end) {
			t.Fatalf("still %+v, not %q", s, want)
		}
	}
}

func TestInstallOnMac(t *testing.T) {
	d := newDesk(t, "darwin", newOrigin(t, 100_000))
	d.Look()
	if s := d.State(); s != (State{Wanted: true}) {
		t.Fatalf("%+v", s)
	}
	if len(d.opened) > 0 || exists(d.image.image()) {
		t.Fatal("began by itself")
	}
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	if s := d.phase(t, Done); s.Wanted || s.Title != "ChatGPT 已装好" {
		t.Fatalf("%+v", s)
	}
	if exists(d.image.image()) {
		t.Fatal("the image is still there")
	}
	var phases []string
	for _, s := range d.states {
		if len(phases) == 0 || phases[len(phases)-1] != s.Phase {
			phases = append(phases, s.Phase)
		}
	}
	if got := strings.Join(phases, " "); got != " downloading installing done" {
		t.Fatal(got)
	}
	d.Look() // stays until it is opened
	d.phase(t, Done)
	if err := d.OpenApp(); err != nil || len(d.began) != 1 || d.began[0] != there.Path {
		t.Fatal(err, d.began)
	}
	d.Look()
	d.phase(t, "")
}

func TestNotWanted(t *testing.T) {
	for name, set := range map[string]func(*desk){
		"installed":     func(d *desk) { d.app = there },
		"unknown":       func(d *desk) { d.app = Found{State: Unknown} },
		"another codex": func(d *desk) { d.codex = true },
		"linux":         func(d *desk) { d.system = "linux" },
	} {
		d := newDesk(t, "darwin", nil)
		set(d)
		d.Look()
		if s := d.State(); s != (State{}) {
			t.Errorf("%s: %+v", name, s)
		}
	}
	// Without an answer nothing is installed either.
	d := newDesk(t, "darwin", nil)
	d.app = Found{State: Unknown}
	if d.Start() == nil {
		t.Fatal("installs without knowing")
	}
}

// Somebody installed it in the meantime. That one stays.
func TestAlreadyInstalled(t *testing.T) {
	d := newDesk(t, "darwin", nil)
	d.Look()
	d.with(func() { d.app = there })
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	if s := d.phase(t, Done); s.Wanted {
		t.Fatalf("%+v", s)
	}
}

func TestFailures(t *testing.T) {
	for name, c := range map[string]struct {
		err          error
		title, retry string
		other, text  string
		keeps        bool
	}{
		"broken": {errBroken, "安装包有问题，已删除", "重新下载", otherBrowser, "", false},
		"space":  {errSpace{1_400_000_000}, "磁盘空间不够", "重试", "", "还差 1.4 GB，清理后再试。", true},
		"taken":  {errTaken, "ChatGPT 没有装好", "重试", otherBrowser, "", true},
		"policy": {errPolicy, "这台 Mac 只允许安装 App Store 里的应用", "重试", "", "可以在系统设置的「隐私与安全性」里更改。", true},
		"other":  {os.ErrPermission, "ChatGPT 没有装好", "重试", otherBrowser, "", true},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDesk(t, "darwin", newOrigin(t, 50_000))
			d.placing = func(context.Context) (Found, error) { return Found{}, c.err }
			if err := d.Start(); err != nil {
				t.Fatal(err)
			}
			if s := d.phase(t, Failed); s.Title != c.title || s.Retry != c.retry || s.Other != c.other || s.Text != c.text || !s.Wanted {
				t.Fatalf("%+v", s)
			}
			if exists(d.image.image()) != c.keeps {
				t.Fatal("image kept:", !c.keeps)
			}
			d.Look()
			d.phase(t, Failed) // looking does not hide it
			d.placing = func(context.Context) (Found, error) { d.with(func() { d.app = there }); return there, nil }
			if err := d.Start(); err != nil {
				t.Fatal(err)
			}
			d.phase(t, Done)
		})
	}
}

func TestBrokenConnection(t *testing.T) {
	o := newOrigin(t, 5_000_000)
	d := newDesk(t, "darwin", o)
	// Only the server breaks off here. Silence is for other tests, and a busy
	// machine must not look like it.
	d.image.most, d.image.stall = 10_000_000, time.Minute
	o.breaks = []int{2_300_000, 0, 0, 0, 0, 0, 0, 0, 0}
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	if s := d.phase(t, Failed); s.Title != "下载断了" || s.Text != "已下载 2 MB，会接着下。" || s.Retry != "继续下载" || s.Other != otherBrowser {
		t.Fatalf("%+v", s)
	}

	// The next program offers to go on, but does not do so unasked.
	next := newDesk(t, "darwin", o)
	next.image.dir, next.image.most, next.image.stall = d.image.dir, 10_000_000, time.Minute
	swept := false
	next.sweep = func() { swept = true }
	o.ranges = nil
	next.Prepare()
	next.Look()
	if s := next.phase(t, Failed); s.Retry != "继续下载" || !swept || len(o.ranges) > 0 {
		t.Fatalf("%+v", s)
	}
	o.breaks = nil
	if err := next.Start(); err != nil {
		t.Fatal(err)
	}
	next.phase(t, Done)
	if o.ranges[0] != "bytes=2300000-" {
		t.Fatal(o.ranges)
	}
}

// However fast the download is, it is not over before the program ends.
func TestClosedOnTheWay(t *testing.T) {
	o := newOrigin(t, 5_000_000)
	d := newDesk(t, "darwin", o)
	d.image.most = 10_000_000
	closeOnTheWay(t, d.Job, 2_300_000)
	next := newDesk(t, "darwin", o)
	next.image.dir, next.image.most = d.image.dir, 10_000_000
	next.Prepare()
	if s := next.phase(t, Failed); s.Retry != "继续下载" || s.Text != "已下载 2 MB，会接着下。" {
		t.Fatalf("%+v", s)
	}
	o.ranges = nil
	if err := next.Start(); err != nil {
		t.Fatal(err)
	}
	next.phase(t, Done)
	if o.ranges[0] != "bytes=2300000-" {
		t.Fatal(o.ranges)
	}
}

func TestPrepareRemovesOldImages(t *testing.T) {
	for name, set := range map[string]func(*desk){
		"installed by now": func(d *desk) { d.app = there },
		"a week ago":       func(d *desk) { d.clock = d.clock.Add(keepImage + time.Hour) },
	} {
		o := newOrigin(t, 50_000)
		d := newDesk(t, "darwin", o)
		if _, err := d.image.run(t.Context(), quiet); err != nil {
			t.Fatal(err)
		}
		set(d)
		d.Prepare()
		if exists(d.image.image()) || d.State().Phase != "" {
			t.Error(name)
		}
	}
}

func TestCancel(t *testing.T) {
	o := newOrigin(t, 50_000)
	o.breaks = []int{-1}
	d := newDesk(t, "darwin", o)
	d.image.stall = time.Hour
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	d.phase(t, Downloading)
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	o.mu.Lock()
	n := len(o.ranges)
	o.mu.Unlock()
	if n != 1 {
		t.Fatalf("%d downloads at once", n)
	}
	if err := d.Cancel(); err != nil {
		t.Fatal(err)
	}
	if s := d.phase(t, ""); !s.Wanted || exists(d.image.image()) {
		t.Fatalf("%+v", s)
	}
	// The browser goes on instead.
	if err := d.Elsewhere(); err != nil || d.opened[0] != macImage {
		t.Fatal(err, d.opened)
	}
}

// An update of this program waits for the copy, not for the download.
func TestMakeWay(t *testing.T) {
	d := newDesk(t, "darwin", newOrigin(t, 50_000))
	in := make(chan struct{})
	d.placing = func(ctx context.Context) (Found, error) { close(in); <-ctx.Done(); return Found{}, ctx.Err() }
	if !d.MakeWay(false) {
		t.Fatal("nothing runs")
	}
	d.GoOn()
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	<-in
	if d.MakeWay(false) {
		t.Fatal("did not wait for the copy")
	}
	if !d.MakeWay(true) {
		t.Fatal("still running")
	}
	d.phase(t, "")
	if d.Start() == nil || d.Settle(t.Context()) == nil && d.system == "windows" {
		t.Fatal("begins again before the update")
	}
	d.GoOn()
	if !exists(d.image.image()) {
		t.Fatal("the image is gone")
	}
}

func TestIntelGetsThePage(t *testing.T) {
	d := newDesk(t, "darwin", nil)
	d.fits = func() bool { return false }
	if err := d.Start(); err != nil || d.opened[0] != downloadPage || d.State().Phase != "" {
		t.Fatal(err, d.opened)
	}
}

func TestWindows(t *testing.T) {
	d := newDesk(t, "windows", nil)
	d.Look()
	if err := d.Start(); err != nil || d.opened[0] != windowsInstaller {
		t.Fatal(err, d.opened)
	}
	if s := d.phase(t, Waiting); s.Other != otherStore || !d.Busy() {
		t.Fatalf("%+v", s)
	}
	if err := d.Elsewhere(); err != nil || d.opened[1] != windowsStore {
		t.Fatal(err, d.opened)
	}
	d.Look()
	d.phase(t, Waiting)
	d.with(func() { d.app = there })
	d.Look()
	d.phase(t, Done)
	d.with(func() { d.open = true })
	d.Look()
	d.phase(t, "") // it has opened by itself

	// Whoever closed Microsoft's window can ask again, or wait it out.
	d = newDesk(t, "windows", nil)
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	if err := d.Cancel(); err != nil {
		t.Fatal(err)
	}
	d.phase(t, "")
	_ = d.Start()
	d.with(func() { d.clock = d.clock.Add(waitingEnds + time.Minute) })
	d.Look()
	if s := d.phase(t, ""); !s.Wanted {
		t.Fatalf("%+v", s)
	}
}

// Microsoft's installer opens ChatGPT. No login changes in that moment.
func TestSettle(t *testing.T) {
	settled := func(d *desk) bool {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		return d.Settle(ctx) == nil
	}
	d := newDesk(t, "windows", nil)
	d.Look()
	if !settled(d) {
		t.Fatal("waits without a reason")
	}
	_ = d.Start()
	if !settled(d) {
		t.Fatal("waits for the download")
	}
	d.with(func() { d.app = there }) // nobody has looked since
	if settled(d) {
		t.Fatal("did not wait for the first start")
	}
	d.with(func() { d.open = true })
	if !settled(d) {
		t.Fatal("it is open")
	}
	d.with(func() { d.open, d.clock = false, d.clock.Add(d.firstRun) })
	if !settled(d) {
		t.Fatal("it did not open by itself")
	}
	d = newDesk(t, "windows", nil)
	d.app = there
	d.Look()
	if !settled(d) {
		t.Fatal("it was there before")
	}

	// A sign-in that waits is given up when this program leaves.
	d = newDesk(t, "windows", nil)
	_ = d.Start()
	d.with(func() { d.app = there })
	time.AfterFunc(50*time.Millisecond, d.Close)
	if d.Settle(context.WithoutCancel(t.Context())) == nil {
		t.Fatal("goes on behind the back")
	}
}

func TestMeter(t *testing.T) {
	var m meter
	at := time.Now()
	if m.left(at, 0, 600e6) != 0 {
		t.Fatal("knows too early")
	}
	left := m.left(at.Add(2*time.Second), 4e6, 600e6)
	if left.Round(time.Second) != 298*time.Second || aboutTime(left) != "约 5 分钟" {
		t.Fatal(left)
	}
	for d, want := range map[time.Duration]string{time.Second: "约 1 分钟", 80 * time.Minute: "约 80 分钟", 3 * time.Hour: "约 3 小时"} {
		if got := aboutTime(d); got != want {
			t.Error(d, got)
		}
	}
}

// A window looks while the installation still clears up behind itself.
func TestLookBeforeTheEnd(t *testing.T) {
	d := newDesk(t, "darwin", newOrigin(t, 50_000))
	d.Look()
	d.placing = func(context.Context) (Found, error) {
		d.with(func() { d.app = there })
		d.Look()
		return there, nil
	}
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	d.phase(t, Done)
}

// The last one still writes down why it failed when somebody tries again.
func TestStartWaitsForTheLastOne(t *testing.T) {
	o := newOrigin(t, 50_000)
	d := newDesk(t, "darwin", o)
	d.placing = func(context.Context) (Found, error) { return Found{}, os.ErrPermission }
	goOn, writing := make(chan struct{}), make(chan struct{}, 9)
	d.Log = func(string) { writing <- struct{}{}; <-goOn }
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	<-writing
	// Two windows and a change of mind, all at once.
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { _ = d.Start() })
	}
	time.Sleep(20 * time.Millisecond)
	close(goOn)
	wg.Wait()
	d.phase(t, Failed)
	d.placing = func(context.Context) (Found, error) { d.with(func() { d.app = there }); return there, nil }
	for range 4 {
		wg.Go(func() { _ = d.Start() })
	}
	wg.Wait()
	d.phase(t, Done)
}

func TestStartAndCancelInAnyOrder(t *testing.T) {
	o := newOrigin(t, 200_000)
	d := newDesk(t, "darwin", o)
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Go(func() {
			switch i % 4 {
			case 0, 1:
				_ = d.Start()
			case 2:
				_ = d.Cancel()
			default:
				d.Look()
			}
		})
	}
	wg.Wait()
	_ = d.Start()
	d.phase(t, Done)
	if exists(d.image.image()) || d.busy() {
		t.Fatal("something is left")
	}
}

// The download ends while an update of this program is being handed over.
func TestNoCopyDuringAnUpdate(t *testing.T) {
	o := newOrigin(t, 50_000)
	arrive, placed := make(chan struct{}), make(chan struct{}, 1)
	o.reply = func(http.ResponseWriter, *http.Request) bool { <-arrive; return false }
	d := newDesk(t, "darwin", o)
	d.image.stall = time.Minute
	d.placing = func(context.Context) (Found, error) {
		placed <- struct{}{}
		d.with(func() { d.app = there })
		return there, nil
	}
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	if !d.MakeWay(false) {
		t.Fatal("waits for a download")
	}
	close(arrive)
	select {
	case <-placed:
		t.Fatal("began to copy")
	case <-time.After(300 * time.Millisecond):
	}
	d.GoOn() // no update after all
	d.phase(t, Done)
}

// An update that is given up at once must not let go what had to stop for it.
func TestSettleIsGivenUpForGood(t *testing.T) {
	d := newDesk(t, "windows", nil)
	_ = d.Start()
	d.with(func() { d.app = there })
	d.Look()
	got := make(chan error)
	go func() { got <- d.Settle(t.Context()) }()
	time.Sleep(20 * time.Millisecond)
	d.MakeWay(true)
	d.GoOn()
	d.with(func() { d.open = true })
	if err := <-got; !errors.Is(err, errLeaving) {
		t.Fatal(err)
	}
	if err := d.Settle(t.Context()); err != nil {
		t.Fatal("the next one:", err)
	}
	// It all happens while the system is asked whether ChatGPT is open.
	d.Running = func() bool { d.MakeWay(true); d.GoOn(); return true }
	if err := d.Settle(t.Context()); !errors.Is(err, errLeaving) {
		t.Fatal(err)
	}
}

func TestNothingBeginsAfterClose(t *testing.T) {
	for _, system := range []string{"darwin", "windows", "intel"} {
		o := newOrigin(t, 50_000)
		d := newDesk(t, system, o)
		if system == "intel" {
			d.system, d.direct, d.fits = "darwin", true, func() bool { return false }
		}
		d.Prepare()
		looking, goOn := make(chan struct{}), make(chan struct{})
		d.find = func() Found { looking <- struct{}{}; <-goOn; return Found{State: Missing} }
		got := make(chan error)
		go func() { got <- d.Start() }()
		<-looking
		d.Close()
		close(goOn)
		if err := <-got; !errors.Is(err, errLeaving) {
			t.Error(system, err)
		}
		if d.busy() || len(d.opened) > 0 || len(o.ranges) > 0 {
			t.Error(system, "began all the same")
		}
	}
}

// A window can ask before the clean-up of the start has run.
func TestStartPreparesFirst(t *testing.T) {
	d := newDesk(t, "darwin", newOrigin(t, 50_000))
	swept := 0
	d.sweep = func() { swept++ }
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	d.Prepare()
	d.phase(t, Done)
	if swept != 1 {
		t.Fatal(swept)
	}
}

// An update that can wait does not cost a sign-in that waits for ChatGPT.
func TestUpdateWaitsForASignIn(t *testing.T) {
	d := newDesk(t, "windows", nil)
	_ = d.Start()
	d.with(func() { d.app = there })
	d.Look()
	got := make(chan error, 1)
	go func() { got <- d.Settle(t.Context()) }()
	for end := time.Now().Add(5 * time.Second); d.MakeWay(false); time.Sleep(time.Millisecond) {
		d.GoOn()
		if time.Now().After(end) {
			t.Fatal("never waits")
		}
	}
	select {
	case err := <-got:
		// It may have been asked before it began to wait.
		if !errors.Is(err, errLeaving) {
			t.Fatal(err)
		}
		return
	default:
	}
	d.with(func() { d.open = true })
	if err := <-got; err != nil {
		t.Fatal("given up:", err)
	}
	if !d.MakeWay(false) {
		t.Fatal("nobody waits any more")
	}
}
