package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

// The tests below run a real program that is replaced while it runs. It is a copy
// of this test binary. What it does as which build is written behind its end.
const (
	fakeDir    = "ACCTS_TEST_UPDATE_DIR"
	fakeMarker = "\nACCTS-FAKE-PROGRAM"
)

type fakeProgram struct {
	Build int
	Does  string // works, crashes, hangs, silent, fails later
}

func fakeInstaller(dir string) installer {
	in := newInstaller(dir)
	in.healthWait = 4 * time.Second
	in.exitWait = 4 * time.Second
	in.coreWait = 4 * time.Second
	in.noShow = 2 * time.Second
	in.releaseWait = 8 * time.Second
	in.wanted = func(int) (bool, error) { return true, nil }
	in.release = func(app string) error { return exec.Command(app, releaseArg).Run() }
	if os.Getenv("ACCTS_TEST_REPLACE") != "" { // like Windows
		in.keep, in.install, in.restore = copyProgram, renameProgram, renameProgram
	}
	if runtime.GOOS == "darwin" { // a plain file, not an application
		in.find = nil
		in.launch = func(app string, _ bool) (int, error) {
			cmd := exec.Command(app)
			detachProcess(cmd)
			err := cmd.Start()
			if err != nil {
				return 0, err
			}
			go func() { _ = cmd.Wait() }()
			return cmd.Process.Pid, nil
		}
	}
	if os.Getenv("ACCTS_TEST_UNNAMED") != "" { // like the real macOS
		launch := in.launch
		in.launch = func(app string, reopen bool) (int, error) {
			_, err := launch(app, reopen)
			return 0, err
		}
		in.find = func(app string) (pids []int) {
			if os.Getenv("ACCTS_TEST_UNNAMED") == "blind" {
				return nil
			}
			if runtime.GOOS == "darwin" {
				return listed(app)
			}
			dirs, _ := filepath.Glob("/proc/[0-9]*/cmdline")
			for _, d := range dirs {
				line, _ := os.ReadFile(d)
				if name, _, _ := strings.Cut(string(line), "\x00"); name == app {
					pid, _ := strconv.Atoi(filepath.Base(filepath.Dir(d)))
					pids = append(pids, pid)
				}
			}
			return pids
		}
	}
	return in
}

func copyProgram(app, stage string) (string, error) {
	kept := strings.TrimSuffix(stage, ".exe") + ".old.exe"
	b, err := os.ReadFile(app)
	return kept, errors.Join(err, os.WriteFile(kept, b, 0o755))
}

func renameProgram(app, from string) error { return os.Rename(from, app) }

func listed(app string) (pids []int) {
	out, _ := exec.Command("ps", "-axo", "pid=,comm=").Output()
	for l := range strings.Lines(string(out)) {
		pid, name, _ := strings.Cut(strings.TrimSpace(l), " ")
		if n, err := strconv.Atoi(pid); err == nil && strings.TrimSpace(name) == app {
			pids = append(pids, n)
		}
	}
	return pids
}

