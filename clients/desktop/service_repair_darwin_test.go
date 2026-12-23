package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

// macService behaves like SMAppService on macOS 27.2.1: after the application was
// replaced, the system refuses to start the program every ten seconds, here a
// fraction of that. The registration after the second refusal works. To
// unregister before it makes the system count again.
type macService struct {
	fakeService
	t     *testing.T
	dir   string
	stale bool // the system remembers another program
	since time.Time
	mute  bool // launchctl says nothing that anybody understands
	dead  bool // nothing helps
	stop  func()
}

func (m *macService) register() error {
	m.registrations++
	if m.state == "requiresApproval" {
		return nil
	}
	m.state, m.since = "enabled", time.Now()
	if !m.stale && !m.dead && m.stop == nil {
		_, cancel, done := localServer(m.t, m.dir, "background")
		m.stop = func() { cancel(); <-done; m.stop = nil }
	}
	return nil
}

const refuseEvery = 700 * time.Millisecond

func (m *macService) refused() int {
	if m.state != "enabled" || !m.stale && !m.dead {
		return 0
	}
	return 1 + int(time.Since(m.since)/refuseEvery)
}

func (m *macService) refusals() int {
	if m.mute {
		return 0
	}
	return m.refused()
}

func (m *macService) forget() error {
	m.forgets++
	if m.refused() >= 2 {
		m.stale = false
	}
	m.state = "notRegistered"
	if m.stop != nil {
		m.stop()
	}
	return nil
}

func withBuild(t *testing.T, build string) {
	old := agent.Build
	agent.Build = build
	t.Cleanup(func() { agent.Build = old })
}

func repairHost(t *testing.T, state string) (*macHost, *macService) {
	withBuild(t, "701")
	old := serviceTries
	serviceTries = []time.Duration{2 * time.Second, 2500 * time.Millisecond, 3 * time.Second}
	t.Cleanup(func() { serviceTries = old })
	m := &macService{t: t, dir: t.TempDir()}
	m.state = state
	h := testHost(m.dir, m)
	h.rt.Build = 701
	t.Cleanup(func() { h.detach() })
	return h, m
}

func TestServiceStartsAfterTheApplicationWasReplaced(t *testing.T) {
	for _, mute := range []bool{false, true} {
		h, m := repairHost(t, "notRegistered")
		m.stale, m.mute = true, mute
		if err := agent.KeepService(m.dir, true); err != nil {
			t.Fatal(err)
		}
		h.afterUpdate(t.Context())
		if agent.ServicePending(m.dir) {
			t.Fatal("still pending")
		}
		if h.client == nil || h.client.hello.Build != "701" || m.forgets != 1 || m.registrations != 2 || !h.background().Connected {
			t.Fatalf("mute %v, forgotten %d, registered %d: %+v", mute, m.forgets, m.registrations, h.background())
		}
	}
}

func TestCountRefusals(t *testing.T) {
	refused := "gui/501/x = {\n\tstate = spawn scheduled\n\truns = 2\n\tlast exit code = 78: EX_CONFIG\n\tproperties = needs LWCR update\n}"
	for text, want := range map[string]int{refused: 2, strings.Replace(refused, "78: EX_CONFIG", "1", 1): 0, "": 0, "runs = 7": 0,
		"\truns = 1\n\tlast exit code = (never exited)": 0} {
		if got := countRefusals(text); got != want {
			t.Fatalf("%q: %d", text, got)
		}
	}
	if serviceTries[0] < 10*time.Second+serviceSettle {
		t.Fatal("gives up before the second refusal")
	}
}

