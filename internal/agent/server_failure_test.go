package agent_test

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// A database of the server that fails for a moment costs nobody a running task.
func TestServerFailureLeavesChatGPTAlone(t *testing.T) {
	g, ids := newExclusiveGateway(t, "first")
	g.signIn(t, ids[0])
	g.wait(t, ids[0], "first")
	g.waitAck(t, ids[0])
	g.app.running.Store(true)
	db, err := sql.Open("sqlite", filepath.Join(g.data, "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec("PRAGMA busy_timeout=5000; " + q); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE TRIGGER fail_contact BEFORE UPDATE OF last_seen_at ON devices BEGIN SELECT RAISE(ABORT, 'disk failure'); END")
	// The next heartbeat meets the failure.
	for until := time.Now().Add(17 * time.Second); g.core.Snapshot().ConnectionState == "online"; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("no heartbeat")
		}
	}
	exec("DROP TRIGGER fail_contact")
	for until := time.Now().Add(20 * time.Second); g.core.Snapshot().ConnectionState != "online"; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("not connected again", g.core.Snapshot().LastError)
		}
	}
	g.wait(t, ids[0], "first")
	if n := g.app.quits.Load(); n != 0 {
		t.Fatalf("closed ChatGPT %d times", n)
	}
}
