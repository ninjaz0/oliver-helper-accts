package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

// The table in docs/auto-update/states.md, on a computer that is made up: the
// files, the record and the notes are real, processes are not. Everything that
// lasts is one step. The tests end the power before or after each of them, or
// have it fail, and then open the program again and again like a person.

const (
	oldBuild, newBuild = 700, 701
	oldText, newText   = "the old program", "the new program"
)

type powerCut struct{}

type computer struct {
	t       *testing.T
	in      installer
	app     string
	does    string // what the new program does
	steps   int
	trouble func(step int, what string) string // "", "before", "after" or "fails"

	installing, alive, begun, held bool
	started                        updateStart
	cuts                           int
	up                             int // the program that runs, 0 for none
	log                            []string
}

func newComputer(t *testing.T, replace bool, does string) *computer {
	root := t.TempDir()
	c := &computer{t: t, app: filepath.Join(root, "Program.exe"), does: does}
	in := newInstaller(filepath.Join(root, "state"))
	in.exitWait, in.healthWait, in.coreWait, in.noShow, in.grace, in.releaseWait = 0, 3*time.Millisecond, 3*time.Millisecond, 0, 0, 0
	in.poll = time.Millisecond
	in.find, in.release = nil, func(string) error { return nil }
	in.end = func(int, string) { c.alive, c.up, c.started = false, 0, updateStart{} }
	in.alive = func(pid int) bool { return pid == os.Getpid() && (c.installing || c.alive) }
	in.keep = func(_, stage string) (string, error) { return stage, nil }
	in.install = func(app, stage string) error {
		return errors.Join(os.Rename(app, app+".x"), os.Rename(stage, app), os.Rename(app+".x", stage))
	}
	in.restore = in.install
	if replace {
		in.keep, in.install, in.restore = copyProgram, renameProgram, renameProgram
	}
	in.begin = func(p string) error {
		if b, err := os.ReadFile(p); err != nil || string(b) != oldText {
			t.Fatalf("the installer is not the old program: %q %v", b, err)
		}
		c.begun = true
		return nil
	}
	in.hold = func(string) (func(), error) {
		if c.held {
			return nil, errors.New("held")
		}
		c.held = true
		return func() { c.held = false }, nil
	}
	in.launch = c.launch
	in.wanted = func(int) (bool, error) { return true, nil }
	in.step = c.step
	c.in = in
	for p, text := range map[string]string{c.app: oldText, agent.StagePath(c.app, newBuild): newText} {
		if err := os.WriteFile(p, []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(in.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return c
}

func (c *computer) step(what string, do func() error) error {
	c.steps++
	n, how := c.steps, ""
	if c.trouble != nil {
		how = c.trouble(n, what)
	}
	c.log = append(c.log, strings.TrimSpace(fmt.Sprintf("%d %s %s", n, what, how)))
	if how == "before" {
		panic(powerCut{})
	}
	if how == "fails" {
		return errors.New("no space left")
	}
	err := do()
	c.installed() // a complete program after every step
	if how == "after" {
		panic(powerCut{})
	}
	return err
}

func (c *computer) installed() int {
	b, err := os.ReadFile(c.app)
	switch {
	case err == nil && string(b) == oldText:
		return oldBuild
	case err == nil && string(b) == newText:
		return newBuild
	}
	c.t.Fatalf("no program is installed: %q %v\n%s", b, err, strings.Join(c.log, "\n"))
	return 0
}

// launch is the start of whatever is installed, by the installer or a person.
func (c *computer) launch(string, bool) (int, error) {
	build := c.installed()
	start, err := c.in.recoverUpdate(c.app, build)
	c.log = append(c.log, fmt.Sprintf("  %d starts: trial %v report %v %v", build, start.trial != nil, start.report != nil, err))
	c.held = false // it ends some time
	if errors.Is(err, errUpdateRuns) {
		return 0, nil
	}
	c.started, c.up = start, build
	if start.report == nil {
		return 0, nil
	}
	h := agent.UpdateHealth{Shown: true, OK: true}
	switch c.does {
	case "shows no window":
		return 0, nil
	case "has no Core":
		h.OK, h.Failed = false, "kaputt"
	}
	if err := c.in.tell(start.report, h); err != nil {
		c.t.Fatal(err)
	}
	c.alive = true
	return 0, nil
}

// on runs something until it is done or the power goes.
func (c *computer) on(do func()) {
	defer func() {
		c.installing, c.held = false, false
		if p := recover(); p != nil {
			if _, ok := p.(powerCut); !ok {
				panic(p)
			}
			c.cuts++
			c.begun, c.alive, c.up, c.started = false, false, 0, updateStart{}
		}
	}()
	do()
}

func (c *computer) install() {
	for c.begun {
		c.begun, c.installing, c.alive, c.up = false, true, false, 0
		err := c.in.finish(oldBuild)
		c.installing = false
		c.log = append(c.log, fmt.Sprintf("  installer: %v", err))
		if r := c.started.report; r != nil && c.up == newBuild {
			c.started.report, c.alive = nil, false
			if err := c.in.accepted(c.t.Context(), r); err != nil {
				c.up = 0
			} else {
				c.in.welcome(*r)
			}
		}
	}
}

// update is what the old program does, from the handover on.
func (c *computer) update() {
	stage := agent.StagePath(c.app, newBuild)
	kept, err := c.in.keep(c.app, stage)
	if err != nil {
		c.t.Fatal(err)
	}
	r := agent.UpdateRecord{HostPID: 11, HelperPID: 12, App: c.app, Stage: stage, Kept: kept, FromBuild: oldBuild, Build: newBuild,
		FromVersion: "0.7.0", Version: "0.7.1", Nonce: "n", Phase: agent.UpdatePrepared, CoreWorked: true, At: time.Now()}
	r.Original, _ = agent.Fingerprint(c.app)
	r.Next, _ = agent.Fingerprint(stage)
	c.on(func() {
		if c.in.save(&r) != nil {
			return
		}
		r.Phase = agent.UpdateReady
		if c.in.save(&r) != nil || c.in.start() != nil {
			_ = c.in.clear()
			return
		}
		c.install()
	})
}

func (c *computer) open() {
	c.on(func() {
		c.up, c.alive = 0, false
		_, _ = c.launch(c.app, true)
		c.install()
	})
}

// after opens the program until it stays, and says which one that is.
func (c *computer) after() int {
	for range 15 {
		c.open()
		if c.up == oldBuild || c.up == newBuild && c.does == "works" {
			return c.up
		}
	}
	return 0
}

func (c *computer) fail(format string, args ...any) {
	c.t.Helper()
	r, _ := agent.ReadUpdateRecord(c.in.dir)
	c.t.Fatalf("%s\nrecord %+v\nnotes %+v\n%s", fmt.Sprintf(format, args...), r, agent.ReadUpdateNotes(c.in.dir), strings.Join(c.log, "\n"))
}

func (c *computer) check(final int, everything bool) {
	c.t.Helper()
	if r, _ := agent.ReadUpdateRecord(c.in.dir); final == oldBuild && r != nil {
		c.open() // It could not be removed. Now it can.
	}
	r, err := agent.ReadUpdateRecord(c.in.dir)
	n := agent.ReadUpdateNotes(c.in.dir)
	switch {
	case final == 0:
		c.fail("nothing runs")
	case final != c.installed():
		c.fail("%d runs, but %d is installed", final, c.installed())
	case err != nil || final == oldBuild && r != nil:
		c.fail("a record is left")
	case c.does == "works" && n.Refuses(newBuild) && c.cuts < 2: // three ends without order look like crashes
		c.fail("a good version is refused")
	case !everything:
	case final == newBuild && (r == nil || r.Phase != agent.UpdateTrial):
		c.fail("not on trial")
	case final == newBuild:
		if err := c.in.settle("n"); err != nil {
			c.fail("cannot settle: %v", err)
		}
		left, _ := filepath.Glob(filepath.Join(filepath.Dir(c.app), ".*"))
		if r, _ := agent.ReadUpdateRecord(c.in.dir); r != nil || len(left) != 0 {
			c.fail("left behind: %v", left)
		}
	}
}

func eachComputer(t *testing.T, does []string, run func(t *testing.T, replace bool, does string)) {
	for _, replace := range []bool{false, true} {
		for _, d := range does {
			t.Run(fmt.Sprintf("%s/%s", map[bool]string{false: "swap", true: "replace"}[replace], d), func(t *testing.T) {
				t.Parallel()
				run(t, replace, d)
			})
		}
	}
}

var allDoes = []string{"works", "shows no window", "has no Core", "crashes later"}

func TestTableWithoutTrouble(t *testing.T) {
	eachComputer(t, allDoes, func(t *testing.T, replace bool, does string) {
		c := newComputer(t, replace, does)
		c.update()
		final, want := c.after(), oldBuild
		if does == "works" {
			want = newBuild
		}
		if final != want {
			c.fail("%d runs", final)
		}
		if n := agent.ReadUpdateNotes(c.in.dir); n.Refuses(newBuild) != (does != "works") || n.Last == nil || n.Last.Result != map[bool]string{true: "updated", false: "undone"}[does == "works"] {
			c.fail("wrong notes")
		}
		c.check(final, true)
	})
}

// The power goes once, before or after every step there is, and once more at
// every step of what follows.
func TestTablePowerCuts(t *testing.T) {
	eachComputer(t, allDoes, func(t *testing.T, replace bool, does string) {
		count := newComputer(t, replace, does)
		count.update()
		count.after()
		if count.steps < 6 {
			t.Fatal("too few steps", count.log)
		}
		seen := map[string]bool{}
		for first := 1; first <= count.steps; first++ {
			for _, how := range []string{"before", "after"} {
				for second := first; second <= first+8; second++ {
					c := newComputer(t, replace, does)
					c.trouble = func(n int, what string) string {
						if n == first || n == second {
							seen[what] = true
							return how
						}
						return ""
					}
					c.update()
					c.check(c.after(), true)
				}
			}
		}
		for _, what := range []string{"save ready", "ask", "install", "launch"} {
			if !seen[what] {
				t.Fatal("never interrupted:", what, count.log)
			}
		}
		if does != "works" && (!seen["save undo"] || !seen["restore"] || !seen["release"]) {
			t.Fatal("never interrupted while it goes back", count.log)
		}
	})
}

// A step does not succeed, once or from then on, as with a full disk.
func TestTableFailures(t *testing.T) {
	eachComputer(t, allDoes, func(t *testing.T, replace bool, does string) {
		count := newComputer(t, replace, does)
		count.update()
		count.after()
		for at := 1; at <= count.steps; at++ {
			c := newComputer(t, replace, does)
			c.trouble = func(n int, _ string) string { return map[bool]string{true: "fails"}[n == at] }
			c.update()
			c.check(c.after(), true)

			// Nothing can be written any more. Whatever is installed has to
			// start. A version that keeps crashing cannot be counted then.
			if does == "crashes later" {
				continue
			}
			c = newComputer(t, replace, does)
			c.trouble = func(n int, what string) string {
				return map[bool]string{true: "fails"}[n >= at && (strings.HasPrefix(what, "save") || what == "note")]
			}
			c.update()
			if final := c.after(); final == 0 || final != c.installed() {
				c.fail("%d runs", final)
			}
		}
	})
}

// Every phase with every program that a start can find, as in the document.
func TestTableEveryState(t *testing.T) {
	const other = 650
	for _, l := range []struct {
		phase        string
		build        int
		busy         bool // an installer works
		runs         bool // or leaves it to the installer
		trial, begun bool
		refused      bool
	}{
		{agent.UpdatePrepared, oldBuild, false, true, false, false, false},
		{agent.UpdatePrepared, oldBuild, true, false, false, false, false},
		{agent.UpdatePrepared, newBuild, false, true, false, false, false},
		{agent.UpdateReady, oldBuild, false, true, false, false, false},
		{agent.UpdateReady, oldBuild, true, false, false, false, false},
		{agent.UpdateReady, newBuild, false, true, true, false, false},
		{agent.UpdateReady, newBuild, true, true, true, false, false},
		{agent.UpdateTrial, oldBuild, false, true, false, false, false},
		{agent.UpdateTrial, newBuild, false, true, true, false, false},
		{agent.UpdateUndo, oldBuild, false, true, false, false, true},
		{agent.UpdateUndo, oldBuild, true, true, false, false, true},
		{agent.UpdateUndo, newBuild, false, false, false, true, false},
		{agent.UpdateUndo, newBuild, true, false, false, false, false},
		{agent.UpdatePrepared, other, false, true, false, false, false},
		{agent.UpdateReady, other, false, true, false, false, false},
		{agent.UpdateTrial, other, false, true, false, false, false},
		{agent.UpdateUndo, other, false, true, false, false, false},
	} {
		t.Run(fmt.Sprintf("%s/%d/%v", l.phase, l.build, l.busy), func(t *testing.T) {
			c := newComputer(t, false, "works")
			stage := agent.StagePath(c.app, newBuild)
			r := agent.UpdateRecord{HostPID: 11, HelperPID: 12, InstallerPID: 13, App: c.app, Stage: stage, Kept: stage, FromBuild: oldBuild, Build: newBuild,
				FromVersion: "0.7.0", Version: "0.7.1", Nonce: "n", Phase: l.phase, At: time.Now()}
			r.Original, _ = agent.Fingerprint(c.app)
			r.Next, _ = agent.Fingerprint(stage)
			if l.build == newBuild {
				_ = c.in.install(c.app, stage)
			}
			if err := r.Save(c.in.dir); err != nil {
				t.Fatal(err)
			}
			c.in.alive = func(pid int) bool { return l.busy && pid == 13 }
			start, err := c.in.recoverUpdate(c.app, l.build)
			if errors.Is(err, errUpdateRuns) == l.runs || l.runs && err != nil || (start.trial != nil) != l.trial || (start.report != nil) != (l.trial && l.busy) || c.begun != l.begun {
				c.fail("%+v %v, begun %v", start, err, c.begun)
			}
			if n := agent.ReadUpdateNotes(c.in.dir); n.Refuses(newBuild) != l.refused {
				c.fail("refused")
			}
			left, err := agent.ReadUpdateRecord(c.in.dir)
			if err != nil || (left != nil) != (l.trial || !l.runs) {
				c.fail("record %v", err)
			}
			// Long after that, another process may have the number.
			if l.busy && !l.runs {
				r.At = time.Now().Add(-updateLongest)
				_ = r.Save(c.in.dir)
				if _, err := c.in.recoverUpdate(c.app, l.build); errors.Is(err, errUpdateRuns) && !c.begun {
					c.fail("blocked by a stranger")
				}
			}
		})
	}
}

// Without the old program there is no way back. The new one has to go on, and the
// next release can still come.
func TestTableNoWayBack(t *testing.T) {
	eachComputer(t, []string{"crashes later"}, func(t *testing.T, replace bool, does string) {
		c := newComputer(t, replace, does)
		c.update()
		r, _ := agent.ReadUpdateRecord(c.in.dir)
		if r == nil || c.up != newBuild {
			c.fail("not installed")
		}
		if err := os.WriteFile(r.Kept, []byte("broken"), 0o755); err != nil {
			t.Fatal(err)
		}
		c.in.begin = func(string) error { return errors.New("does not run") }
		for range 8 {
			c.open()
		}
		if c.up != newBuild || c.installed() != newBuild {
			c.fail("%d runs", c.up)
		}
		// It runs, but is not what it was.
		c.in.begin = func(string) error { c.begun = true; return nil }
		r.Phase = agent.UpdateUndo
		_ = r.Save(c.in.dir)
		for range 3 {
			c.open()
		}
		if n := agent.ReadUpdateNotes(c.in.dir); c.up != newBuild || c.installed() != newBuild || n.Refuses(newBuild) || n.Last == nil || n.Last.Result != "failed" {
			c.fail("%d runs", c.up)
		}
	})
}

// The program that is about to be the installer has changed on disk. It is not
// even started.
func TestTableChecksBeforeItRuns(t *testing.T) {
	eachComputer(t, []string{"crashes later"}, func(t *testing.T, replace bool, does string) {
		c := newComputer(t, replace, does)
		ran := false
		begin := c.in.begin
		c.in.begin = func(p string) error { ran = true; return begin(p) }
		c.update()
		r, _ := agent.ReadUpdateRecord(c.in.dir)
		if r == nil || r.Phase != agent.UpdateTrial || !ran {
			c.fail("not on trial")
		}
		ran = false
		if err := os.WriteFile(r.Kept, []byte("somebody else"), 0o755); err != nil {
			t.Fatal(err)
		}
		for range updateMaxStarts + 2 {
			c.open()
		}
		if ran || c.installed() != newBuild || c.up != newBuild {
			c.fail("started a program that nobody has checked")
		}
		// The same on the way to a new version.
		for _, kept := range []string{r.Stage, agent.KeptPath(c.app, newBuild)} {
			r.Phase, r.Kept, r.Original = agent.UpdateReady, kept, "what it was before"
			if err := r.Save(c.in.dir); err != nil {
				t.Fatal(err)
			}
			_ = os.WriteFile(kept, []byte("somebody else"), 0o755)
			if err := c.in.start(); err == nil || ran {
				c.fail("started a program that nobody has checked")
			}
		}
	})
}

// The push is held, or nobody answers, after the old program has left. The
// installer asks last, and nothing changes any more.
func TestTableAsksRightBeforeItInstalls(t *testing.T) {
	eachComputer(t, []string{"works"}, func(t *testing.T, replace bool, does string) {
		for name, answer := range map[string]struct {
			yes bool
			err error
		}{"held": {}, "nobody answers": {err: errors.New("offline")}} {
			c := newComputer(t, replace, does)
			asked := 0
			c.in.wanted = func(build int) (bool, error) {
				asked++
				if release, err := agent.AcquireStateLock(c.in.dir); err == nil {
					release()
					t.Error("asks before it has the lock")
				}
				if build != newBuild {
					t.Error("asks for", build)
				}
				return answer.yes, answer.err
			}
			c.update()
			n := agent.ReadUpdateNotes(c.in.dir)
			if asked != 1 || c.installed() != oldBuild || c.up != oldBuild || n.Refuses(newBuild) {
				c.fail("%s: %d runs, asked %d times", name, c.up, asked)
			}
			if r, _ := agent.ReadUpdateRecord(c.in.dir); r != nil {
				c.fail("%s: a record is left", name)
			}
			// To be held is no failure, and no answer is not the fault of this
			// computer. Only the second one waits before it tries again.
			if answer.err == nil && (n.Fails != 0 || n.Last != nil) || answer.err != nil && (n.Fails != 1 || n.Last == nil || n.Last.Here) {
				c.fail("%s: wrong notes", name)
			}
		}
	})
}

// Two starts of the new program have both called an installer. The other one is
// through while this one still waits for the service.
func TestTableTwoInstallers(t *testing.T) {
	eachComputer(t, []string{"crashes later"}, func(t *testing.T, replace bool, does string) {
		for _, cleared := range []bool{false, true} { // whether the old program has started already
			c := newComputer(t, replace, does)
			restores := 0
			restore := c.in.restore
			c.in.restore = func(app, kept string) error { restores++; return restore(app, kept) }
			c.in.release = func(app string) error {
				r, err := agent.ReadUpdateRecord(c.in.dir)
				if err != nil || r == nil {
					return err
				}
				restores++
				r.InstallerPID++
				err = errors.Join(restore(app, r.Kept), r.Save(c.in.dir))
				if cleared {
					err = errors.Join(err, agent.ClearUpdateRecord(c.in.dir))
				}
				return err
			}
			c.update()
			for range updateMaxStarts {
				c.open()
			}
			c.open()
			if n := agent.ReadUpdateNotes(c.in.dir); restores != 1 || c.installed() != oldBuild || n.Last != nil && n.Last.Result == "failed" || !cleared && !n.Refuses(newBuild) {
				c.fail("exchanged %d times", restores)
			}
		}
	})
}

func TestStepsOfAnUpdateAreFew(t *testing.T) {
	c := newComputer(t, true, "works")
	c.update()
	var got []string
	for _, l := range c.log {
		if f := strings.SplitN(l, " ", 2); len(f) == 2 && f[0] != "" {
			got = append(got, f[1])
		}
	}
	// Whoever adds one adds it to docs/auto-update/states.md as well.
	if want := []string{"save prepared", "save ready", "begin", "save ready", "ask", "install", "launch", "save trial", "save trial"}; !slices.Equal(got, want) {
		t.Fatal(got)
	}
}

// A second installer starts in the gap between replacement and the health check.
func TestSecondInstallerLeavesReadyAlone(t *testing.T) {
	eachComputer(t, []string{"works"}, func(t *testing.T, replace bool, does string) {
		c := newComputer(t, replace, does)
		c.trouble = func(_ int, what string) string {
			if what == "launch" {
				other := c.in
				other.step = func(_ string, do func() error) error { return do() }
				other.launch = func(string, bool) (int, error) { t.Error("second installer launched the program"); return 0, nil }
				_ = other.finish(oldBuild)
				r, err := agent.ReadUpdateRecord(c.in.dir)
				if err != nil || r == nil || r.Phase != agent.UpdateReady {
					c.fail("second installer lost the handoff: %v", err)
				}
			}
			return ""
		}
		c.update()
		c.check(c.up, true)
	})
}

func TestInstallerLockUnavailableBeforeExit(t *testing.T) {
	c := newComputer(t, true, "works")
	if err := os.Mkdir(filepath.Join(c.in.dir, "update-installer.lock"), 0700); err != nil {
		t.Fatal(err)
	}
	c.update()
	if r, err := agent.ReadUpdateRecord(c.in.dir); err != nil || r != nil {
		c.fail("handed over to an installer that cannot take its lock")
	}
}

// Losing access to the journal under the lock is not proof that somebody
// else took over. The installer is still responsible for opening the app.
func TestInstallerReopensAfterRecordReadFails(t *testing.T) {
	for _, phase := range []string{agent.UpdateReady, agent.UpdateUndo} {
		t.Run(phase, func(t *testing.T) {
			c := newComputer(t, true, "works")
			if phase == agent.UpdateUndo {
				c.does = "has no Core"
			}
			c.in.step = func(what string, do func() error) error {
				err := c.step(what, do)
				if err == nil && what == "save "+phase && c.installing {
					if err := os.WriteFile(filepath.Join(c.in.dir, "update-handoff.json"), []byte("{"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				return err
			}
			c.update()
			if c.up == 0 || c.up != c.installed() {
				c.fail("no application reopened")
			}
			unlock, err := agent.AcquireStateLock(c.in.dir)
			if err != nil {
				t.Fatal(err)
			}
			unlock()
		})
	}
}

// A busy journal may outlive the installer that reopened the old program.
func TestOldProgramOutlivesFailedClear(t *testing.T) {
	c := newComputer(t, true, "works")
	c.in.wanted = func(int) (bool, error) { return false, nil }
	c.trouble = func(_ int, what string) string {
		if c.installing && what == "clear" {
			return "fails"
		}
		return ""
	}
	c.in.grace = 100 * time.Millisecond
	c.in.launch = func(app string, reopen bool) (int, error) {
		gone := time.Now().Add(10 * time.Millisecond)
		c.in.alive = func(pid int) bool { return pid == os.Getpid() && time.Now().Before(gone) }
		return c.launch(app, reopen)
	}
	c.update()
	if c.up != oldBuild {
		c.fail("old program left before the installer exited")
	}
}

// Somebody opens the new program once more while an installer that goes back has
// started, but has not written its name yet.
func TestTableOneInstallerGoesBack(t *testing.T) {
	c := newComputer(t, true, "crashes later")
	c.update()
	r, err := agent.ReadUpdateRecord(c.in.dir)
	if err != nil || r == nil {
		c.fail("not on trial")
	}
	r.Phase, r.Undos, r.InstallerPID = agent.UpdateUndo, 1, 0
	if err := r.Save(c.in.dir); err != nil {
		t.Fatal(err)
	}
	release, err := agent.HoldInstaller(c.in.dir)
	if err != nil {
		t.Fatal(err)
	}
	c.alive = false
	if _, err := c.in.recoverUpdate(c.app, newBuild); !errors.Is(err, errUpdateRuns) || c.begun {
		c.fail("does not leave it to the installer: %v", err)
	}
	if now, _ := agent.ReadUpdateRecord(c.in.dir); now == nil || now.Undos != 1 || now.HostPID != r.HostPID {
		c.fail("took the record away from the installer")
	}
	release()
	if final := c.after(); final != oldBuild {
		c.fail("%d runs", final)
	}
	c.check(oldBuild, true)
}

// The computer sleeps in the middle of an update. When it wakes up, the record is
// too old for the new program to wait for the installer, which has not looked yet.
func TestTableSleepDuringAnUpdate(t *testing.T) {
	eachComputer(t, []string{"works"}, func(t *testing.T, replace bool, does string) {
		c := newComputer(t, replace, does)
		launch := c.in.launch
		c.in.launch = func(app string, reopen bool) (int, error) {
			_, _ = launch(app, reopen)
			r, err := agent.ReadUpdateRecord(c.in.dir)
			if err != nil || r == nil || c.started.report == nil {
				c.fail("no report")
			}
			r.At = time.Now().Add(-updateLongest)
			if err := errors.Join(r.Save(c.in.dir), c.in.accepted(t.Context(), r)); err != nil {
				c.fail("not accepted: %v", err)
			}
			c.started.report = nil
			return 0, nil
		}
		c.update()
		if c.up != newBuild {
			c.fail("a good version was taken away")
		}
		c.check(newBuild, true)
	})
}
