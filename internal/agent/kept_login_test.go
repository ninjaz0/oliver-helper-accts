package agent

import (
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
