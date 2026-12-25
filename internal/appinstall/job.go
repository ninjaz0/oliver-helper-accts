package appinstall

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

// How far an installation has got.
const (
	Downloading = "downloading"
	Installing  = "installing"
	Waiting     = "waiting" // for an installer that is not ours
	Failed      = "failed"
	Done        = "done" // installed just now and not opened yet
)

// State is what the pages show.
type State struct {
	// Wanted is set if this computer has neither ChatGPT nor another Codex.
	Wanted  bool   `json:"wanted"`
	Phase   string `json:"phase,omitempty"`
	Title   string `json:"title,omitempty"`
	Text    string `json:"text,omitempty"`
	Percent int    `json:"percent"`
	// Retry and Other name the buttons after a failure, Other also while waiting.
	Retry string `json:"retry,omitempty"`
	Other string `json:"other,omitempty"`
}

const (
	otherBrowser = "用浏览器下载"
	otherStore   = "打开微软商店"

	unpacked    = 2 << 30 // ChatGPT without its image, and some air
	keepImage   = 7 * 24 * time.Hour
	waitingEnds = time.Hour
	// ChatGPT opens by itself after Microsoft's installer. That takes a moment.
	firstStart = 20 * time.Second
)

var (
	errRunning = errors.New("安装还没有停下，请稍后再试")
	errLeaving = errors.New("Oliver ACCTS 正在更新或退出")
)

// Job installs ChatGPT once somebody has asked for it. Nothing here starts by
// itself, and nothing goes on by itself after the program was closed.
type Job struct {
	// Open shows an address in the browser.
	Open    func(address string) error
	Running func() bool // whether ChatGPT is open
	Changed func(State)
	Log     func(string)

	name     string                      // what the texts call it
	system   string                      // GOOS
	direct   bool                        // this program downloads and installs it itself
	page     string                      // where people get it without this program
	general  string                      // the same for a computer that it is not offered for
	other    string                      // the button that goes there
	ready    func(context.Context) error // before a download, may be nil
	image    *download
	place    func(ctx context.Context, image string) (Found, error)
	sweep    func()
	find     func() Found
	another  func() bool // Codex without ChatGPT, see otherCodex
	fits     func() bool // whether it is offered for this computer
	launch   func(path string) error
	now      func() time.Time
	firstRun time.Duration

	first sync.Once  // Prepare
	life  sync.Mutex // Start and Cancel, one after the other
	turn  sync.Mutex // one look at this computer at a time
	tell  sync.Mutex

	mu      sync.Mutex
	st      State
	found   Found
	looked  bool
	appears time.Time // when ChatGPT turned up, zero if it was there before
	since   time.Time // Waiting since
	cancel  context.CancelFunc
	ended   chan struct{}
	placing bool
	waits   int           // logins that wait in Settle
	held    bool          // an update or the end of this program is near
	left    chan struct{} // closed as soon as that is so, a new one afterwards
}

// NewJob keeps unfinished downloads in dir, which belongs to it alone.
func NewJob(dir string) *Job {
	p := newPlacer(dir)
	j := &Job{system: runtime.GOOS, place: p.install, sweep: p.sweep, find: Find, another: otherCodex, fits: appleSilicon,
		name: "ChatGPT", direct: runtime.GOOS == "darwin", page: macImage, general: downloadPage, other: otherBrowser, launch: launchApp, now: time.Now, firstRun: firstStart}
	j.image = &download{url: macImage, dir: dir, name: imageName, client: downloadClient(), least: leastImage, most: mostImage,
		stall: downloadStall, pause: time.Second, room: func(remaining int64) error { return enoughSpace(dir, remaining+unpacked) }}
	return j
}

func (j *Job) State() State {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.st
}

// set tells the pages about each change, in order.
func (j *Job) set(change func(*State)) {
	j.tell.Lock()
	defer j.tell.Unlock()
	j.mu.Lock()
	before := j.st
	change(&j.st)
	now := j.st
	j.mu.Unlock()
	if now != before && j.Changed != nil {
		j.Changed(now)
	}
}

func (j *Job) busy() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.cancel != nil
}

func (j *Job) log(format string, args ...any) {
	if j.Log != nil {
		j.Log(fmt.Sprintf(format, args...))
	}
}

// Prepare clears up after a program that ended in the middle and offers to go on
// with its download. It runs once, before anything else.
func (j *Job) Prepare() { j.first.Do(j.prepare) }

