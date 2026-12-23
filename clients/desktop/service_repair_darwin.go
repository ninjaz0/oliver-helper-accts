package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

// macOS ties a registered background service to the exact program that was
// installed at that time. Once the application is replaced, by an update or by
// hand, the service still counts as enabled, but the system refuses to start it
// ("needs LWCR update", exit code 78). Registering again does not help, nor does
// a certificate of our own. Only a registration after the last one has been
// forgotten does, and the new program has to do it. Tried on macOS 27.2.1, see
// docs/auto-update/README.md.

const (
	serviceStartWait  = 3 * time.Second // from the registration to the first answer
	serviceSilence    = 8 * time.Second // of an enabled service before it counts as broken
	serviceRepairs    = 3
	serviceRepairWait = 5 * time.Minute
)

var errServiceStart = errors.New("后台没有启动，请在设置中重新开启后台托管")

// startService registers the service if necessary and does not believe it before
// the program of this very build answers.
func (h *macHost) startService(ctx context.Context) error {
	for try := 0; ; try++ {
		if h.service.status() != "enabled" {
			if err := h.service.register(); err != nil {
				return err
			}
		}
		if h.service.status() == "requiresApproval" {
			return nil // The person has turned it off. Only they may turn it on.
		}
		if err := h.awaitService(ctx); err == nil {
			return nil
		} else if !errors.Is(err, agent.ErrCoreNotReady) {
			return err
		}
		if try == 1 {
			return errServiceStart
		}
		h.detach()
		if err := h.service.forget(); err != nil {
			return err
		}
	}
}

