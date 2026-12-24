package agent

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
)

// A long retry delay must not consume the entire verification window.
func TestExpiryInterruptsRetryDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := managedShare(t, "")
		c.Steady = time.Now
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		c.runCtx = ctx
		d := c.daemon
		d.ServerURL = "http://127.0.0.1:1"
		var attempts atomic.Int32
		d.HTTPClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			attempts.Add(1)
			return nil, errors.New("offline")
		})}
		now := c.clock()
		c.confirm = &confirmation{grantID: "g", mode: "share", sent: now, last: now, deadlineWall: now.wall.Add(32 * time.Second), deadlineMono: now.mono.Add(32 * time.Second)}
		go c.runV2(ctx, d, "", c.life.Epoch)
		go c.deadlineLoop(ctx)
		// Attempts at 0, 1, 3, 7, 15 and 31 seconds. Next ordinary attempt at 61.
		time.Sleep(31500 * time.Millisecond)
		synctest.Wait()
		before := attempts.Load()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if after := attempts.Load(); before == 0 || c.asking == nil || after == before {
			t.Fatalf("no fresh check at expiry: attempts %d -> %d, asking=%t", before, after, c.asking != nil)
		}
	})
}

// A heartbeat may already be in the reader when the deadline loop starts
// checking again. A shorter usage deadline must follow the installed login.
func TestLateHeartbeatDuringCheck(t *testing.T) {
	c, _ := managedShare(t, "")
	base := time.Now().UTC().Truncate(time.Second)
	var elapsed atomic.Int64
	c.Steady = func() time.Time { return base.Add(time.Duration(elapsed.Load())) }
	c.NowMono = c.Steady
	v := hub.ServerMessage{Type: "activated", Decision: "active", ReqID: "r", ConnID: 7, DeviceID: "dev", TenantID: "ten", GrantID: "g", AccountID: "account", Mode: "share", Generation: 42, DeviceSeq: 1,
		ServerTime: base.Format(time.RFC3339), EndsAt: base.Add(time.Hour).Format(time.RFC3339)}
	var err error
	c.confirm, err = confirmed(v, c.clock())
	if err != nil {
		t.Fatal(err)
	}
	c.daemon.HeartbeatSec = time.Second
	err = streamCase(t, c, v, func(ctx context.Context, conn *websocket.Conn) {
		var m hub.AgentMessage
		if wsjson.Read(ctx, conn, &m) != nil {
			return
		}
		c.lifeMu.Lock()
		elapsed.Store(int64(121 * time.Second))
		if !c.askFirstLocked(c.daemon, c.confirm) {
			t.Error("no check")
		}
		c.lifeMu.Unlock()
		ack := v
		ack.Type, ack.ReqID, ack.EndsAt = "heartbeat_ack", m.ReqID, base.Add(123*time.Second).Format(time.RFC3339)
		ack.VerifyBy = &ack.EndsAt
		_ = wsjson.Write(ctx, conn, ack)
	})
	if !errors.Is(err, errConfirmExpired) {
		t.Fatal(err)
	}
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	elapsed.Store(int64(123 * time.Second))
	if !c.askedEnoughLocked(c.clock()) || !c.deadlineLocked(c.confirm, c.clock()).interrupt {
		t.Fatal("lost the earlier verification deadline")
	}
}

// ChatGPT waits ten seconds for the server after the login was taken back. The
// attempts before that must not have made the next one later.
func TestRetriesGoOnAfterCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := managedShare(t, "")
		app := desktopForTest(c)
		c.Steady = time.Now
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		c.runCtx = ctx
		d := c.daemon
		d.ServerURL = "http://127.0.0.1:1"
		var last atomic.Int64
		var attempts atomic.Int32
		d.HTTPClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			attempts.Add(1)
			last.Store(time.Now().UnixNano())
			return nil, errors.New("offline")
		})}
		now := c.clock()
		c.confirm = &confirmation{grantID: "g", mode: "share", sent: now, last: now, deadlineWall: now.wall.Add(time.Minute), deadlineMono: now.mono.Add(time.Minute)}
		go c.runV2(ctx, d, "", c.life.Epoch)
		go c.deadlineLoop(ctx)
		time.Sleep(time.Minute - 500*time.Millisecond)
		synctest.Wait()
		before := attempts.Load()
		time.Sleep(askFirst + time.Second)
		synctest.Wait()
		during := attempts.Load() - before
		if during < 10 || during > 13 {
			t.Fatalf("unexpected attempts around expiry: %d", during)
		}
		if c.asking != nil || app.running.Load() {
			t.Fatal("the login stayed")
		}
		for range 3 {
			time.Sleep(3 * time.Second)
			synctest.Wait()
			if since := time.Since(time.Unix(0, last.Load())); since > 5*time.Second {
				t.Fatalf("no attempt for %v", since)
			}
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		before = attempts.Load()
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		after := attempts.Load() - before
		t.Logf("attempts around expiry: %d, in two minutes of continued outage: %d", during, after)
		if after < 3 || after > 5 {
			t.Fatal("normal retry delay did not resume")
		}
	})
}

// Taking the login back lets go of the lock while it waits for ChatGPT, or for
// an earlier change of it. The stream that comes back in this moment has to wait
// as well: if it gave up, somebody would have to start hosting by hand.
func TestStreamWaitsWhileTheLoginGoes(t *testing.T) {
	c, _ := managedShare(t, "")
	app := desktopForTest(c)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c.runCtx = ctx
	d := c.daemon
	d.ServerURL = "http://127.0.0.1:1"
	var attempts atomic.Int32
	d.HTTPClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		attempts.Add(1)
		return nil, errors.New("offline")
	})}
	c.AskFirst = 300 * time.Millisecond
	now := c.clock()
	c.confirm = &confirmation{grantID: "g", mode: "share", sent: now, last: now, deadlineWall: now.wall, deadlineMono: now.mono}
	ended := make(chan error, 1)
	c.desk.io.Lock() // an earlier change of ChatGPT is not over
	go func() { ended <- c.runV2(ctx, d, "", c.life.Epoch) }()
	go c.deadlineLoop(ctx)
	lifeWait(t, func() bool {
		c.lifeMu.Lock()
		defer c.lifeMu.Unlock()
		return c.life.Op != nil
	})
	select {
	case err := <-ended:
		c.desk.io.Unlock()
		t.Fatal("gave up while the login was taken back:", err)
	case <-time.After(1500 * time.Millisecond):
	}
	c.desk.io.Unlock()
	lifeWait(t, func() bool { return !app.running.Load() })
	// ChatGPT waits ten seconds for the account to return. It must not take longer
	// until the next attempts because the login took a while to go.
	before := attempts.Load()
	time.Sleep(5 * time.Second)
	if n := attempts.Load() - before; n < 2 {
		t.Fatalf("%d attempts in five seconds", n)
	}
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	if c.life.TargetGrant == nil || c.life.Op != nil {
		t.Fatal("does not go on with the same grant")
	}
}