func note(dir, format string, args ...any) {
	f, err := os.OpenFile(filepath.Join(dir, "events"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		fmt.Fprintf(f, format+"\n", args...)
		f.Close()
	}
}

// runFake is the life of the shell without its windows.
func runFake(dir string) int {
	began := time.Now()
	exe, _ := os.Executable()
	raw, err := os.ReadFile(exe)
	if err != nil {
		return 9
	}
	_, tail, _ := bytes.Cut(raw[max(0, len(raw)-400):], []byte(fakeMarker))
	var me fakeProgram
	if json.Unmarshal(tail, &me) != nil {
		return 9
	}
	in := fakeInstaller(dir)
	if len(os.Args) == 2 && os.Args[1] == finishArg {
		if err := in.finish(me.Build); err != nil {
			note(dir, "installer of %d: %v", me.Build, err)
			return 1
		}
		return 0
	}
	if len(os.Args) == 2 && os.Args[1] == releaseArg {
		_ = os.WriteFile(filepath.Join(dir, "service quits"), nil, 0o600)
		return 0
	}
	if len(os.Args) == 2 && os.Args[1] == "service" { // holds the state while the window crashes
		unlock, err := in.lock(20 * time.Second)
		if err != nil {
			return 4
		}
		defer unlock()
		note(dir, "service of %d", me.Build)
		in.wait(30*time.Second, func() bool { _, err := os.Stat(filepath.Join(dir, "service quits")); return err == nil })
		return 0
	}
	if me.Does == "crashes" {
		note(dir, "%d crashes", me.Build)
		return 2
	}
	start, err := in.recoverUpdate(exe, me.Build)
	if err != nil {
		note(dir, "%d leaves: %v", me.Build, err)
		return 0
	}
	if start.hold != nil {
		defer start.hold()
	}
	if os.Getenv("ACCTS_TEST_SECOND") != "" {
		return 0 // the single instance check ends it here
	}
	last := ""
	if n := agent.ReadUpdateNotes(dir); n.Last != nil {
		last = n.Last.Result
	}
	note(dir, "%d starts trial=%v report=%v last=%s", me.Build, start.trial != nil, start.report != nil, last)
	if start.report != nil {
		switch me.Does {
		case "hangs":
			time.Sleep(time.Minute)
		case "crashes before health":
			return 3
		}
		_ = in.tell(start.report, agent.UpdateHealth{Shown: true})
		if start.report.CoreWorked {
			switch me.Does {
			case "has no Core":
				_ = in.tell(start.report, agent.UpdateHealth{Shown: true, Failed: "kaputt"})
				time.Sleep(time.Minute)
			case "Core hangs":
				time.Sleep(time.Minute)
			}
		}
		_ = in.tell(start.report, agent.UpdateHealth{Shown: true, OK: true})
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := in.accepted(ctx, start.report); err != nil {
			note(dir, "%d not accepted: %v", me.Build, err)
			return 0
		}
	}
	if os.Getenv("ACCTS_TEST_SERVICE") == "" {
		unlock, err := in.lock(5 * time.Second) // like the Core
		if err != nil {
			note(dir, "%d has no lock", me.Build)
			return 4
		}
		defer unlock()
	}
	if start.trial != nil {
		in.welcome(*start.trial)
	}
	note(dir, "%d works", me.Build)
	if me.Does == "fails later" {
		return 5
	}
	for until := time.Now().Add(20 * time.Second); time.Now().Before(until); time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(dir, "over")); err == nil {
			return 0
		}
		// One that was meant for the program before does not count.
		if fi, err := os.Stat(filepath.Join(dir, "quit")); err == nil && fi.ModTime().After(began) {
			if start.trial != nil {
				in.leave(start.trial.Nonce)
			}
			return 0
		}
	}
	return 6
}

type updateFixture struct {
	t        *testing.T
	dir, app string
	in       installer
}

