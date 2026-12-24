package agent_test

import (
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func (d *desk) hold(t *testing.T) {
	t.Helper()
	rules, err := d.db.IPRules()
	if err == nil {
		rules.Score = store.IPPause
		rules, _, err = d.db.SetIPRules(rules, nil, "platform")
	}
	if err != nil {
		t.Fatal(err)
	}
	got, err := d.db.PauseIP(store.IPPauseRequest{DeviceID: d.device, TenantID: d.tenant, Rule: store.IPScore, Score: 41, Mark: "m", Version: rules.Version, Limit: -1})
	if err != nil || got != store.IPPaused {
		t.Fatal(got, err)
	}
}

// The server has paused the computer while that could not hear it. Asking about
// the login first must not leave it in place.
func TestPauseDuringACheck(t *testing.T) {
	ends := func(t *testing.T, d *desk) {
		t.Helper()
		for i := 0; i < 1500 && d.onDisk(); i++ {
			d.core.TriggerGrantsRefresh()
			time.Sleep(20 * time.Millisecond)
		}
		if d.onDisk() {
			s := d.core.Snapshot()
			t.Fatalf("the login stays: %s phase=%s %s", s.ConnectionState, s.Lifecycle.DesktopPhase, s.View.StatusText)
		}
		d.own()
		d.until("ChatGPT stays closed", func() bool { return d.app.running.Load() && d.app.opened() == "own" })
		if ok, err := d.db.ResumeIP(d.device, store.IPScore, "score"); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	everywhere(t, []string{kindServer, kindShare}, func(t *testing.T, kind string, windows bool) {
		d := newDesk(t, kind, windows)
		d.answer(noServer)
		d.sleep(time.Hour)
		d.hold(t)
		time.Sleep(300 * time.Millisecond)
		d.answer(nil)
		ends(t, d)
	})
	t.Run("while ChatGPT is not asked to close", func(t *testing.T) {
		d := newDesk(t, kindServer, true)
		d.offline(31 * time.Minute)
		d.until("no cleanup waits", func() bool { return d.core.Snapshot().Lifecycle.DesktopPhase == "waiting_cleanup" })
		d.hold(t)
		d.answer(nil)
		ends(t, d)
	})
}

// All the time for asking is used up, for example by a night with short wakes and
// no network, and the login only waits for ChatGPT to quit. Nothing connects any
// more, so the pause in the list has to be enough.
func TestPauseWithoutTimeToAsk(t *testing.T) {
	refresh := func(d *desk, n int, done func() bool) {
		for i := 0; i < n && !done(); i++ {
			d.core.TriggerGrantsRefresh()
			time.Sleep(20 * time.Millisecond)
		}
	}
	never := func() bool { return false }
	waits := func(d *desk) bool { return d.core.Snapshot().Lifecycle.DesktopPhase == "waiting_cleanup" }
	spent := func(t *testing.T, kind string, windows bool) *desk {
		t.Helper()
		d := newDesk(t, kind, windows)
		// The Mac asks its user, who does not want to quit now. Windows cannot ask.
		d.app.refuse.Store(true)
		d.answer(noServer)
		for i := 0; i < 40 && !waits(d); i++ {
			d.sleep(16 * time.Minute)
			time.Sleep(1200 * time.Millisecond) // of the 2 seconds that these tests allow
		}
		d.until("no cleanup waits", func() bool { return waits(d) })
		return d
	}
	t.Run("ChatGPT stays open", func(t *testing.T) {
		everywhere(t, []string{kindServer}, func(t *testing.T, kind string, windows bool) {
			d := spent(t, kind, windows)
			asked := d.app.quits.Load()

			// Without a pause nobody is disturbed.
			d.answer(nil)
			refresh(d, 100, never)
			if d.app.quits.Load() != asked || !d.onDisk() || !waits(d) {
				t.Fatalf("not paused, but closed ChatGPT %d times", d.app.quits.Load()-asked)
			}

			// A pause closes ChatGPT, but does not insist again and again.
			d.hold(t)
			refresh(d, 500, func() bool { return d.app.quits.Load() != asked })
			refresh(d, 100, never)
			if n := d.app.quits.Load() - asked; n != 1 || !waits(d) {
				t.Fatalf("asked %d times to close because of the pause", n)
			}
			d.app.refuse.Store(false)
			d.app.running.Store(false) // The user quits it.
			d.own()
			d.until("not connected again", func() bool { return d.core.Snapshot().ConnectionState == "online" })
			if d.onDisk() {
				t.Fatal("the login is back during the pause")
			}
		})
	})
	t.Run("ChatGPT closes", func(t *testing.T) {
		everywhere(t, []string{kindServer}, func(t *testing.T, kind string, windows bool) {
			d := spent(t, kind, windows)
			d.app.refuse.Store(false)
			d.hold(t)
			d.answer(nil)
			refresh(d, 500, func() bool { return !d.onDisk() })
			d.own()
			d.until("ChatGPT stays closed", func() bool { return d.app.running.Load() && d.app.opened() == "own" })
			// Hosting goes on by itself after the pause.
			if ok, err := d.db.ResumeIP(d.device, store.IPScore, "score"); err != nil || !ok {
				t.Fatal(ok, err)
			}
			d.hub.DisconnectWithCode(d.device, hub.CloseCodeServerClosing, "again", nil)
			d.hosts()
		})
	})
}
