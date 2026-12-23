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
// replaced, a registration starts nothing until the last one has been forgotten.
type macService struct {
	fakeService
	t     *testing.T
	dir   string
	stale bool // the system remembers another program
	dead  bool // nothing helps
	stop  func()
}

func (m *macService) register() error {
	m.registrations++
	if m.state == "requiresApproval" {
		return nil
	}
	m.state = "enabled"
	if !m.stale && !m.dead && m.stop == nil {
		_, cancel, done := localServer(m.t, m.dir, "background")
		m.stop = func() { cancel(); <-done; m.stop = nil }
	}
	return nil
}

func (m *macService) forget() error {
	m.forgets++
	m.state, m.stale = "notRegistered", false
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
	m := &macService{t: t, dir: t.TempDir()}
	m.state = state
	h := testHost(m.dir, m)
	h.rt.Build = 701
	t.Cleanup(func() { h.detach() })
	return h, m
}

func TestServiceStartsAfterTheApplicationWasReplaced(t *testing.T) {
	h, m := repairHost(t, "notRegistered")
	m.stale = true
	h.resumeAfterUpdate(true)
	began := time.Now()
	h.afterUpdate(t.Context())
	if h.client == nil || h.client.hello.Build != "701" || m.forgets != 1 || m.registrations != 2 || !h.background().Connected {
		t.Fatalf("forgotten %d, registered %d: %+v", m.forgets, m.registrations, h.background())
	}
	// It has to be quicker than the ticket of the update.
	if took := time.Since(began); took > 10*time.Second {
		t.Fatal(took)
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
	if m.forgets != 2*serviceRepairs {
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
	h.resumeAfterUpdate(true)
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
	if bg := h.background(); m.forgets != 1 || bg.Outdated || !bg.Connected || h.client.hello.Build != "701" {
		t.Fatalf("%d %+v", m.forgets, bg)
	}
}

func TestMacHandOver(t *testing.T) {
	record := func(dir string) agent.UpdateRecord {
		app := filepath.Join(dir, "OliverACCTS.app")
		return agent.UpdateRecord{HostPID: os.Getpid(), HelperPID: os.Getpid(), App: app, Stage: agent.StagePath(app, 710), FromBuild: 701, Build: 710,
			FromVersion: "0.7.0", Version: "0.7.1", Nonce: "n", Phase: agent.UpdatePrepared, At: time.Now()}
	}
	check := func(t *testing.T, dir string, service bool) {
		t.Helper()
		r, err := agent.ReadUpdateRecord(dir)
		if err != nil || r == nil || r.Phase != agent.UpdateReady || r.RestoreService != service {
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
		ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
		defer cancel()
		if err := h.handOver(ctx, record(m.dir), false); err == nil {
			t.Fatal("handed over a state in use")
		}
		if r, _ := agent.ReadUpdateRecord(m.dir); r != nil {
			t.Fatal("left a record")
		}
	})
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
