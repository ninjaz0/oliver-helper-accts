package agent

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPendingReturnLeavesEveryLoginAlone(t *testing.T) {
	c, h := newTestCore(t)
	seedLease(t, c, h)
	d := NewDaemon("", nil, c.stateDir, []string{h})
	c.life = emptyLife()
	c.queueReturn(d.CurrentState(), "stop")
	p := c.life.PendingReturn
	p.Kept = true
	if err := removeFile(filepath.Join(h, managedMarkerFile)); err != nil {
		t.Fatal(err)
	}
	for _, login := range []string{
		`{"tokens":{"account_id":"ws","refresh_token":"unclear"}}`,
		`{"tokens":{"access_token":"unclear"}}`,
		`{"tokens":"in progress"}`,
	} {
		auth := filepath.Join(h, "auth.json")
		writeTestFile(t, auth, login)
		st := d.CurrentState()
		if err := c.recoverHome(h, d, &st, HomeOpState{}, true); err != nil {
			t.Error("reported a conflict while waiting")
		}
		if c.leaseGone(d, *p) {
			t.Error("retired the record with a possible copy present")
		}
		wantFile(t, auth, login)
	}
}

// A new login can finish while the receipt is being synced to disk.
func TestIsolationRechecksAfterReceiptWrite(t *testing.T) {
	s := newLeaseServer(t)
	s.lost = true
	c, h := leaseTakenOver(t, s.URL, `{"OPENAI_API_KEY":"mine"}`, false)
	auth := filepath.Join(h, "auth.json")
	later := personalAuthJSON(t, "lease@test", "ws", "different-at", "different-rt")
	var changed bool
	c.beforeWrite = func(path string) error {
		if filepath.Base(path) == "lifecycle.json" && c.life.Receipt == "lease_lost" && !changed {
			changed = true
			return os.WriteFile(auth, later, 0600)
		}
		return nil
	}
	startCore(t, c)
	lifeWait(t, func() bool {
		c.lifeMu.Lock()
		defer c.lifeMu.Unlock()
		return changed
	})
	if pendingReturn(c) == nil || localState(c).GrantID == "" || len(c.Snapshot().Lifecycle.Conflicts) != 0 {
		t.Fatal("must keep the record without a conflict when a possible copy appears during receipt persistence")
	}
	wantFile(t, auth, string(later))
}
