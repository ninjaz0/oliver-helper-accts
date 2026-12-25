//go:build darwin || windows

package main

import (
	"context"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

// showUpdate tells the installer of an update that the window of this program has
// loaded and called back. The state on disk is not opened before that. It reports
// false if this program ends first.
func (s *Shell) showUpdate() bool {
	r := s.start.report
	if r == nil {
		return true
	}
	select {
	case <-s.shown:
	case <-s.coreCtx.Done():
		return false
	}
	if err := s.updates.in.tell(r, agent.UpdateHealth{Shown: true}); err != nil {
		s.updates.in.log("cannot report: %v", err)
	}
	return true
}

// acceptUpdate waits until the Core works as well, if the one before did. That
// needs no connection to the server. Then the installer decides.
func (s *Shell) acceptUpdate() {
	if r := s.start.report; r != nil {
		in, h := s.updates.in, agent.UpdateHealth{Shown: true, OK: true}
		if r.CoreWorked {
			select {
			case <-s.coreReady:
				if err := s.core.works(); err != nil {
					h.OK, h.Failed = false, err.Error()
				} else if drillFault(in.dir, "core") {
					h.OK, h.Failed = false, "drill"
				}
			case <-s.coreDone:
				h.OK, h.Failed = false, s.coreError()
			case <-s.coreCtx.Done():
			}
			if s.coreCtx.Err() != nil {
				return
			}
		}
		err := in.tell(r, h)
		if err == nil {
			err = in.accepted(s.coreCtx, r)
		}
		if err != nil {
			if s.coreCtx.Err() == nil {
				in.log("not accepted: %v", err)
				s.quit()
			}
			return
		}
	}
	s.updates.begin(s.start)
	close(s.accepted)
	if drillFault(s.updates.in.dir, "crash") {
		time.Sleep(3 * time.Second)
		os.Exit(3)
	}
}

// shellWorld is the updateWorld of the real shell.
type shellWorld struct {
	s   *Shell
	dir string
}

func (w shellWorld) source() (*agent.UpdateSource, error) { return agent.NewUpdateSource(w.dir) }

func (w shellWorld) policy(ctx context.Context) (agent.UpdatePolicy, error) {
	src, err := w.source()
	if err != nil {
		return agent.UpdatePolicy{}, err
	}
	defer src.Close()
	return src.Policy(ctx)
}

func (w shellWorld) release(ctx context.Context, build int) (*update.Release, error) {
	src, err := w.source()
	if err != nil {
		return nil, err
	}
	defer src.Close()
	r, err := src.Release(ctx, build)
	if err != nil {
		return nil, err
	}
	return r, src.AppliesTo(r, w.s.runtime.Build)
}

func (w shellWorld) stage(ctx context.Context, r *update.Release, report func(agent.UpdateProgress)) (st stagedUpdate, err error) {
	src, err := w.source()
	if err != nil {
		return st, err
	}
	defer src.Close()
	app := w.s.runtime.AppPath
	if st.stage, err = src.Stage(ctx, app, r, report); err != nil {
		return st, err
	}
	st.next = agent.ReleaseFingerprint(src.GOOS, r.Files(src.GOOS, src.GOARCH))
	if st.original, err = agent.Fingerprint(app); err == nil {
		st.kept, err = w.s.updates.in.keep(app, st.stage)
	}
	return st, agent.UpdateFailsHere(err)
}

func (w shellWorld) installBlock() string {
	return agent.InstallBlock(w.s.runtime.AppPath, runtime.GOOS)
}

func (w shellWorld) downloadURL(ctx context.Context) string {
	if src, err := w.source(); err == nil {
		defer src.Close()
		ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		if target, err := src.InstallerURL(ctx); err == nil {
			return target
		}
	}
	// The portal can retry the lookup when the person opens it.
	server := strings.TrimRight(w.s.core.Snapshot().Config.ServerURL, "/")
	if server == "" {
		return ""
	}
	return server + "/"
}

func (w shellWorld) handOver(ctx context.Context, r agent.UpdateRecord, force bool) error {
	// Ask about a sign-in first. Once the installations have agreed, a login that
	// waits for ChatGPT is given up.
	if !force && !w.s.bridge.signin.makeWay(false) {
		return agent.ErrUpdateBusy
	}
	if !w.s.bridge.installsMakeWay(force) && !force {
		return agent.ErrUpdateBusy
	}
	err := agent.ErrUpdateBusy
	if w.s.bridge.signin.makeWay(force) || force {
		err = w.s.core.handOver(ctx, r, force)
	}
	if err != nil {
		w.s.bridge.installsGoOn()
	}
	return err
}

func (w shellWorld) abandon() {
	w.s.bridge.installsGoOn()
	w.s.core.abandonHandOver()
}
func (w shellWorld) startInstaller() error                   { return w.s.updates.in.start() }
func (w shellWorld) locked() bool                            { return w.s.core.Snapshot().UpdateLocked }
func (w shellWorld) lock(ctx context.Context, on bool) error { return w.s.core.lockForUpdate(ctx, on) }
func (w shellWorld) quit()                                   { w.s.quit() }

func (w shellWorld) windowOpen() bool {
	w.s.mu.Lock()
	windows := make([]*shellWindow, 0, len(w.s.windows))
	for _, sw := range w.s.windows {
		windows = append(windows, sw)
	}
	w.s.mu.Unlock()
	for _, sw := range windows {
		if sw.w.IsVisible() {
			return true
		}
	}
	return false
}

func (w shellWorld) signingIn() bool { return w.s.bridge.signin.running() }