// awaitService connects to the service of this build.
func (h *macHost) awaitService(ctx context.Context) error {
	wait, cancel := context.WithTimeout(ctx, serviceStartWait)
	defer cancel()
	for {
		if h.client == nil {
			if err := h.attach(wait, 0); err != nil && !errors.Is(err, agent.ErrCoreNotReady) && wait.Err() == nil {
				return err
			}
		}
		if h.client != nil && h.client.hello.HostMode == "background" && !h.outdated() {
			return nil
		}
		if h.client != nil {
			h.detach() // still the last program, on its way out
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wait.Done():
			return agent.ErrCoreNotReady
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// outdated reports that the connected service is not the one of this application.
func (h *macHost) outdated() bool {
	return h.client != nil && h.client.hello.HostMode == "background" && h.rt.Build > 0 && h.client.hello.Build != buildText(h.rt.Build)
}

// replaceable reports whether ending the service costs nobody anything. While it
// hosts an account that ChatGPT uses, it goes on as it is.
func (h *macHost) replaceable() bool {
	s := h.Snapshot()
	return !s.DesktopRunning || s.Grant.GrantID == "" || s.Grant.OfflineWiped
}

// repairService looks after a service that somebody replaced the application
// under, or that does not start for another reason.
func (h *macHost) repairService(ctx context.Context, now time.Time) {
	if h.closed || h.restoreFailed || h.service.status() != "enabled" || h.Snapshot().View.Lifecycle.ReadOnly && h.client != nil {
		h.unreachable = time.Time{}
		return
	}
	switch {
	case h.client == nil:
		if h.unreachable.IsZero() {
			h.unreachable = now
		}
		if now.Sub(h.unreachable) < serviceSilence {
			return
		}
	case h.outdated():
		h.unreachable = time.Time{}
		if !h.replaceable() {
			return
		}
	default:
		h.unreachable, h.repairs = time.Time{}, 0
		return
	}
	if now.Before(h.nextRepair) {
		return
	}
	h.nextRepair = now.Add(serviceRepairWait)
	h.repairs++
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	h.detach()
	err := h.service.forget()
	if err == nil {
		err = h.startService(ctx)
	}
	if err != nil {
		_ = agent.ProcessLog(h.dir, "desktop").Line("WARN", "service", "repair "+err.Error())
		h.restoreFailed = h.repairs >= serviceRepairs
	} else {
		h.unreachable, h.nextRepair = time.Time{}, time.Time{}
	}
	h.refresh()
}

// describeRepair keeps the page honest: enabled is not the same as running.
func (h *macHost) describeRepair(bg *backgroundState, status string) {
	bg.Outdated = h.outdated()
	switch {
	case h.restoreFailed && status != "requiresApproval" && h.client == nil:
		bg.RestoreFailed = true
		bg.StatusText = errServiceStart.Error()
	case bg.Outdated && !h.replaceable():
		bg.StatusText = "退出 ChatGPT 后会完成后台更新"
	case bg.Outdated:
		bg.StatusText = "正在更新后台…"
	case status == "enabled" && h.client == nil && !h.unreachable.IsZero() && time.Since(h.unreachable) > serviceSilence:
		bg.StatusText = "后台没有启动，正在重试…"
	}
}

func (h *macHost) resumeAfterUpdate(service bool) { h.restore = service }

// afterUpdate brings back what the last program was doing. The ticket that it
// left lets hosting go on without a word to ChatGPT, but not for long.
func (h *macHost) afterUpdate(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	if h.restore {
		h.restore = false
		if h.service.status() == "requiresApproval" {
			return
		}
		if err := h.startService(ctx); err != nil {
			_ = agent.ProcessLog(h.dir, "desktop").Line("WARN", "service", "after the update "+err.Error())
			h.restoreFailed = true
		}
		h.refresh()
		return
	}
	if agent.PendingSession(h.dir) {
		if err := h.startSession(ctx); err != nil {
			_ = agent.ProcessLog(h.dir, "desktop").Line("WARN", "session", "after the update "+err.Error())
		}
	}
}

// handOver ends the helper, whoever has started it, but not what it hosts.
func (h *macHost) handOver(ctx context.Context, r agent.UpdateRecord, force bool) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute) // the helper may need 30 seconds to take a login back
	defer cancel()
	if err := h.WaitReady(ctx); err != nil {
		return err
	}
	if err := h.op.lock(ctx); err != nil {
		return err
	}
	defer h.op.Unlock()
	if h.closed {
		return agent.ErrCoreNotReady
	}
	enabled := h.service.status() == "enabled"
	if h.client != nil && !slices.Contains(h.client.hello.SupportedMethods, "prepare_update") {
		// A service of an earlier version cannot leave a login in place.
		if !force && !h.replaceable() {
			return agent.ErrUpdateBusy
		}
		if !enabled {
			return errUpgradeHelper
		}
		r.RestoreService = true
	} else if h.client != nil {
		if h.client.hello.HostMode == "session" && !h.ownsSession() {
			return errHandoff
		}
		r.HelperPID = h.client.hello.PID
		raw, _ := json.Marshal(map[string]any{"record": r, "force": force})
		if _, err := h.callClient(ctx, "prepare_update", raw); err != nil {
			if err.Error() == agent.ErrUpdateBusy.Error() {
				return agent.ErrUpdateBusy
			}
			return err
		}
		r.RestoreService = enabled && h.client.hello.HostMode == "background"
	} else {
		r.RestoreService = enabled
	}
	fail := func(err error) error {
		_ = agent.ClearUpdateRecord(h.dir)
		h.restore = r.RestoreService
		h.afterUpdate(context.WithoutCancel(ctx))
		return err
	}
	if enabled {
		if err := h.service.forget(); err != nil {
			return fail(err)
		}
	}
	h.detach()
	if err := h.waitChild(ctx); err != nil {
		return fail(errHandoff)
	}
	in := newInstaller(h.dir)
	unlock, err := in.lock(8 * time.Second)
	if err != nil {
		return fail(err)
	}
	defer unlock()
	r.Phase = agent.UpdateReady
	if err := r.Save(h.dir); err != nil {
		return fail(err)
	}
	h.restore = r.RestoreService
	return nil
}

// abandonHandOver starts again what handOver has ended.
func (h *macHost) abandonHandOver() {
	h.op.Lock()
	defer h.op.Unlock()
	_ = agent.ClearUpdateRecord(h.dir)
	h.afterUpdate(context.Background())
}

func (h *macHost) lockForUpdate(ctx context.Context, on bool) error {
	if err := h.op.lock(ctx); err != nil {
		return err
	}
	defer h.op.Unlock()
	if h.client == nil || !slices.Contains(h.client.hello.SupportedMethods, "set_update_lock") {
		return nil // Nothing is hosted, and allowHosting refuses to begin.
	}
	raw, _ := json.Marshal(map[string]bool{"locked": on})
	_, err := h.callClient(ctx, "set_update_lock", raw)
	return err
}