func (j *Job) prepare() {
	if !j.direct {
		return
	}
	j.sweep()
	_, at := j.image.have()
	st, err := os.Stat(j.image.image())
	if at == 0 || err != nil || j.now().Sub(st.ModTime()) > keepImage || j.find().State == Installed {
		if err := j.image.remove(); err != nil {
			j.log("cannot remove the old image: %v", err)
		}
		return
	}
	j.set(func(s *State) { s.interrupted(at, j.other) })
}

func (s *State) interrupted(at int64, other string) {
	s.failed("下载断了", "", "继续下载", other)
	if at > 0 {
		s.Text = "已下载 " + megabytes(at) + " MB，会接着下。"
	}
}

func (s *State) failed(title, text, retry, other string) {
	*s = State{Wanted: s.Wanted, Phase: Failed, Title: title, Text: text, Retry: retry, Other: other}
}

func (s *State) clear() { *s = State{Wanted: s.Wanted} }

// Look finds out what this computer has. The shell calls it every few seconds
// while a window is open or something is under way.
func (j *Job) Look() {
	j.turn.Lock()
	defer j.turn.Unlock()
	if j.system != "darwin" && j.system != "windows" {
		return
	}
	f := j.find()
	if f.State == Unknown {
		return
	}
	j.seen(f, false)
}

// seen takes in what this computer has. mine says that this Job has just put it
// there, whoever has noticed first.
func (j *Job) seen(f Found, mine bool) {
	wanted := f.State == Missing && !j.another()
	running := f.State == Installed && j.Running()
	j.mu.Lock()
	arrived := mine || f.State == Installed && j.looked && j.found.State == Missing
	j.found, j.looked = f, true
	busy := j.cancel != nil && !mine
	if arrived {
		j.appears = j.now()
	}
	late := j.st.Phase == Waiting && j.now().Sub(j.since) > waitingEnds
	j.mu.Unlock()
	j.set(func(s *State) {
		s.Wanted = wanted
		switch {
		case busy: // its own steps say how it goes
		case f.State == Missing:
			if s.Phase == Done || late {
				s.clear()
			}
		case arrived && !running:
			*s = State{Phase: Done, Title: j.name + " 已装好"}
		case running || s.Phase != Done:
			s.clear()
		}
	})
}

