package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

type lifecycleClient struct {
	*testing.T
	ctx  context.Context
	conn *websocket.Conn
}

func dialV2(t *testing.T, f *gatewayFixture) *lifecycleClient {
	t.Helper()
	c := openStream(t, f.agent.URL, f.client)
	if f.hub.IsOnline(f.device.ID) {
		t.Fatal("registered online before verify")
	}
	return c
}

func openStream(t *testing.T, url string, client *http.Client) *lifecycleClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	t.Cleanup(cancel)
	conn, _, err := websocket.Dial(ctx, url+"/agent/v2/stream", &websocket.DialOptions{HTTPClient: client, HTTPHeader: http.Header{buildHeader: {"700"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	c := &lifecycleClient{t, ctx, conn}
	c.read("welcome")
	return c
}

// host verifies and activates a grant, and returns what is then delivered.
func (c *lifecycleClient) host(grant string, generation int64) map[string]any {
	c.Helper()
	r := c.request(hub.AgentMessage{Type: "verify", Intent: "resume", GrantID: grant, Generation: generation}, "verify_result")
	c.request(activation(r), "activated")
	return c.read("token_push")
}

// start asks for an account, as the start button does, and hosts it.
func (c *lifecycleClient) start() map[string]any {
	c.Helper()
	c.request(hub.AgentMessage{Type: "verify", Intent: "interactive"}, "verify_result")
	r := c.request(hub.AgentMessage{Type: "allocate"}, "verify_result")
	c.request(activation(r), "activated")
	return c.read("token_push")
}

func (c *lifecycleClient) send(msg hub.AgentMessage) {
	c.Helper()
	if err := wsjson.Write(c.ctx, c.conn, msg); err != nil {
		c.Fatal(err)
	}
}

func (c *lifecycleClient) read(kind string) map[string]any {
	c.Helper()
	var m map[string]any
	if err := wsjson.Read(c.ctx, c.conn, &m); err != nil || m["type"] != kind {
		c.Fatalf("want %s, got %v err=%v", kind, m["type"], err)
	}
	return m
}

func (c *lifecycleClient) request(msg hub.AgentMessage, want string) map[string]any {
	c.Helper()
	msg.ReqID = store.NewID("r")
	c.send(msg)
	r := c.read(want)
	if r["reqId"] != msg.ReqID {
		c.Fatal("wrong request id")
	}
	if r["decision"] != nil {
		for _, key := range []string{"deviceId", "tenantId", "grantId", "accountId", "mode", "deviceSeq", "generation", "serverTime", "endsAt"} {
			if _, ok := r[key]; !ok {
				c.Fatalf("missing %s", key)
			}
		}
	}
	return r
}

func activation(result map[string]any) hub.AgentMessage {
	return hub.AgentMessage{Type: "activate", GrantID: result["grantId"].(string), Mode: result["mode"].(string), DeviceSeq: int64(result["deviceSeq"].(float64)), Generation: int64(result["generation"].(float64))}
}

// The list of grants and the stream use separate connections. Clients order their
// answers by the clock of the server, also within one second.
func TestAnswersWithinASecondCanBeOrdered(t *testing.T) {
	f := newGatewayFixture(t, nil)
	base := time.Now().Truncate(time.Second)
	var us atomic.Int64
	f.store.SetClock(func() time.Time { return base.Add(time.Duration(us.Load()) * time.Microsecond) })
	g, _, err := f.store.CreateShareGrant(addShareAccount(t, f.store, "order"), f.device.ID, "", 60, "platform")
	if err != nil {
		t.Fatal(err)
	}
	c := dialV2(t, f)
	r := c.request(hub.AgentMessage{Type: "verify", Intent: "resume", GrantID: g.ID}, "verify_result")
	m := activation(r)
	c.request(m, "activated")
	c.read("token_push")
	m.Type = "heartbeat"
	at := func(text any) time.Time {
		t.Helper()
		v, err := time.Parse(time.RFC3339, text.(string))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	list := func() time.Time {
		t.Helper()
		res, err := f.client.Get(f.agent.URL + "/agent/v1/state")
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return at(out["serverTime"])
	}
	var got []time.Time
	for i := range 4 {
		us.Store(int64(100000 + 200*i))
		if i%2 == 0 {
			got = append(got, at(c.request(m, "heartbeat_ack")["serverTime"]))
		} else {
			got = append(got, list())
		}
		if want := base.Add(time.Duration(us.Load()) * time.Microsecond); !got[i].Equal(want) {
			t.Fatalf("answer %d says %v, made at %v", i, got[i], want)
		}
	}
}

func TestV2PermanentShareAndRevocation(t *testing.T) {
	f := newGatewayFixture(t, nil)
	a := addShareAccount(t, f.store, "permanent")
	pool, err := f.store.CreatePool("permanent", "", []string{a}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	if err = f.store.UpdateTenant(f.device.TenantID, store.TenantInput{Name: "Gateway", Status: "active", MaxDevices: 3, Pools: []store.TenantPoolInput{{PoolID: pool}}}, "platform"); err != nil {
		t.Fatal(err)
	}
	g, _, err := f.store.CreateShareGrantTerm(a, f.device.ID, f.device.TenantID, store.GrantTerm{FollowPoolExpiry: true}, "tenant")
	if err != nil {
		t.Fatal(err)
	}
	c := dialV2(t, f)
	r := c.request(hub.AgentMessage{Type: "verify", Intent: "resume", GrantID: g.ID}, "verify_result")
	if r["decision"] != "active" || r["endsAt"] != "" || r["accountId"] != a || f.coord.PushCurrentStateToDevice(g.DeviceID) {
		t.Fatal("verification granted dispatch or wrong metadata")
	}
	m := activation(r)
	activated := c.request(m, "activated")
	if activated["endsAt"] != "" || activated["connId"] == nil {
		t.Fatal("bad activation")
	}
	if push := c.read("token_push"); push["grantId"] != g.ID {
		t.Fatal("unexpected grant")
	}
	m.Type = "heartbeat"
	if ack := c.request(m, "heartbeat_ack"); ack["decision"] != "active" || ack["endsAt"] != "" || ack["connId"] != activated["connId"] {
		t.Fatal("invalid heartbeat")
	}
	checkHosting := func(want bool) {
		t.Helper()
		snap, err := f.store.BuildSnapshot("tenant", f.device.TenantID, f.hub.IsOnline)
		if err != nil || len(snap.Devices) != 1 || !snap.Devices[0].Online || snap.Devices[0].Hosting != want {
			t.Fatalf("expected a recently active device with hosting=%v, err=%v", want, err)
		}
	}
	checkHosting(true)
	if _, _, err = f.store.ReleaseGrant(g.ID, "", false, "platform"); err != nil {
		t.Fatal(err)
	}
	if ack := c.request(m, "heartbeat_ack"); ack["decision"] != "revoked" || f.hub.IsOnline(g.DeviceID) {
		t.Fatal("revoked session still dispatchable")
	}
	checkHosting(false)
}

func TestV2InteractiveAllocateStopAndReconnect(t *testing.T) {
	f := newGatewayFixture(t, nil)
	a := addShareAccount(t, f.store, "single")
	if err := f.store.UpdateTenant(f.device.TenantID, store.TenantInput{Name: "Gateway", Status: "active", MaxDevices: 3, Mode: &store.TenantModeConfig{AccessMode: store.AccessSingle, SingleAccountID: a}}, "platform"); err != nil {
		t.Fatal(err)
	}
	c := dialV2(t, f)
	verify := hub.AgentMessage{Type: "verify", Intent: "resume"}
	if r := c.request(verify, "verify_result"); r["decision"] != "none" {
		t.Fatal("cold start allocated")
	}
	c.request(hub.AgentMessage{Type: "allocate"}, "error")
	f.coord.SyncTenantDevices(t.Context(), f.device.TenantID)
	verify.Intent = "interactive"
	if r := c.request(verify, "verify_result"); r["decision"] != "none" {
		t.Fatal("verification allocated")
	}
	r := c.request(hub.AgentMessage{Type: "allocate"}, "verify_result")
	if r["decision"] != "active" || r["accountId"] != a || f.hub.IsOnline(f.device.ID) {
		t.Fatal("allocation activated session")
	}
	m := activation(r)
	c.request(m, "activated")
	c.read("token_push")
	f.call(t, "/agent/v1/stop", map[string]any{}, 200)
	if f.hub.IsOnline(f.device.ID) || f.coord.PushCurrentStateToDevice(f.device.ID) {
		t.Fatal("still dispatching after stop")
	}
	c.request(verify, "error")
	c = dialV2(t, f)
	verify.Intent = "resume"
	verify.GrantID = m.GrantID
	if r = c.request(verify, "verify_result"); r["decision"] != "none" {
		t.Fatal("stop was not durable")
	}
	c.request(m, "error")
	verify.Intent = "interactive"
	c.request(verify, "verify_result")
	r = c.request(hub.AgentMessage{Type: "allocate", GrantID: m.GrantID}, "verify_result")
	c.request(activation(r), "activated")
	c.read("token_push")
	if _, _, err := f.store.ReleaseGrant(m.GrantID, "", false, "platform"); err != nil {
		t.Fatal(err)
	}
	c.conn.CloseNow()
	c = dialV2(t, f)
	f.coord.SyncTenantDevices(t.Context(), f.device.TenantID)
	if r = c.request(verify, "verify_result"); r["decision"] != "revoked" {
		t.Fatal("stale grant")
	}
	if g, err := f.store.GetActiveGrantForDevice(f.device.ID); err != nil || g != nil {
		t.Fatal("reconnect auto-dispatched")
	}
}

func TestV2LeaseSyncAndReturnReceipt(t *testing.T) {
	f := newGatewayFixture(t, nil)
	g, a := f.lease(t)
	c := dialV2(t, f)
	v := hub.AgentMessage{Type: "verify", Intent: "resume", GrantID: g.ID, Generation: a.Generation + 1}
	r := c.request(v, "verify_result")
	c.request(activation(r), "error")
	upload := hub.AgentMessage{Type: "sync_upload", GrantID: g.ID, AccountID: a.ID, Generation: a.Generation + 1, AccessToken: makeTestJWT("test@example.test", time.Now().Add(time.Hour).Unix()), RefreshToken: "synced"}
	if ack := c.request(upload, "upload_ack"); ack["ok"] != true {
		t.Fatal("sync failed")
	}
	r = c.request(v, "verify_result")
	if r["generation"] != float64(upload.Generation) {
		t.Fatal("generation missing")
	}
	c.request(activation(r), "activated")
	if state := c.read("grant_state"); state["refreshToken"] != nil {
		t.Fatal("replayed acknowledged credentials")
	}
	upload.Type, upload.Reason = "", "stop"
	f.call(t, "/agent/v1/lease/return/upload", upload, 200)
	path := "/agent/v1/lease/return/receipt?grantId=" + g.ID
	if rec := f.call(t, path, nil, 200); rec["status"] != "returning" || rec["closedAt"] != "" {
		t.Fatal(rec)
	}
	confirm := hub.AgentMessage{GrantID: g.ID, AccountID: a.ID, Generation: upload.Generation, Wiped: true, Reason: "stop"}
	f.call(t, "/agent/v1/lease/return/confirm", confirm, 200)
	f.call(t, "/agent/v1/lease/return/confirm", confirm, 200)
	if rec := f.call(t, path, nil, 200); rec["status"] != "returned" || rec["closedAt"] == "" || rec["finalGeneration"] != float64(upload.Generation) {
		t.Fatal(rec)
	}
	if rec := f.call(t, path+fmt.Sprintf("&generation=%d", a.Generation), nil, 200); rec["status"] != "unknown" {
		t.Fatal(rec)
	}
	if d, err := f.store.DispatchState(g.DeviceID); err != nil || d.Enabled {
		t.Fatal("stop ignored")
	}
}

func TestReadingDoesNotExtendLease(t *testing.T) {
	f := newGatewayFixture(t, nil)
	var offset atomic.Int64
	base := time.Now()
	f.store.SetClock(func() time.Time { return base.Add(time.Duration(offset.Load()) * time.Second) })
	g, a := f.lease(t)
	if err := f.store.RecordGrantPush(g.ID); err != nil {
		t.Fatal(err)
	}
	offset.Store(100)
	checkPresence := func(online bool) {
		t.Helper()
		snap, err := f.store.BuildSnapshot("tenant", f.device.TenantID, f.hub.IsOnline)
		if err != nil || len(snap.Devices) != 1 || len(snap.Grants) != 1 {
			t.Fatalf("invalid portal state: %v", err)
		}
		d := snap.Devices[0]
		if d.Online != online || snap.Grants[0].DeviceOnline != online || (snap.Summary.OnlineDevices == 1) != online ||
			d.Hosting || f.hub.IsOnline(d.ID) {
			t.Fatalf("client presence %v, want %v, hosting %v", d.Online, online, d.Hosting)
		}
		if online && d.LastSeenAt != store.FormatTime(f.store.Now().Unix()) {
			t.Fatal("portal did not show the last client contact")
		}
	}
	checkPresence(false)
	f.call(t, "/agent/v1/state", nil, 200)
	checkPresence(true)
	offset.Store(146)
	checkPresence(false)
	f.call(t, "/agent/v1/state", nil, 200)
	checkPresence(true)
	if d, err := f.store.LookupActiveDeviceByTokenHash(f.device.TokenHash); err != nil || d.LastSeenAt != f.device.LastSeenAt {
		t.Fatal("reading touched the heartbeat")
	}
	offset.Store(7201)
	if err := f.coord.ExpireGrants(); err != nil {
		t.Fatal(err)
	}
	offset.Store(101)
	rec := f.call(t, "/agent/v1/lease/return/receipt?grantId="+g.ID, nil, 200)
	if rec["status"] != "returning" || rec["closedAt"] == "" {
		t.Fatal(rec)
	}
	f.call(t, "/agent/v1/lease/return/confirm", hub.AgentMessage{GrantID: g.ID, AccountID: a.ID, Generation: a.Generation, Wiped: true}, 200)
	if got, err := f.store.GetAccount(a.ID); err != nil || got.Mode != store.ModeLeaseLost || got.RefreshOwner != store.RefreshOwnerNone {
		t.Fatalf("cleanup must leave the account lost: %s %v", got.Mode, err)
	}
}

func TestV2LeaseDeliveryAndExpiry(t *testing.T) {
	f := newGatewayFixture(t, nil)
	var offset atomic.Int64
	base := time.Now()
	f.store.SetClock(func() time.Time { return base.Add(time.Duration(offset.Load()) * time.Second) })
	g, a := f.lease(t)
	c := dialV2(t, f)
	r := c.request(hub.AgentMessage{Type: "verify", Intent: "resume", GrantID: g.ID, Generation: a.Generation}, "verify_result")
	if r["decision"] != "active" || r["endsAt"] != store.FormatTime(g.EndsAt) {
		t.Fatal("unexpected lease verdict")
	}
	if cur, err := f.store.GetActiveGrantForDevice(g.DeviceID); err != nil || cur.LastPushAt != 0 {
		t.Fatal("verify attempted delivery")
	}
	m := activation(r)
	c.request(m, "activated")
	if c.read("token_push")["grantId"] != g.ID {
		t.Fatal("wrong grant")
	}
	if cur, err := f.store.GetActiveGrantForDevice(g.DeviceID); err != nil || cur.LastPushAt == 0 || cur.LastAckGeneration != 0 {
		t.Fatal("lost delivery evidence")
	}
	offset.Store(600)
	m.Type = "heartbeat"
	if ack := c.request(m, "heartbeat_ack"); ack["decision"] != "returning" || f.hub.IsOnline(g.DeviceID) {
		t.Fatal("expired lease still active")
	}
}

func TestV2RechecksGrantAtActivation(t *testing.T) {
	f := newGatewayFixture(t, nil)
	g, a := f.lease(t)
	c := dialV2(t, f)
	r := c.request(hub.AgentMessage{Type: "verify", Intent: "resume", GrantID: g.ID, Generation: a.Generation}, "verify_result")
	if _, _, err := f.store.ReleaseGrant(g.ID, "", true, "platform"); err != nil {
		t.Fatal(err)
	}
	if out := c.request(activation(r), "verify_result"); out["decision"] != "revoked" || f.hub.IsOnline(g.DeviceID) {
		t.Fatal("revoked grant activated")
	}
	rec := f.call(t, "/agent/v1/lease/return/receipt?grantId="+g.ID, nil, 200)
	if rec["status"] != "revoked" {
		t.Fatal(rec)
	}
}

// The limit reaches the client, and a rented account keeps the short one.
func TestSilenceIsPartOfTheConfirmation(t *testing.T) {
	for _, rental := range []bool{false, true} {
		f := newGatewayFixture(t, nil)
		f.contactGrace = 30 * time.Minute
		a := addShareAccount(t, f.store, "silent")
		create, want := f.store.CreateShareGrantTerm, float64(1800)
		if rental {
			db := rawDB(t, f.dbPath)
			if _, err := db.Exec("UPDATE accounts SET dispatch_mode='lease' WHERE id=?", a); err != nil {
				t.Fatal(err)
			}
			create, want = f.store.CreateRentalGrantTerm, 0
		}
		g, _, err := create(a, f.device.ID, "", store.GrantTerm{Minutes: 60}, "platform")
		if err != nil {
			t.Fatal(err)
		}
		c := dialV2(t, f)
		m := activation(c.request(hub.AgentMessage{Type: "verify", Intent: "resume", GrantID: g.ID}, "verify_result"))
		c.request(m, "activated")
		c.read("token_push")
		m.Type = "heartbeat"
		if ack := c.request(m, "heartbeat_ack"); ack["graceSeconds"] != want || ack["endsAt"] == "" {
			t.Fatal(rental, ack)
		}
	}
}

func TestHTTPReturnReasons(t *testing.T) {
	for _, reason := range []string{"stop", "user_return"} {
		t.Run(reason, func(t *testing.T) {
			f := newGatewayFixture(t, nil)
			g, a := f.lease(t)
			path := "/agent/v1/lease/return"
			upload := hub.AgentMessage{GrantID: g.ID, AccountID: a.ID, Generation: a.Generation + 1, AccessToken: makeTestJWT("test@example.test", time.Now().Add(time.Hour).Unix()), RefreshToken: "uploaded", Reason: reason}
			r := f.call(t, path+"/upload", upload, 200)
			if d, err := f.store.DispatchState(g.DeviceID); err != nil || d.Enabled != (reason == "user_return") {
				t.Fatal("phase one dispatch state")
			}
			// Losing the optional reason on a retry must not undo a prior stop.
			confirm := hub.AgentMessage{GrantID: g.ID, AccountID: a.ID, Generation: int64(r["generation"].(float64)), Wiped: true}
			f.call(t, path+"/confirm", confirm, 200)
			f.call(t, path+"/confirm", confirm, 200)
			if d, err := f.store.DispatchState(g.DeviceID); err != nil || d.Enabled != (reason == "user_return") || d.Excluded != a.ID {
				t.Fatal("phase two dispatch state")
			}
			confirm.Generation--
			f.call(t, path+"/confirm", confirm, 409)
		})
	}
}

// Follow the desktop's explicit selection path when the device has no local
// copy. A lease may be collected once, never reissued as a fresh selection.
func TestV2FirstLeaseSelection(t *testing.T) {
	f := newGatewayFixture(t, nil)
	g, a := f.lease(t)
	verify := hub.AgentMessage{Type: "verify", Intent: "interactive", GrantID: g.ID}
	choose := func(c *lifecycleClient, want string) map[string]any {
		t.Helper()
		v := c.request(verify, "verify_result")
		return c.request(hub.AgentMessage{Type: "allocate", GrantID: g.ID, DeviceSeq: int64(v["deviceSeq"].(float64))}, want)
	}
	c := dialV2(t, f)
	result := choose(c, "verify_result")
	if result["decision"] != "active" || result["accountId"] != a.ID || result["generation"] != float64(a.Generation) || f.hub.IsOnline(g.DeviceID) {
		t.Fatal("selection must verify the existing lease without activating it")
	}
	c.request(activation(result), "activated")
	if pushed := c.read("token_push"); pushed["grantId"] != g.ID || pushed["generation"] != float64(a.Generation) {
		t.Fatal("first delivery did not match the verified lease")
	}
	c.conn.CloseNow()
	choose(dialV2(t, f), "error")
	if f.hub.IsOnline(g.DeviceID) {
		t.Fatal("selection replayed a previously delivered lease")
	}
}

func TestPresenceWriteFailureStillReturnsGrants(t *testing.T) {
	f := newGatewayFixture(t, nil)
	g, _ := f.lease(t)
	db := rawDB(t, f.dbPath)
	if _, err := db.Exec("CREATE TRIGGER fail_presence BEFORE UPDATE OF last_client_seen_at ON devices BEGIN SELECT RAISE(ABORT, 'presence failed'); END"); err != nil {
		t.Fatal(err)
	}
	state := f.call(t, "/agent/v1/state", nil, 200)
	if grant, ok := state["grant"].(map[string]any); !ok || grant["id"] != g.ID {
		t.Fatal("presence write hid the active grant")
	}
}

// Every client takes an error frame for the end of its grant. It then closes
// ChatGPT and puts the own login back, although the grant is as good as before.
func TestDatabaseFailureDoesNotEndTheGrant(t *testing.T) {
	for _, step := range []string{"verify", "activate", "heartbeat"} {
		t.Run(step, func(t *testing.T) {
			f := newGatewayFixture(t, nil)
			g, _, err := f.store.CreateShareGrantTerm(addShareAccount(t, f.store, "failing"), f.device.ID, "", store.GrantTerm{Minutes: 60}, "platform")
			if err != nil {
				t.Fatal(err)
			}
			db := rawDB(t, f.dbPath)
			c := dialV2(t, f)
			msg := hub.AgentMessage{Type: "verify", Intent: "resume", GrantID: g.ID}
			if step != "verify" {
				msg = activation(c.request(msg, "verify_result"))
			}
			if step == "heartbeat" {
				c.request(msg, "activated")
				c.read("token_push")
				msg.Type = "heartbeat"
			}
			if _, err := db.Exec("CREATE TRIGGER fail_contact BEFORE UPDATE OF last_seen_at ON devices BEGIN SELECT RAISE(ABORT, 'disk failure'); END"); err != nil {
				t.Fatal(err)
			}
			msg.ReqID = "failing"
			c.send(msg)
			var got map[string]any
			if err := wsjson.Read(c.ctx, c.conn, &got); err == nil || c.ctx.Err() != nil {
				t.Fatal("the client was told", got, err)
			}
			if _, err := db.Exec("DROP TRIGGER fail_contact"); err != nil {
				t.Fatal(err)
			}
			if push := dialV2(t, f).host(g.ID, 0); push["grantId"] != g.ID {
				t.Fatal("cannot go on", push)
			}
		})
	}
	t.Run("a refusal is still told", func(t *testing.T) {
		f := newGatewayFixture(t, nil)
		c := dialV2(t, f)
		c.request(hub.AgentMessage{Type: "verify", Intent: "resume", DeviceSeq: 1 << 40}, "error")
	})
}

// Clients since 0.7.0 let the person sign in again only after exactly this
// answer, see deviceRevoked in internal/agent. Other words here would leave
// revoked computers blocked that nobody can update.
func TestAnswerToARevokedComputer(t *testing.T) {
	f := newGatewayFixture(t, nil)
	if _, err := f.store.RevokeDevice(f.device.ID, "", "", "platform"); err != nil {
		t.Fatal(err)
	}
	r, err := f.client.Get(f.agent.URL + "/agent/v1/lease/return/receipt?grantId=g")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	body, err := io.ReadAll(r.Body)
	if err != nil || r.StatusCode != 401 || strings.TrimSpace(string(body)) != `{"error":"设备未登录或已被吊销"}` ||
		r.Header.Get("Content-Type") != "application/json; charset=utf-8" || r.Header.Get("Cache-Control") != "no-store" {
		t.Fatal(r.StatusCode, r.Header, string(body), err)
	}
}
