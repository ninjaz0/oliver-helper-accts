package agent_test

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/server"
)

// away is a computer with an account whose login the server keeps. The clock
// that counts the time asleep and the ones of the server go together.
type away struct {
	*exclusiveGateway
	card string
	gone atomic.Int64
}

func newAway(t *testing.T, grace time.Duration) *away {
	t.Helper()
	gatewayConfig = func(c *server.Config) { c.ContactGrace = grace }
	defer func() { gatewayConfig = nil }()
	w := &away{}
	var ids []string
	w.exclusiveGateway, ids = newIdleGateway(t, "first")
	w.card = ids[0]
	clock := func() time.Time { return time.Now().Add(time.Duration(w.gone.Load())) }
	w.core.Now, w.core.Steady = clock, clock
	w.core.AskFirst = time.Second
	agent.Uptime(w.core, func() time.Duration { return time.Hour + time.Since(testsBegan) + time.Duration(w.gone.Load()) })
	w.run(t)
	w.signIn(t, w.card)
	w.wait(t, w.card, "first")
	w.waitAck(t, w.card)
	w.app.running.Store(true)
	return w
}

func (w *away) state(t *testing.T, want string) {
	t.Helper()
	for until := time.Now().Add(8 * time.Second); w.core.Snapshot().ConnectionState != want; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatalf("%s instead of %s: %s", w.core.Snapshot().ConnectionState, want, w.core.Snapshot().LastError)
		}
	}
}

// leave has the computer lose contact for that long. Something may happen
// before it comes back.
func (w *away) leave(t *testing.T, d time.Duration, meanwhile func()) {
	t.Helper()
	release := w.holdStreams(t)
	w.hub.DisconnectWithCode(w.core.Snapshot().Config.DeviceID, hub.CloseCodeServerClosing, "gone", nil)
	w.state(t, "reconnecting")
	w.gone.Add(int64(d))
	w.offset.Add(int64(d))
	time.Sleep(300 * time.Millisecond) // for the deadline to be noticed
	if meanwhile != nil {
		meanwhile()
	}
	release()
}

// The server says how long a computer may go on without contact. The clients
// since 0.7.0 already follow that, so sleep or a change of the network does not
// close ChatGPT any more.
func TestShortAbsenceLeavesChatGPTAlone(t *testing.T) {
	for _, d := range []time.Duration{time.Minute, 5 * time.Minute, 10 * time.Minute, 29 * time.Minute} {
		t.Run(d.String(), func(t *testing.T) {
			w := newAway(t, 30*time.Minute)
			w.leave(t, d, nil)
			w.state(t, "online")
			time.Sleep(500 * time.Millisecond)
			w.wait(t, w.card, "first")
			if n := w.app.quits.Load(); n != 0 {
				t.Fatalf("closed ChatGPT %d times", n)
			}
		})
	}
}

// The limit still ends hosting, and so does everything the server has decided
// while the computer was away.
func TestAbsenceStillEndsHosting(t *testing.T) {
	own := func(t *testing.T, w *away) {
		t.Helper()
		for until := time.Now().Add(8 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if now, _ := os.ReadFile(w.path); string(now) == w.personal && w.app.quits.Load() > 0 {
				return
			}
			if time.Now().After(until) {
				t.Fatal("the login stayed", w.core.Snapshot().ConnectionState)
			}
		}
	}
	t.Run("too long", func(t *testing.T) {
		w := newAway(t, 30*time.Minute)
		w.leave(t, 31*time.Minute, func() { own(t, w) })
	})
	t.Run("two minutes without the setting", func(t *testing.T) {
		w := newAway(t, 0)
		w.leave(t, 3*time.Minute, func() { own(t, w) })
	})
	t.Run("computer revoked", func(t *testing.T) {
		w := newAway(t, 30*time.Minute)
		w.leave(t, 10*time.Minute, func() {
			if w.app.quits.Load() != 0 {
				t.Fatal("ended too early")
			}
			if _, err := w.db.RevokeDevice(w.core.Snapshot().Config.DeviceID, "", "", "platform"); err != nil {
				t.Fatal(err)
			}
		})
		own(t, w)
	})
	t.Run("computer revoked while connected", func(t *testing.T) {
		w := newAway(t, 30*time.Minute)
		id := w.core.Snapshot().Config.DeviceID
		if _, err := w.db.RevokeDevice(id, "", "", "platform"); err != nil {
			t.Fatal(err)
		}
		w.hub.Disconnect(id, nil)
		own(t, w)
	})
}

// An update may take longer than two minutes, because the background service does
// not come up at once. Either the server has allowed more, or it is asked first.
func TestSlowUpdateLeavesChatGPTAlone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		grace time.Duration
		takes time.Duration
	}{
		{"beyond the two minutes", 0, 125 * time.Second},
		{"within half an hour", 30 * time.Minute, 10 * time.Minute},
		{"beyond half an hour", 30 * time.Minute, 40 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := agent.Build
			t.Cleanup(func() { agent.Build = old })
			gatewayConfig = func(c *server.Config) { c.ContactGrace = tc.grace }
			defer func() { gatewayConfig = nil }()
			u := &updating{signinGateway: newSigninGateway(t), mode: "background"}
			u.home, u.ctx = filepath.Dir(u.path), t.Context()
			u.boot("700")
			card := u.addCard(t, "first", 5)
			u.exclusiveGateway.signIn(t, card)
			u.exclusiveGateway.wait(t, card, "first")
			u.online()
			u.app.running.Store(true)
			if !u.handOver().Hosting {
				t.Fatal("hosting would end")
			}
			u.end()
			u.must(agent.ClearUpdateRecord(u.dir))
			u.skipped.Add(int64(tc.takes))
			u.offset.Add(int64(tc.takes))
			u.boot("701")
			u.online()
			u.exclusiveGateway.wait(t, card, "first")
			time.Sleep(300 * time.Millisecond)
			if n := u.app.quits.Load(); n != 0 {
				t.Fatalf("closed ChatGPT %d times", n)
			}
		})
	}
}
