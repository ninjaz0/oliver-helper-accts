package server

import (
	"database/sql"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
)

// end closes the server like cmd/accts-server and returns how long that took.
func (f *gatewayFixture) end() time.Duration {
	from := time.Now()
	f.Shutdown()
	f.hub.CloseAll(hub.CloseCodeServerClosing, "shutdown")
	f.Wait()
	return time.Since(from)
}

// A computer that sleeps does not answer. It is told all the same, and finds out
// when it wakes up.
func TestEndDoesNotWaitForASleepingComputer(t *testing.T) {
	f := newGatewayFixture(t, nil)
	g, a := f.lease(t)
	c := dialV2(t, f)
	c.host(g.ID, a.Generation) // and reads nothing any more
	if took := f.end(); took > 4*time.Second {
		t.Fatal("waited", took)
	}
	for {
		if _, _, err := c.conn.Read(c.ctx); err != nil {
			if websocket.CloseStatus(err) != hub.CloseCodeServerClosing {
				t.Fatal("was not told", err)
			}
			break
		}
	}
}

// What a computer has reported is stored before the server ends, also if that
// takes longer than the server waits for an answer.
func TestEndFinishesAReport(t *testing.T) {
	f := newGatewayFixture(t, nil)
	g, a := f.lease(t)
	c := dialV2(t, f)
	c.host(g.ID, a.Generation)
	db, err := sql.Open("sqlite", f.dbPath+"?_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	hold, err := db.Begin() // nobody else can write
	if err != nil {
		t.Fatal(err)
	}
	c.send(hub.AgentMessage{Type: "rt_upload", ReqID: "r", GrantID: g.ID, AccountID: a.ID, Generation: a.Generation + 1, AccessToken: makeTestJWT("test@example.test", time.Now().Add(time.Hour).Unix()), RefreshToken: "rotated"})
	// The server is at it once the computer stays locked: it waits for the database.
	for held, until := 0, time.Now().Add(10*time.Second); held < 10; time.Sleep(5 * time.Millisecond) {
		held++
		if unlock, free := f.tryLockDevice(f.device.ID); free {
			unlock()
			held = 0
		}
		if time.Now().After(until) {
			t.Fatal("the report did not arrive")
		}
	}
	time.AfterFunc(3*streamPatience, func() { _ = hold.Rollback() })
	if took := f.end(); took < 2*streamPatience {
		t.Fatal("did not wait for the report", took)
	}
	if now, tokens, err := f.store.GetAccountTokens(a.ID); err != nil || now.Generation != a.Generation+1 || tokens.RefreshToken != "rotated" {
		t.Fatal("the report is lost", now.Generation, err)
	}
}