func newUpdateFixture(t *testing.T, does string) *updateFixture {
	t.Helper()
	root := t.TempDir()
	f := &updateFixture{t: t, dir: filepath.Join(root, "state"), app: filepath.Join(root, "带 空格", "Program.exe")}
	t.Setenv(fakeDir, f.dir)
	for _, d := range []string{f.dir, filepath.Dir(f.app)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	self, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	for p, me := range map[string]fakeProgram{f.app: {700, "works"}, agent.StagePath(f.app, 701): {701, does}} {
		tail, _ := json.Marshal(me)
		if err := os.WriteFile(p, slices.Concat(self, []byte(fakeMarker), tail), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f.in = fakeInstaller(f.dir)
	t.Cleanup(func() {
		// Windows deletes no running program. The installer may just open one.
		_ = os.WriteFile(filepath.Join(f.dir, "over"), nil, 0o600)
		for range 3 {
			time.Sleep(200 * time.Millisecond)
			if u, err := f.in.lock(5 * time.Second); err == nil {
				u()
			}
		}
	})
	return f
}

func (f *updateFixture) events() string {
	b, _ := os.ReadFile(filepath.Join(f.dir, "events"))
	return string(b)
}

func (f *updateFixture) until(what string) {
	f.t.Helper()
	for until := time.Now().Add(25 * time.Second); !strings.Contains(f.events(), what); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(until) {
			r, err := agent.ReadUpdateRecord(f.dir)
			f.t.Fatalf("missing %q in:\n%srecord %+v %v\n%s", what, f.events(), r, err, agent.ProcessLog(f.dir, "desktop").Tail(4000))
		}
	}
}

func (f *updateFixture) run(args ...string) int {
	f.t.Helper()
	cmd := exec.Command(f.app, args...)
	if err := cmd.Start(); err != nil {
		f.t.Fatal(err)
	}
	pid := cmd.Process.Pid
	go func() { _ = cmd.Wait() }()
	return pid
}

// crash runs a program that ends by itself. One that starts before the last one
// is gone counts as a second click and not as a crash, however slow the machine is.
func (f *updateFixture) crash() {
	f.t.Helper()
	for until := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if release, err := f.in.hold(f.dir); err == nil {
			release()
			break
		}
		if time.Now().After(until) {
			f.t.Fatal("still runs", f.events())
		}
	}
	_ = exec.Command(f.app).Run()
}

// leave ends the program that runs now, but not the one that comes next.
func (f *updateFixture) leave() {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, "quit"), nil, 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *updateFixture) quit() {
	f.t.Helper()
	p := filepath.Join(f.dir, "quit")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		f.t.Fatal(err)
	}
	u, err := f.in.lock(10 * time.Second)
	if err != nil {
		f.t.Fatal("still runs", f.events())
	}
	u()
	time.Sleep(100 * time.Millisecond)
	_ = os.Remove(p)
}

func (f *updateFixture) record(phase string, host int) agent.UpdateRecord {
	r := agent.UpdateRecord{HostPID: host, HelperPID: host, App: f.app, Stage: agent.StagePath(f.app, 701), FromBuild: 700, Build: 701,
		FromVersion: "0.7.0", Version: "0.7.1", Nonce: "nonce", Phase: phase, CoreWorked: true, At: time.Now()}
	f.t.Helper()
	var err error
	if r.Kept, err = f.in.keep(r.App, r.Stage); err != nil {
		f.t.Fatal(err)
	}
	if r.Original, err = agent.Fingerprint(r.App); err != nil {
		f.t.Fatal(err)
	}
	r.Next, _ = agent.Fingerprint(r.Stage)
	return r
}

// install starts the installer like the old program does.
func (f *updateFixture) install() {
	f.t.Helper()
	if err := f.in.start(); err != nil {
		f.t.Fatal(err)
	}
}

// update runs the old program, prepares the update and lets it leave.
func (f *updateFixture) update() {
	f.t.Helper()
	host := f.run()
	f.until("700 works")
	if err := f.record(agent.UpdateReady, host).Save(f.dir); err != nil {
		f.t.Fatal(err)
	}
	f.install()
	time.Sleep(100 * time.Millisecond)
	f.leave()
}

func (f *updateFixture) installed(build int) {
	f.t.Helper()
	raw, err := os.ReadFile(f.app)
	if err != nil || !bytes.Contains(raw[len(raw)-400:], fmt.Appendf(nil, `"Build":%d`, build)) {
		f.t.Fatalf("not %d: %v\n%s", build, err, f.events())
	}
}

