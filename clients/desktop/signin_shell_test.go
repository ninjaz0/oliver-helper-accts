//go:build darwin || windows

package main

import (
	"context"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

// handOverCore is a core that an update can replace.
type handOverCore struct{ desktopCore }

func (handOverCore) handOver(context.Context, agent.UpdateRecord, bool) error { return nil }

// OpenAI has given the login, and the core is about to save it. Whoever quits the
// program, or gets an update that cannot wait, has not cancelled that. Whoever
// clicks on cancel has, also if the program ends right afterwards.
func TestSigninIsNotCancelledByTheEnd(t *testing.T) {
	quit := func(s *Shell) { s.shutdownCore() }
	for name, tc := range map[string]struct {
		end  []func(*Shell)
		says string
	}{
		"quits": {[]func(*Shell){quit}, "exclusive_login_cancel leaving"},
		"an update that cannot wait": {[]func(*Shell){func(s *Shell) {
			if err := (shellWorld{s: s}).handOver(context.Background(), agent.UpdateRecord{}, true); err != nil {
				t.Error(err)
			}
		}}, "exclusive_login_cancel leaving"},
		"cancels":           {[]func(*Shell){func(s *Shell) { s.bridge.signin.stop() }}, "exclusive_login_cancel"},
		"cancels and quits": {[]func(*Shell){func(s *Shell) { s.bridge.signin.stop() }, quit}, "exclusive_login_cancel"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSigninFixture(t)
			b, _, _ := newTestBridge(t)
			b.signin, b.install, b.codex = f.signinController, &fakeJob{}, &fakeJob{}
			ctx, cancel := context.WithCancel(t.Context())
			s := &Shell{core: handOverCore{}, bridge: b, updates: b.updates, queue: newEventQueue(), coreCancel: cancel, coreDone: make(chan struct{}), stopWatch: make(chan struct{})}
			context.AfterFunc(ctx, func() { close(s.coreDone) })
			f.begin()
			f.wait("window")
			f.core.phase(agent.SigninSaving)
			f.wait("saving")
			for _, end := range tc.end {
				end(s)
			}
			f.core.said(t, tc.says)
		})
	}
}
