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
	in.noShow = 2 * time.Second
	if runtime.GOOS == "darwin" { // a plain file, not an application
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
		if err := in.finish(exe); err != nil {
			note(dir, "installer of %d: %v", me.Build, err)
			return 1
		}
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
	note(dir, "%d starts trial=%v report=%v service=%v", me.Build, start.trial != nil, start.report != nil, start.service)
	if start.report != nil {
		switch me.Does {
		case "hangs":
			time.Sleep(time.Minute)
		case "crashes before health":
			return 3
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := in.accepted(ctx, start.report); err != nil {
			note(dir, "%d not accepted: %v", me.Build, err)
			return 0
		}
	}
	unlock, err := in.lock(5 * time.Second) // like the Core
	if err != nil {
		note(dir, "%d has no lock", me.Build)
		return 4
	}
	defer unlock()
	if start.trial != nil {
		in.welcome(*start.trial)
	}
	note(dir, "%d works", me.Build)
	if me.Does == "fails later" {
		return 5
	}
	for until := time.Now().Add(20 * time.Second); time.Now().Before(until); time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(dir, "quit")); err == nil {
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
		_ = os.WriteFile(filepath.Join(f.dir, "quit"), nil, 0o600)
		if u, err := f.in.lock(5 * time.Second); err == nil {
			u()
		}
		time.Sleep(200 * time.Millisecond) // Windows deletes no running program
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
	return agent.UpdateRecord{HostPID: host, HelperPID: host, App: f.app, Stage: agent.StagePath(f.app, 701), FromBuild: 700, Build: 701,
		FromVersion: "0.7.0", Version: "0.7.1", Nonce: "nonce", Phase: phase, RestoreService: true, At: time.Now()}
}

// update runs the old program, prepares the update and lets it leave.
func (f *updateFixture) update() {
	f.t.Helper()
	host := f.run()
	f.until("700 works")
	if err := f.record(agent.UpdateReady, host).Save(f.dir); err != nil {
		f.t.Fatal(err)
	}
	f.run(finishArg)
	time.Sleep(100 * time.Millisecond)
	f.quit()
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
		"the shell has time to end":                            updateExitWait > 35*time.Second && updateExitWait > coreStopTimeout+3*time.Second,
		"a record is good until the installer is through":      updateLongest > updateHandOver+updateExitWait+10*time.Second+updateHealthWait+15*time.Second,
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
	if !strings.Contains(f.events(), "701 starts trial=true report=true service=true") {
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
	for does, why := range map[string]string{"crashes": "意外退出", "crashes before health": "意外退出", "hangs": "没有按时"} {
		t.Run(does, func(t *testing.T) {
			f := newUpdateFixture(t, does)
			f.update()
			f.until("700 starts trial=false report=false service=true")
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
	t.Setenv("ACCTS_TEST_UNNAMED", "1")
	for does, why := range map[string]string{"crashes": "意外退出", "crashes before health": "意外退出", "hangs": "没有按时"} {
		t.Run(does, func(t *testing.T) {
			f := newUpdateFixture(t, does)
			f.update()
			f.until("700 starts trial=false report=false service=true")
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
	f.until("700 starts trial=false report=false service=true")
	f.installed(700)
	if n := agent.ReadUpdateNotes(f.dir); !n.Refuses(701) || !strings.Contains(n.Last.Reason, "多次") {
		t.Fatalf("%+v", n)
	}
	if b, _ := os.ReadFile(login); string(b) != "renewed" {
		t.Fatalf("going back has changed a login: %q", b)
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
		f.run(finishArg)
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
		if err := os.Remove(agent.StagePath(f.app, 701)); err != nil {
			t.Fatal(err)
		}
		f.update()
		f.until("700 starts trial=false")
		f.installed(700)
	})
}

// Whatever step a power cut interrupts, the next start finds a way, and the
// program that is installed is the one that runs.
func TestRecoverAfterPowerCut(t *testing.T) {
	const old, fresh = 700, 701
	for _, c := range []struct {
		name, phase string
		build       int  // that starts
		exchanged   bool // whether the record's original is still installed
		trial       bool
		refused     bool
	}{
		{"prepared", agent.UpdatePrepared, old, false, false, false},
		{"ready", agent.UpdateReady, old, false, false, false},
		{"before the exchange", agent.UpdateSwapping, old, false, false, false},
		{"after the exchange", agent.UpdateSwapping, fresh, true, true, false},
		{"started", agent.UpdateStarted, fresh, true, true, false},
		{"trial", agent.UpdateTrial, fresh, true, true, false},
		{"undone", agent.UpdateUndone, old, false, false, true},
	} {
		for _, reused := range []bool{false, true} { // process numbers after a restart
			t.Run(fmt.Sprintf("%s/%v", c.name, reused), func(t *testing.T) {
				dir, app := t.TempDir(), filepath.Join(t.TempDir(), "Program.exe")
				if err := os.WriteFile(app, []byte("x"), 0o755); err != nil {
					t.Fatal(err)
				}
				in := newInstaller(dir)
				in.alive = func(pid int) bool { return reused && pid > 0 }
				r := agent.UpdateRecord{HostPID: 11, HelperPID: 12, InstallerPID: 13, App: app, Stage: agent.StagePath(app, fresh), FromBuild: old, Build: fresh,
					FromVersion: "0.7.0", Version: "0.7.1", Nonce: "n", Phase: c.phase, Original: in.identify(app), At: time.Now().Add(-10 * time.Minute)}
				if c.exchanged {
					r.Original = "another file"
				}
				if err := r.Save(dir); err != nil {
					t.Fatal(err)
				}
				start, err := in.recoverUpdate(app, c.build)
				if start.hold != nil {
					start.hold() // Windows deletes no open file
				}
				if err != nil || (start.trial != nil) != c.trial {
					t.Fatalf("%+v %v", start, err)
				}
				if got := agent.ReadUpdateNotes(dir).Refuses(fresh); got != c.refused {
					t.Fatal("refused", got)
				}
				left, err := agent.ReadUpdateRecord(dir)
				if err != nil || (left != nil) != c.trial {
					t.Fatal(left, err)
				}
			})
		}
	}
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
	r := agent.UpdateRecord{HostPID: 1, HelperPID: 1, InstallerPID: 3, App: app, Stage: agent.StagePath(app, 701), FromBuild: 700, Build: 701, Nonce: "n", Phase: agent.UpdateSwapping, At: time.Now()}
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