// Every step has to outlast the one inside of it.
func TestUpdateTimesFitTogether(t *testing.T) {
	const takeBack = 30 * time.Second // for a login, by a helper that ends
	for name, ok := range map[string]bool{
		"the helper has time to take a login back":             updateHandOver > takeBack,
		"the helper does not give up before the shell":         agent.HandoffPatience > updateHandOver,
		"the shell has time to end":                            updateExitWait > 35*time.Second && updateExitWait > max(coreStopTimeout, agent.RenewalPatience)+3*time.Second,
		"a record is good until the installer is through":      updateLongest > updateHandOver+updateExitWait+15*time.Second+10*time.Second+updateHealthWait+updateCoreWait+15*time.Second,
		"the question before it installs is short":             updateAskWait < agent.HandoffPatience/10,
		"a crash is seen long before a slow start is given up": updateNoShow*3 < updateHealthWait,
		"the old program stays longer than a slow start":       updateSettleTime > updateHealthWait,
		"a sign-in may take its fifteen minutes":               usualUpdateTiming.signin > 15*time.Minute && usualUpdateTiming.lockAfter > usualUpdateTiming.signin,
	} {
		if !ok {
			t.Error("not true:", name)
		}
	}
}

func TestInstallerReplacesRunningProgram(t *testing.T) {
	f := newUpdateFixture(t, "works")
	f.update()
	f.until("701 works")
	f.installed(701)
	if !strings.Contains(f.events(), "701 starts trial=true report=true") {
		t.Fatal(f.events())
	}
	r, err := agent.ReadUpdateRecord(f.dir)
	if err != nil || r == nil || r.Phase != agent.UpdateTrial {
		t.Fatal(r, err)
	}
	if n := agent.ReadUpdateNotes(f.dir); n.Last == nil || n.Last.Result != "updated" || n.Last.Old != "0.7.0" || len(n.Refused) != 0 {
		t.Fatalf("%+v", n)
	}
	// Clicking on it while it runs is no crash either.
	for range updateMaxStarts + 2 {
		cmd := exec.Command(f.app)
		cmd.Env = append(os.Environ(), "ACCTS_TEST_SECOND=1")
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
	}
	if r, err := agent.ReadUpdateRecord(f.dir); err != nil || r == nil || r.Starts != 1 {
		t.Fatalf("%+v %v", r, err)
	}
	f.installed(701)
	// Closing it in order does not count as a crash.
	for range updateMaxStarts + 2 {
		f.quit()
		before := strings.Count(f.events(), "701 works")
		f.run()
		for until := time.Now().Add(10 * time.Second); strings.Count(f.events(), "701 works") == before; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(until) {
				t.Fatal(f.events())
			}
		}
	}
	if err := f.in.settle("nonce"); err != nil {
		t.Fatal(err)
	}
	if r, _ := agent.ReadUpdateRecord(f.dir); r != nil {
		t.Fatal("still on trial")
	}
	if _, err := os.Stat(agent.StagePath(f.app, 701)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the old program is still there", err)
	}
	f.installed(701)
}

func TestInstallerGoesBack(t *testing.T) {
	for does, why := range map[string]string{"crashes": "意外退出", "crashes before health": "意外退出", "hangs": "没有按时", "has no Core": "后台无法启动：kaputt", "Core hangs": "后台没有按时"} {
		t.Run(does, func(t *testing.T) {
			f := newUpdateFixture(t, does)
			f.update()
			f.until("700 starts trial=false report=false last=undone")
			f.installed(700)
			if strings.Contains(f.events(), "701 works") {
				t.Fatal("the new program has touched the state", f.events())
			}
			n := agent.ReadUpdateNotes(f.dir)
			if !n.Refuses(701) || n.Last == nil || n.Last.Result != "undone" || !strings.Contains(n.Last.Reason, why) {
				t.Fatalf("%+v %+v", n, n.Last)
			}
			if r, err := agent.ReadUpdateRecord(f.dir); r != nil || err != nil {
				t.Fatal(r, err)
			}
			// On Windows, a virus scanner may still look at it. The next update
			// takes it away then.
			if _, err := os.Stat(agent.StagePath(f.app, 701)); runtime.GOOS != "windows" && !errors.Is(err, os.ErrNotExist) {
				t.Fatal("the program that does not work is still there", err)
			}
		})
	}
}