// Start does what the button 安装 ChatGPT says. A second click, or one in another
// window, changes nothing.
func (j *Job) Start() error {
	j.Prepare()
	j.life.Lock()
	defer j.life.Unlock()
	leaving := j.leaving()
	j.mu.Lock()
	phase, ended := j.st.Phase, j.ended
	j.mu.Unlock()
	switch {
	case phase == Downloading || phase == Installing || phase == Waiting:
		return nil
	case ended != nil:
		<-ended // The last one has said how it went and is about to be gone.
	}
	f := j.find()
	if f.State == Unknown {
		return errors.New("暂时无法确认这台电脑有没有 " + j.name + "，请稍后再试")
	}
	j.turn.Lock()
	j.seen(f, false)
	j.turn.Unlock()
	if f.State == Installed {
		return nil
	}
	if closed(leaving) {
		return errLeaving
	}
	switch {
	case !j.direct:
		if err := j.Open(windowsInstaller); err != nil {
			return errors.New("无法打开浏览器")
		}
		j.mu.Lock()
		j.since = j.now()
		j.mu.Unlock()
		j.set(func(s *State) {
			*s = State{Wanted: s.Wanted, Phase: Waiting, Title: "正在安装 ChatGPT", Text: "请打开浏览器下载的 ChatGPT Installer", Other: otherStore}
		})
		return nil
	case !j.fits():
		return j.browse(j.general)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ended = make(chan struct{})
	j.mu.Lock()
	// Whoever leaves after this finds something to cancel.
	if j.held {
		j.mu.Unlock()
		cancel()
		return errLeaving
	}
	j.cancel, j.ended = cancel, ended
	j.mu.Unlock()
	j.set(func(s *State) { *s = State{Wanted: s.Wanted, Phase: Downloading, Title: "正在下载 " + j.name} })
	go func() {
		defer close(ended)
		defer cancel()
		// The next one waits for ended, so nothing here can hit it.
		defer func() {
			j.mu.Lock()
			j.cancel, j.placing = nil, false
			j.mu.Unlock()
		}()
		found, err := j.install(ctx)
		if errors.Is(err, errTaken) {
			// Somebody else has installed it. That one stays.
			if f := j.find(); f.State == Installed {
				found, err = f, j.image.remove()
			}
		}
		if err == nil {
			j.turn.Lock()
			j.seen(found, true)
			j.turn.Unlock()
			return
		}
		j.log("not installed: %v", err)
		j.set(func(s *State) { j.explain(s, err) })
	}()
	return nil
}

func (j *Job) install(ctx context.Context) (Found, error) {
	if j.ready != nil {
		if err := j.ready(ctx); err != nil {
			return Found{}, err
		}
	}
	var speed meter
	var told time.Time
	image, err := j.image.run(ctx, func(done, total int64) {
		now := j.now()
		left := speed.left(now, done, total)
		if now.Sub(told) < 500*time.Millisecond && done < total {
			return
		}
		told = now
		text := megabytes(done) + " / " + megabytes(total) + " MB"
		if left > 0 {
			text += " · " + aboutTime(left)
		}
		j.set(func(s *State) { s.Percent, s.Text = int(done*100/total), text })
	})
	if err != nil {
		return Found{}, err
	}
	if err := j.beginPlacing(ctx); err != nil {
		return Found{}, err
	}
	j.set(func(s *State) { *s = State{Wanted: s.Wanted, Phase: Installing, Title: "正在安装 " + j.name} })
	found, err := j.place(ctx, image)
	if err == nil || errors.Is(err, errBroken) {
		if err := j.image.remove(); err != nil {
			j.log("cannot remove the image: %v", err)
		}
	}
	return found, err
}

// beginPlacing waits while an update of this program is being handed over.
func (j *Job) beginPlacing(ctx context.Context) error {
	for {
		j.mu.Lock()
		held := j.held
		j.placing = !held
		j.mu.Unlock()
		if !held {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// explain says what went wrong and what can be done now.
func (j *Job) explain(s *State, err error) {
	var space errSpace
	var locked errLocked
	var way errInWay
	switch {
	case errors.Is(err, context.Canceled):
		s.clear()
	case errors.Is(err, errOffline):
		_, at := j.image.have()
		s.interrupted(at, j.other)
	case errors.As(err, &space):
		s.failed("磁盘空间不够", fmt.Sprintf("还差 %.1f GB，清理后再试。", max(0.1, float64(space.missing)/1e9)), "重试", "")
	case errors.As(err, &way):
		s.failed(j.name+" 没有装好", "请先移走 "+way.path, "重试", j.other)
	case errors.Is(err, errUnfinished):
		s.failed(j.name+" 没有装好", "上次安装的文件还被占用，请重启电脑后再试。", "重试", j.other)
	case errors.Is(err, errBusy):
		s.failed(j.name+" 没有装好", "另一个 Codex 安装还没结束，请稍后再试。", "重试", j.other)
	case errors.As(err, &locked):
		s.failed(j.name+" 没有装好", "没有权限写入 "+locked.path, "重试", j.other)
	case errors.Is(err, errBroken):
		s.failed("安装包有问题，已删除", "", "重新下载", j.other)
	case errors.Is(err, errPolicy):
		s.failed("这台 Mac 只允许安装 App Store 里的应用", "可以在系统设置的「隐私与安全性」里更改。", "重试", "")
	case errors.Is(err, errRefused):
		s.failed("暂时下载不了 "+j.name, "", "重试", j.other)
	default:
		s.failed(j.name+" 没有装好", "", "重试", j.other)
	}
}

// Cancel ends a download and deletes it. It also stops waiting for Microsoft's
// installer, which goes on by itself, and puts a failure away.
func (j *Job) Cancel() error {
	j.life.Lock()
	defer j.life.Unlock()
	j.stop(10 * time.Second)
	if j.busy() {
		return errRunning
	}
	j.set(func(s *State) {
		if s.Phase != Done {
			s.clear()
		}
	})
	if !j.direct {
		return nil
	}
	return j.image.remove()
}

func (j *Job) stop(patience time.Duration) {
	j.mu.Lock()
	cancel, ended := j.cancel, j.ended
	j.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	select {
	case <-ended:
	case <-time.After(patience):
	}
}

// Close ends whatever runs, for good. A download stays for the next time.
func (j *Job) Close() {
	j.hold(true)
	j.stop(5 * time.Second)
}

func (j *Job) hold(on bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.holdLocked(on)
}

func (j *Job) holdLocked(on bool) {
	if on && !j.held && j.left != nil {
		close(j.left)
		j.left = nil
	}
	j.held = on
}

func closed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// leaving is closed for good once this program is about to go, even if it stays
// after all. Whoever waited until then has been given up.
func (j *Job) leaving() <-chan struct{} {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.held {
		gone := make(chan struct{})
		close(gone)
		return gone
	}
	if j.left == nil {
		j.left = make(chan struct{})
	}
	return j.left
}

// MakeWay reports whether an update may replace this program. Worth waiting for
// are the copy and a login that waits in Settle, a download goes on later. With
// force it ends them. After it has agreed, nothing new begins until GoOn.
func (j *Job) MakeWay(force bool) bool {
	j.mu.Lock()
	placing := j.placing
	if j.waits > 0 && !force {
		j.mu.Unlock()
		return false
	}
	j.holdLocked(!placing || force)
	j.mu.Unlock()
	if placing && force {
		j.stop(5 * time.Second)
		return !j.busy()
	}
	return !placing
}

// GoOn says that the update does not happen now.
func (j *Job) GoOn() { j.hold(false) }

// Elsewhere opens the way that the second button offers.
func (j *Job) Elsewhere() error {
	if !j.direct {
		return j.browse(windowsStore)
	}
	if err := j.Cancel(); err != nil {
		return err
	}
	if !j.fits() {
		return j.browse(j.general)
	}
	return j.browse(j.page)
}

func (j *Job) browse(address string) error {
	if err := j.Open(address); err != nil {
		return errors.New("无法打开浏览器")
	}
	return nil
}

// OpenApp opens the ChatGPT that has just been installed.
func (j *Job) OpenApp() error {
	f := j.find()
	if f.State != Installed {
		return errors.New("没有找到 ChatGPT")
	}
	if err := j.launch(f.Path); err != nil {
		j.log("cannot open: %v", err)
		return errors.New("没有打开 ChatGPT，请从应用程序里打开")
	}
	j.set(func(s *State) {
		if s.Phase == Done {
			s.clear()
		}
	})
	return nil
}

// Settle waits while a ChatGPT that Microsoft has just installed is about to open
// by itself. A login must not change under it. Once it is open, the core knows how
// long to leave it alone.
func (j *Job) Settle(ctx context.Context) error {
	if j.system != "windows" {
		return nil
	}
	leaving := j.leaving()
	j.wait(1)
	defer j.wait(-1)
	if j.State().Phase == Waiting {
		j.Look()
	}
	for {
		j.mu.Lock()
		appears := j.appears
		j.mu.Unlock()
		settled := appears.IsZero() || j.now().Sub(appears) >= j.firstRun || j.Running()
		if closed(leaving) { // Looking takes a moment, so ask last.
			return errLeaving // a sign-in that has been given up must not go on behind it
		}
		if settled {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-leaving:
		case <-time.After(min(j.firstRun, 250*time.Millisecond)):
		}
	}
}

func (j *Job) wait(n int) {
	j.mu.Lock()
	j.waits += n
	j.mu.Unlock()
}

// Busy says that Look is worth calling without a window.
func (j *Job) Busy() bool { return j.State().Phase == Waiting }

// otherCodex finds the command line and the editors that use the same login.
// Whoever has one of them may not need ChatGPT.
func otherCodex() bool {
	home, _ := os.UserHomeDir()
	if home == "" {
		return false
	}
	if FindCodex().State != Missing {
		return true
	}
	places := []string{
		filepath.Join(home, ".vscode", "extensions", "openai.chatgpt-*"),
		filepath.Join(home, ".vscode-insiders", "extensions", "openai.chatgpt-*"),
		filepath.Join(home, ".cursor", "extensions", "openai.chatgpt-*"),
		filepath.Join(home, ".windsurf", "extensions", "openai.chatgpt-*"),
	}
	for _, p := range places {
		if found, _ := filepath.Glob(p); len(found) > 0 {
			return true
		}
	}
	return false
}

func megabytes(n int64) string { return fmt.Sprint(n / 1e6) }

func aboutTime(d time.Duration) string {
	if d < 90*time.Minute {
		return fmt.Sprintf("约 %d 分钟", max(1, int(d.Round(time.Minute)/time.Minute)))
	}
	return fmt.Sprintf("约 %d 小时", int(d.Round(time.Hour)/time.Hour))
}

// meter tells how long a download still takes, from the last ten seconds or so.
type meter struct {
	at   time.Time
	done int64
	rate float64 // bytes per second
}

func (m *meter) left(now time.Time, done, total int64) time.Duration {
	if m.at.IsZero() || done < m.done {
		*m = meter{at: now, done: done}
		return 0
	}
	if gone := now.Sub(m.at).Seconds(); gone >= 2 {
		rate := float64(done-m.done) / gone
		if m.rate > 0 {
			rate = m.rate*0.7 + rate*0.3
		}
		*m = meter{now, done, rate}
	}
	if m.rate <= 0 {
		return 0
	}
	return time.Duration(float64(total-done) / m.rate * float64(time.Second))
}
