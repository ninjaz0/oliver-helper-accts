//go:build darwin || windows

package main

import (
	"context"
	"runtime"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

// acceptUpdate shows the installer of an update that this program works: its
// window has loaded and called back. It reports false if the update is undone.
// Until then nothing on disk may change.
func (s *Shell) acceptUpdate() bool {
	if r := s.start.report; r != nil {
		select {
		case <-s.shown:
		case <-s.coreCtx.Done():
			return false
		}
		if err := s.updates.in.accepted(s.coreCtx, r); err != nil {
			s.updates.in.log("not accepted: %v", err)
			s.quit()
			return false
		}
	}
	s.updates.begin(s.start)
	return true
}

// shellWorld is the updateWorld of the real shell.
type shellWorld struct {
	s   *Shell
	dir string
}

func (w shellWorld) source() (*agent.UpdateSource, error) { return agent.NewUpdateSource(w.dir) }

func (w shellWorld) policy(ctx context.Context) (agent.UpdatePolicy, error) {
	// A computer that is signed in may be asked to go first.
	if snap := w.s.core.Snapshot(); snap.Enrolled && snap.ClientUpdate != nil {
		return *snap.ClientUpdate, nil
	}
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

func (w shellWorld) stage(ctx context.Context, r *update.Release, report func(agent.UpdateProgress)) (string, error) {
	src, err := w.source()
	if err != nil {
		return "", err
	}
	defer src.Close()
	return src.Stage(ctx, w.s.runtime.AppPath, r, report)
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
	if !w.s.bridge.signin.makeWay(force) && !force {
		return agent.ErrUpdateBusy
	}
	return w.s.core.handOver(ctx, r, force)
}

func (w shellWorld) abandon()                                { w.s.core.abandonHandOver() }
func (w shellWorld) startInstaller() error                   { return startInstaller() }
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