// macOS does not say which process it has started. A crash still has to be seen
// at once: the hosted login does not wait for ever.
func TestInstallerFindsTheProcessItself(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows names it")
	}
	// Where nobody may look at processes, as in some sandboxes, the time runs out
	// instead. The old program comes back all the same.
	t.Run("cannot look", func(t *testing.T) {
		t.Setenv("ACCTS_TEST_UNNAMED", "blind")
		f := newUpdateFixture(t, "crashes")
		f.update()
		f.until("700 starts trial=false report=false last=undone")
		f.installed(700)
		if n := agent.ReadUpdateNotes(f.dir); n.Last == nil || !strings.Contains(n.Last.Reason, "没有按时") {
			t.Fatalf("%+v", n.Last)
		}
	})
	if runtime.GOOS == "darwin" {
		if out, err := exec.Command("ps", "-axo", "pid=,comm=").CombinedOutput(); err != nil {
			t.Skipf("ps does not work here, so there is nothing to find: %v %s", err, out)
		}
	}
	t.Setenv("ACCTS_TEST_UNNAMED", "1")
	for does, why := range map[string]string{"crashes": "意外退出", "crashes before health": "意外退出", "hangs": "没有按时"} {
		t.Run(does, func(t *testing.T) {
			f := newUpdateFixture(t, does)
			f.update()
			f.until("700 starts trial=false report=false last=undone")
			f.installed(700)
			if n := agent.ReadUpdateNotes(f.dir); n.Last == nil || !strings.Contains(n.Last.Reason, why) {
				t.Fatalf("%+v", n.Last)
			}
		})
	}
	t.Run("works", func(t *testing.T) {
		f := newUpdateFixture(t, "works")
		f.update()
		f.until("701 works")
		f.installed(701)
	})
}

// The new program came up, but then it crashes at every start.
func TestNewProgramGoesBackAfterCrashes(t *testing.T) {
	f := newUpdateFixture(t, "fails later")
	f.update()
	f.until("701 works")
	// A login that was renewed meanwhile. The one before is of no use any more.
	login := filepath.Join(f.dir, "logins", "card.json")
	if err := errors.Join(os.MkdirAll(filepath.Dir(login), 0o700), os.WriteFile(login, []byte("renewed"), 0o600)); err != nil {
		t.Fatal(err)
	}
	for range updateMaxStarts + 1 {
		time.Sleep(200 * time.Millisecond)
		if strings.Count(f.events(), "700 works") > 1 {
			break
		}
		f.run()
		time.Sleep(700 * time.Millisecond)
	}
	f.until("700 starts trial=false report=false last=undone")
	f.installed(700)
	if n := agent.ReadUpdateNotes(f.dir); !n.Refuses(701) || !strings.Contains(n.Last.Reason, "多次") {
		t.Fatalf("%+v", n)
	}
	if b, _ := os.ReadFile(login); string(b) != "renewed" {
		t.Fatalf("going back has changed a login: %q", b)
	}
}

// Its window crashes at every start while the background service lives and keeps
// the state to itself.
func TestNewProgramGoesBackWhileTheServiceRuns(t *testing.T) {
	f := newUpdateFixture(t, "fails later")
	f.update()
	f.until("701 works")
	time.Sleep(200 * time.Millisecond)
	t.Setenv("ACCTS_TEST_SERVICE", "1")
	f.run("service")
	f.until("service of 701")
	for range updateMaxStarts {
		f.crash()
	}
	f.until("700 starts trial=false report=false last=undone")
	f.installed(700)
	if n := agent.ReadUpdateNotes(f.dir); !n.Refuses(701) {
		t.Fatalf("%+v", n)
	}
}

// The other way to exchange two programs, which Windows needs.
func TestInstallerWithTwoRenames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does nothing else")
	}
	t.Setenv("ACCTS_TEST_REPLACE", "1")
	for _, does := range []string{"works", "crashes"} {
		t.Run(does, func(t *testing.T) {
			f := newUpdateFixture(t, does)
			f.update()
			if does == "works" {
				f.until("701 works")
				f.installed(701)
				return
			}
			f.until("700 starts trial=false report=false last=undone")
			f.installed(700)
		})
	}
}

