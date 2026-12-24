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
// ("needs LWCR update", exit code 78). It learns about the new program only when
// it has refused it twice, ten seconds apart, and uses that for the registration
// after this one. To unregister before the second refusal starts all over again,
// however long one waits then. Tried on macOS 27.2.1, see
// docs/auto-update/README.md.

const (
	serviceRefusals   = 2               // after which the system knows the new program
	serviceSettle     = time.Second     // to write that down
	serviceSilence    = 8 * time.Second // of an enabled service before it counts as broken
	serviceRepairs    = 3
	serviceRepairWait = 5 * time.Minute

	// The system looks at a new program before it starts it for the first time.
	updatedSessionWait = 25 * time.Second
)

// How long a registration may take to bring the service up, one after the other.
// The first is longer than two refusals, also if nobody can count them.
var serviceTries = []time.Duration{15 * time.Second, 20 * time.Second, 25 * time.Second}

var errServiceStart = errors.New("后台没有启动，请在设置中重新开启后台托管")

// startService brings the service up, and forgets that it was missing once it
// runs or the person has turned it off.
func (h *macHost) startService(ctx context.Context) error {
	err := h.tryService(ctx)
	if err == nil {
		err = agent.KeepService(h.dir, false)
	}
	return err
}

// tryService registers the service if necessary and does not believe it before
// the program of this very build answers. After a replacement that takes about
// twelve seconds. The login that an update left is good for longer.
func (h *macHost) tryService(ctx context.Context) error {
	for try := 0; ; try++ {
		if h.service.status() == "requiresApproval" {
			return nil // The person has turned it off. Only they may turn it on.
		}
		if h.service.status() != "enabled" {
			if err := h.service.register(); err != nil {
				return err
			}
		}
		if h.service.status() == "requiresApproval" {
			return nil
		}
		if err := h.awaitService(ctx, serviceTries[try]); err == nil {
			return nil
		} else if !errors.Is(err, agent.ErrCoreNotReady) {
			return err
		}
		if try == len(serviceTries)-1 {
			return errServiceStart
		}
		if err := h.forgetService(ctx); err != nil {
			return err
		}
	}
}

// forgetService unregisters the service and waits for the end of its process,
// which may take a login back first. The next one could not begin before.
func (h *macHost) forgetService(ctx context.Context) error {
	// A power cut must not leave a login without its service.
	if err := agent.KeepService(h.dir, true); err != nil {
		return err
	}
	h.detach()
	if err := h.service.forget(); err != nil {
		return err
	}
	limit := 35 * time.Second
	if end, ok := ctx.Deadline(); ok {
		limit = min(limit, time.Until(end))
	}
	unlock, err := newInstaller(h.dir).lock(limit)
	if err != nil {
		return err
	}
	unlock()
	return nil
}

// awaitService connects to the service of this build. It gives up early once the
// system has refused to start it often enough.
func (h *macHost) awaitService(ctx context.Context, limit time.Duration) error {
	wait, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for looked := time.Now(); ; {
		if time.Since(looked) > 500*time.Millisecond {
			looked = time.Now()
			if h.client == nil && h.service.refusals() >= serviceRefusals {
				time.Sleep(serviceSettle)
				return agent.ErrCoreNotReady
			}
		}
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
	ctx, cancel := context.WithTimeout(ctx, 100*time.Second)
	defer cancel()
	err := h.forgetService(ctx)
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

// works: some helper has read the state on disk and understood it. Whether the
// system starts the service is another question, an older program would have the
// same trouble.
func (h *macHost) works() error { return readable(h.Snapshot()) }

// afterUpdate brings back what the last program was doing. The ticket that it
// left lets hosting go on without a word to ChatGPT, but not for long.
func (h *macHost) afterUpdate(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 100*time.Second)
	defer cancel()
	if agent.ServicePending(h.dir) {
		if err := h.startService(ctx); err != nil {
			_ = agent.ProcessLog(h.dir, "desktop").Line("WARN", "service", "after the update "+err.Error())
			h.restoreFailed = true
			// The login must not stay without anybody who looks after it. This
			// program does until it ends. The service is registered and gets its
			// next chance then.
			if agent.PendingHosting(h.dir) {
				if err := h.startSessionWithin(ctx, updatedSessionWait); err != nil {
					_ = agent.ProcessLog(h.dir, "desktop").Line("WARN", "session", "instead of the service "+err.Error())
				}
			}
		}
		h.refresh()
		return
	}
	if agent.PendingSession(h.dir) {
		if err := h.startSessionWithin(ctx, updatedSessionWait); err != nil {
			_ = agent.ProcessLog(h.dir, "desktop").Line("WARN", "session", "after the update "+err.Error())
		}
	}
}

// handOver ends the helper, whoever has started it, but not what it hosts.
func (h *macHost) handOver(ctx context.Context, r agent.UpdateRecord, force bool) error {
	ctx, cancel := context.WithTimeout(ctx, updateHandOver)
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
	r.CoreWorked = h.works() == nil
	if h.client != nil && !slices.Contains(h.client.hello.SupportedMethods, "prepare_update") {
		// A service of an earlier version cannot leave a login in place.
		if !force && !h.replaceable() {
			return agent.ErrUpdateBusy
		}
		if !enabled {
			return errUpgradeHelper
		}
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
	}
	fail := func(err error) error {
		_ = agent.ClearUpdateRecord(h.dir)
		h.afterUpdate(context.WithoutCancel(ctx))
		return err
	}
	if enabled {
		if err := agent.KeepService(h.dir, true); err != nil {
			return fail(err)
		}
		if err := h.service.forget(); err != nil {
			return fail(err)
		}
	}
	h.detach()
	if err := h.waitChild(ctx); err != nil {
		return fail(errHandoff)
	}
	in := newInstaller(h.dir)
	unlock, err := in.lock(35 * time.Second)
	if err != nil {
		return fail(err)
	}
	defer unlock()
	r.Phase = agent.UpdateReady
	if err := r.Save(h.dir); err != nil {
		return fail(err)
	}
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
