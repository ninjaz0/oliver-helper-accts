package agent_test

import (
	"testing"
	"time"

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