// A file that has changed since it was checked is never started, and a changed
// copy of the old program is never put back.
func TestInstallerChecksAgain(t *testing.T) {
	for _, what := range []string{"stage", "app"} {
		t.Run(what, func(t *testing.T) {
			f := newUpdateFixture(t, "works")
			host := f.run()
			f.until("700 works")
			r := f.record(agent.UpdateReady, host)
			if err := r.Save(f.dir); err != nil {
				t.Fatal(err)
			}
			f.install()
			time.Sleep(100 * time.Millisecond) // it waits for the old program
			if what == "app" {
				b, err := os.ReadFile(f.app)
				if err := errors.Join(err, os.Rename(f.app, f.app+".before"), os.WriteFile(f.app, append(b, ' '), 0o755)); err != nil {
					t.Fatal(err)
				}
			}
			if what == "stage" {
				w, err := os.OpenFile(r.Stage, os.O_APPEND|os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				_, _ = w.WriteString(" ")
				_ = w.Close()
			}
			f.leave()
			f.until("发生了变化")
			f.until("700 starts trial=false report=false last=failed")
			f.installed(700)
			if strings.Contains(f.events(), "701 ") {
				t.Fatal("it was started", f.events())
			}
			if n := agent.ReadUpdateNotes(f.dir); n.Refuses(701) || n.Fails != 1 {
				t.Fatalf("%+v", n)
			}
		})
	}
}

// The record cannot be read for a moment, just when the installer says that the
// new program may stay. That is no reason to leave.
func TestNewProgramWaitsForARecordInUse(t *testing.T) {
	dir, app := t.TempDir(), filepath.Join(t.TempDir(), "Program.exe")
	in := fakeInstaller(dir)
	in.alive = func(int) bool { return true }
	r := agent.UpdateRecord{HostPID: 1, HelperPID: 1, InstallerPID: 3, App: app, Stage: agent.StagePath(app, 701), Kept: agent.StagePath(app, 701),
		FromBuild: 700, Build: 701, Nonce: "n", Phase: agent.UpdateReady, At: time.Now()}
	p := filepath.Join(dir, "update-handoff.json")
	if err := os.WriteFile(p, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- in.accepted(t.Context(), &r) }()
	select {
	case err := <-done:
		t.Fatal("does not wait", err)
	case <-time.After(300 * time.Millisecond):
	}
	works := r
	works.Phase = agent.UpdateTrial
	if err := works.Save(dir); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || r.Starts != 1 {
		t.Fatal(err, r.Starts)
	}
	// An installer that goes back is still heard.
	r.Phase = agent.UpdateUndo
	_ = r.Save(dir)
	if err := in.accepted(t.Context(), &r); !errors.Is(err, errUpdateRuns) {
		t.Fatal(err)
	}
}

func TestInstallerCannotBegin(t *testing.T) {
	t.Run("the old program does not leave", func(t *testing.T) {
		f := newUpdateFixture(t, "works")
		host := f.run()
		f.until("700 works")
		if err := f.record(agent.UpdateReady, host).Save(f.dir); err != nil {
			t.Fatal(err)
		}
		f.install()
		f.until("installer of 700")
		f.installed(700)
		if r, _ := agent.ReadUpdateRecord(f.dir); r != nil {
			t.Fatal("the record blocks the program that runs", r)
		}
		if n := agent.ReadUpdateNotes(f.dir); n.Last == nil || n.Last.Result != "failed" || n.Refuses(701) {
			t.Fatalf("%+v", n)
		}
	})
	t.Run("nothing to install", func(t *testing.T) {
		f := newUpdateFixture(t, "works")
		host := f.run()
		f.until("700 works")
		if err := errors.Join(f.record(agent.UpdateReady, host).Save(f.dir), os.Remove(agent.StagePath(f.app, 701))); err != nil {
			t.Fatal(err)
		}
		f.install()
		time.Sleep(100 * time.Millisecond)
		f.leave()
		f.until("installer of 700")
		f.until("700 starts trial=false report=false last=failed")
		f.installed(700)
	})
}

func TestRecoverOddRecords(t *testing.T) {
	dir, app := t.TempDir(), filepath.Join(t.TempDir(), "Program.exe")
	in := newInstaller(dir)
	for name, raw := range map[string]string{"broken": "{", "empty": "{}", "old format": `{"HostPID":1,"HelperPID":2,"App":"/x.app","Stage":"/y","Phase":"committed"}`} {
		if err := os.WriteFile(filepath.Join(dir, "update-handoff.json"), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if start, err := in.recoverUpdate(app, 700); err != nil || start.trial != nil {
			t.Fatal(name, start, err)
		}
		if r, err := agent.ReadUpdateRecord(dir); r != nil || err != nil {
			t.Fatal(name, "blocks the program", r, err)
		}
	}
	// Opened by hand while the installer works.
	in.alive = func(int) bool { return true }
	r := agent.UpdateRecord{HostPID: 1, HelperPID: 1, InstallerPID: 3, App: app, Stage: agent.StagePath(app, 701), Kept: agent.StagePath(app, 701), FromBuild: 700, Build: 701, Nonce: "n", Phase: agent.UpdateReady, At: time.Now()}
	if err := r.Save(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := in.recoverUpdate(app, 700); !errors.Is(err, errUpdateRuns) {
		t.Fatal(err)
	}
	// Somebody has installed a later version by hand.
	in.alive = func(int) bool { return false }
	r.Phase = agent.UpdateTrial
	_ = r.Save(dir)
	if start, err := in.recoverUpdate(app, 702); err != nil || start.trial != nil {
		t.Fatal(start, err)
	}
	if r, _ := agent.ReadUpdateRecord(dir); r != nil {
		t.Fatal("still there")
	}
}

func TestSlowInstallerStillOwnsAcceptance(t *testing.T) {
	for _, unreadable := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			dir, app := t.TempDir(), filepath.Join(t.TempDir(), "Program.exe")
			in := fakeInstaller(dir)
			in.alive = func(int) bool { return true }
			stage := agent.StagePath(app, 701)
			r := agent.UpdateRecord{HostPID: 1, HelperPID: 1, InstallerPID: 3, App: app, Stage: stage, Kept: stage, FromBuild: 700, Build: 701, Nonce: "n", Phase: agent.UpdateReady, At: time.Now()}
			if err := r.Save(dir); err != nil {
				t.Fatal(err)
			}
			if unreadable {
				if err := os.WriteFile(filepath.Join(dir, "update-handoff.json"), []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := in.tell(&r, agent.UpdateHealth{OK: true}); err != nil {
				t.Fatal(err)
			}
			undo := r
			undo.Phase = agent.UpdateUndo
			done := make(chan error, 1)
			go func() { done <- in.accepted(t.Context(), &r) }()
			time.Sleep(16 * time.Second)
			if h, ok := agent.ReadUpdateHealth(dir, undo.Nonce); !ok || !h.OK {
				t.Error("removed the health report before the installer saw it")
			}
			if err := undo.Save(dir); err != nil {
				t.Fatal(err)
			}
			if err := <-done; !errors.Is(err, errUpdateRuns) {
				t.Errorf("missed the rollback: %v", err)
			}
		})
	}
}

// Starting a process is not proof that it could read the handoff. The shell
// must stay up if the installer exits before it takes responsibility.
func TestInstallerMustClaimBeforeQuit(t *testing.T) {
	f := newUpdateFixture(t, "works")
	r := f.record(agent.UpdateReady, os.Getpid())
	if err := r.Save(f.dir); err != nil {
		t.Fatal(err)
	}
	f.in.step = func(what string, do func() error) error {
		if what == "begin" {
			if err := os.WriteFile(filepath.Join(f.dir, "update-handoff.json"), []byte("{"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		return do()
	}
	err := f.in.start()
	f.until("installer of 700")
	if err == nil {
		t.Fatal("shell would quit without a working installer")
	}
	f.installed(700)
}