func TestServiceThatDoesNotStartIsReported(t *testing.T) {
	h, m := repairHost(t, "enabled")
	m.dead = true
	now := time.Now()
	h.repairService(t.Context(), now)
	if m.forgets != 0 {
		t.Fatal("no patience")
	}
	for i := range serviceRepairs + 3 {
		h.reconnect(t.Context())
		h.repairService(t.Context(), now.Add(time.Duration(i+1)*(serviceRepairWait+time.Minute)))
	}
	if m.forgets != len(serviceTries)*serviceRepairs {
		t.Fatalf("%d attempts", m.forgets)
	}
	if bg := h.background(); !bg.RestoreFailed || bg.StatusText != errServiceStart.Error() || bg.Connected {
		t.Fatalf("%+v", bg)
	}
	// Switching it on again is a new chance.
	m.dead = false
	h.mu.Lock()
	h.snap.View.Lifecycle.CanEnableHosting = true
	h.mu.Unlock()
	if bg, err := h.setBackground(t.Context(), true); err != nil || !bg.Connected || bg.RestoreFailed {
		t.Fatalf("%+v %v", bg, err)
	}
}

func TestServiceOffInSystemSettingsStaysOff(t *testing.T) {
	h, m := repairHost(t, "requiresApproval")
	_ = agent.KeepService(m.dir, true)
	h.afterUpdate(t.Context())
	for i := range 5 {
		h.repairService(t.Context(), time.Now().Add(time.Duration(i)*time.Hour))
	}
	if m.registrations != 0 || m.forgets != 0 || h.background().RestoreFailed {
		t.Fatalf("%d %d %+v", m.registrations, m.forgets, h.background())
	}
}

// Somebody has put a new version over the old one while the service was running.
func TestServiceOfTheLastVersionIsReplaced(t *testing.T) {
	h, m := repairHost(t, "notRegistered")
	agent.Build = "600"
	if err := m.register(); err != nil {
		t.Fatal(err)
	}
	if err := h.attach(t.Context(), 0); err != nil || h.client.hello.Build != "600" {
		t.Fatal(err)
	}
	m.stale = true
	agent.Build = "701"
	// It hosts an account for ChatGPT, which runs.
	hosting := h.Snapshot()
	hosting.DesktopRunning, hosting.Grant = true, agent.GrantSnapshot{GrantID: "g"}
	h.publish(pushEvent{"snapshot", hosting})
	for i := range 5 {
		h.repairService(t.Context(), time.Now().Add(time.Duration(i)*time.Hour))
	}
	h.refresh()
	if bg := h.background(); m.forgets != 0 || !bg.Outdated || !bg.Connected || bg.StatusText != "退出 ChatGPT 后会完成后台更新" {
		t.Fatalf("%d %+v", m.forgets, bg)
	}
	hosting.DesktopRunning = false
	h.publish(pushEvent{"snapshot", hosting})
	h.repairService(t.Context(), time.Now())
	if bg := h.background(); m.forgets != 2 || bg.Outdated || !bg.Connected || h.client.hello.Build != "701" {
		t.Fatalf("%d %+v", m.forgets, bg)
	}
}

func TestMacHandOver(t *testing.T) {
	record := func(dir string) agent.UpdateRecord {
		app := filepath.Join(dir, "OliverACCTS.app")
		return agent.UpdateRecord{HostPID: os.Getpid(), HelperPID: os.Getpid(), App: app, Stage: agent.StagePath(app, 710), Kept: agent.StagePath(app, 710), FromBuild: 701, Build: 710,
			FromVersion: "0.7.0", Version: "0.7.1", Nonce: "n", Phase: agent.UpdatePrepared, At: time.Now()}
	}
	check := func(t *testing.T, dir string, service bool) {
		t.Helper()
		r, err := agent.ReadUpdateRecord(dir)
		if err != nil || r == nil || r.Phase != agent.UpdateReady || agent.ServicePending(dir) != service {
			t.Fatalf("%+v %v", r, err)
		}
		release, err := agent.AcquireStateLock(dir)
		if err != nil {
			t.Fatal("somebody still uses the state")
		}
		release()
	}
	t.Run("service", func(t *testing.T) {
		h, m := repairHost(t, "notRegistered")
		_ = m.register()
		if err := h.attach(t.Context(), 0); err != nil {
			t.Fatal(err)
		}
		if err := h.handOver(t.Context(), record(m.dir), false); err != nil {
			t.Fatal(err)
		}
		check(t, m.dir, true)
		if m.forgets != 1 || m.stop != nil {
			t.Fatal("the service goes on")
		}
		h.abandonHandOver()
		if r, _ := agent.ReadUpdateRecord(m.dir); r != nil || h.client == nil {
			t.Fatal("not as before", r)
		}
	})
	t.Run("nothing runs", func(t *testing.T) {
		h, m := repairHost(t, "notRegistered")
		if err := h.handOver(t.Context(), record(m.dir), false); err != nil {
			t.Fatal(err)
		}
		check(t, m.dir, false)
	})
	t.Run("broken service", func(t *testing.T) {
		h, m := repairHost(t, "enabled")
		if err := h.handOver(t.Context(), record(m.dir), false); err != nil {
			t.Fatal(err)
		}
		check(t, m.dir, true)
	})
	t.Run("somebody else uses the state", func(t *testing.T) {
		h, m := repairHost(t, "notRegistered")
		release, err := agent.AcquireStateLock(m.dir)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
		defer cancel()
		if err := h.handOver(ctx, record(m.dir), false); err == nil {
			t.Fatal("handed over a state in use")
		}
		if r, _ := agent.ReadUpdateRecord(m.dir); r != nil {
			t.Fatal("left a record")
		}
	})
}

// Whatever ends this program between the end of the service and its return, the
// next start brings it back. A failed attempt does not forget it either.
func TestServiceIsNotForgotten(t *testing.T) {
	h, m := repairHost(t, "notRegistered")
	_ = m.register()
	if err := h.forgetService(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !agent.ServicePending(m.dir) {
		t.Fatal("nothing remembers it")
	}
	m.dead = true
	next := testHost(m.dir, m)
	next.rt.Build = 701
	next.afterUpdate(t.Context())
	if !agent.ServicePending(m.dir) || !next.restoreFailed {
		t.Fatal("given up")
	}
	m.dead = false
	next = testHost(m.dir, m)
	next.rt.Build = 701
	t.Cleanup(func() { next.detach() })
	next.afterUpdate(t.Context())
	if agent.ServicePending(m.dir) || next.client == nil {
		t.Fatal("not brought back")
	}
	// Whoever turns it off does not get it back.
	_ = agent.KeepService(m.dir, true)
	if err := next.unregister(t.Context()); err != nil || agent.ServicePending(m.dir) {
		t.Fatal("comes back", err)
	}
}

// The system command that opens applications does not come back.
func TestLaunchDoesNotWaitForEver(t *testing.T) {
	command, patience := openCommand, launchPatience
	defer func() { openCommand, launchPatience = command, patience }()
	openCommand, launchPatience = filepath.Join(t.TempDir(), "open"), 300*time.Millisecond
	if err := os.WriteFile(openCommand, []byte("#!/bin/sh\nexec sleep 20\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	if _, err := launchProgram("/x.app", true); err != nil || time.Since(began) > 5*time.Second {
		t.Fatal(err, time.Since(began))
	}
}

func TestLockForUpdateWithoutHelper(t *testing.T) {
	h, _ := repairHost(t, "notRegistered")
	if err := h.lockForUpdate(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(h.background().StatusText, "运行") && h.background().Connected {
		t.Fatal("started something")
	}
}

// The helper answers, but cannot read what is on disk.
func TestMacHostKnowsAnUnreadableState(t *testing.T) {
	h, m := repairHost(t, "notRegistered")
	if err := h.works(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.dir, "lifecycle.json"), []byte(`{"version":99}`), 0o600); err != nil {
		t.Fatal(err)
	}
	h.publish(pushEvent{"snapshot", agent.InspectLocal(m.dir, []string{t.TempDir()})})
	if h.works() == nil {
		t.Fatal("ready with a state that it cannot read")
	}
}
