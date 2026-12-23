package hub

import (
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func TestBuildTokenPushEnforcesRefreshOwnerBoundary(t *testing.T) {
	bundle := vault.TokenBundle{
		AccessToken:      "at-1",
		RefreshToken:     "real-rt-secret",
		IDToken:          "id-1",
		ChatGPTAccountID: "cg-1",
	}
	accShared := store.Account{
		ID:           "acc_1",
		Mode:         store.ModeShared,
		RefreshOwner: store.RefreshOwnerServer,
		Generation:   3,
	}
	msgShare := BuildTokenPush(store.Grant{ID: "grt_1", DeviceID: "dev_1", Kind: store.GrantShare}, accShared, bundle)
	if msgShare.RefreshToken != vault.PlaceholderRefreshToken {
		t.Fatalf("Mode A leaked real RT: %q", msgShare.RefreshToken)
	}

	// Mode B for non-owner must NEVER receive real RT.
	accLeased := store.Account{
		ID:           "acc_1",
		Mode:         store.ModeLeased,
		RefreshOwner: store.DeviceOwner("dev_2"),
		Generation:   4,
	}
	msgWrongOwner := BuildTokenPush(store.Grant{ID: "grt_2", DeviceID: "dev_1", Kind: store.GrantLease}, accLeased, bundle)
	if msgWrongOwner.RefreshToken != vault.PlaceholderRefreshToken {
		t.Fatalf("Mode B sent real RT to non-owner: %q", msgWrongOwner.RefreshToken)
	}

	// Mode B for rightful owner receives real RT only while grant is active.
	msgReturning := BuildTokenPush(store.Grant{ID: "grt_2", DeviceID: "dev_2", Kind: store.GrantLease, Status: store.GrantStatusReturning}, accLeased, bundle)
	if msgReturning.RefreshToken != vault.PlaceholderRefreshToken {
		t.Fatalf("Mode B sent real RT for returning grant: %q", msgReturning.RefreshToken)
	}

	msgOwner := BuildTokenPush(store.Grant{ID: "grt_2", DeviceID: "dev_2", Kind: store.GrantLease, Status: store.GrantStatusActive}, accLeased, bundle)
	if msgOwner.RefreshToken != "real-rt-secret" {
		t.Fatalf("Mode B owner did not receive real RT: %q", msgOwner.RefreshToken)
	}
}

func TestHubManagedCloseReplacementQueueFullAndCloseAll(t *testing.T) {
	h := New()

	// 1. Replacement closes old connection with CloseCodeReplaced.
	send1 := make(chan ServerMessage, 1)
	close1 := make(chan CloseDirective, 1)
	id1 := h.Register("dev_1", send1, close1, func() {})

	send2 := make(chan ServerMessage, 1)
	close2 := make(chan CloseDirective, 1)
	id2 := h.Register("dev_1", send2, close2, func() {})
	host := func(device string, id uint64, ch chan ServerMessage) {
		t.Helper()
		if !h.Activate(device, id, ServerMessage{Type: "activated", GrantID: "g", DeviceSeq: 1}) {
			t.Fatal("cannot activate")
		}
		<-ch
	}
	host("dev_1", id2, send2)

	select {
	case dir := <-close1:
		if dir.Code != CloseCodeReplaced {
			t.Fatalf("expected CloseCodeReplaced, got %d", dir.Code)
		}
	default:
		t.Fatal("expected old connection to receive CloseDirective on replacement")
	}

	// Stale Unregister must not remove active conn2.
	h.Unregister("dev_1", id1)
	if !h.IsOnline("dev_1") {
		t.Fatal("stale Unregister removed newer connection")
	}

	// 2. Queue-full Send returns false without blocking.
	if !h.Send("dev_1", ServerMessage{Type: "ping"}) {
		t.Fatal("expected first send to succeed")
	}
	if h.Send("dev_1", ServerMessage{Type: "ping"}) {
		t.Fatal("expected send to full queue to return false")
	}

	// 3. DisconnectWithCode delivers finalMsg and prevents further Sends.
	rev := &ServerMessage{Type: "revoked", Reason: "test revoke"}
	h.DisconnectWithCode("dev_1", CloseCodeDeviceRevoked, "revoked", rev)
	if h.IsOnline("dev_1") {
		t.Fatal("device should be offline after DisconnectWithCode")
	}
	if h.Send("dev_1", ServerMessage{Type: "ping"}) {
		t.Fatal("Send should fail after DisconnectWithCode")
	}
	dir := <-close2
	if dir.Code != CloseCodeDeviceRevoked || dir.FinalMsg == nil || dir.FinalMsg.Type != "revoked" {
		t.Fatalf("unexpected close directive: %+v", dir)
	}
	h.Unregister("dev_1", id2)

	// 4. Concurrent Send + CloseAll under -race.
	var closedCount atomic.Int32
	for i := 0; i < 8; i++ {
		devID := "dev_bulk_" + string(rune('a'+i))
		ch := make(chan ServerMessage, 4)
		cch := make(chan CloseDirective, 1)
		host(devID, h.Register(devID, ch, cch, func() {}), ch)
		go func(c chan CloseDirective) {
			if d := <-c; d.Code == CloseCodeServerClosing {
				closedCount.Add(1)
			}
		}(cch)
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			h.Send("dev_bulk_a", ServerMessage{Type: "ping"})
		}
	}()
	go func() {
		defer wg.Done()
		h.CloseAll(CloseCodeServerClosing, "shutdown")
	}()
	wg.Wait()
	if h.IsOnline("dev_bulk_a") {
		t.Fatal("expected all devices offline after CloseAll")
	}
}

func TestBuildGrantStateAndDisconnectFallback(t *testing.T) {
	acc := store.Account{
		ID:               "acc_9",
		Email:            "lease@example.com",
		PlanType:         "pro",
		ChatGPTAccountID: "cg-9",
		ChatGPTUserID:    "usr-9",
		Generation:       7,
		ATExpiresAt:      1766150000,
	}
	g := store.Grant{
		ID:       "grt_9",
		DeviceID: "dev_9",
		Kind:     store.GrantLease,
		Status:   store.GrantStatusActive,
		EndsAt:   1766200000,
	}
	gs := BuildGrantState(g, acc)
	if gs.Type != "grant_state" || gs.GrantID != "grt_9" || gs.Generation != 7 ||
		gs.ChatGPTAccountID != "cg-9" || gs.ChatGPTUserID != "usr-9" || gs.RefreshToken != "" || gs.AccessToken != "" {
		t.Fatalf("unexpected BuildGrantState payload: %+v", gs)
	}

	// Without closeCh, Disconnect still delivers finalMsg and invokes closeFn.
	h := New()
	send := make(chan ServerMessage, 2)
	var closed atomic.Bool
	h.Activate("dev_9", h.Register("dev_9", send, nil, func() { closed.Store(true) }), ServerMessage{Type: "activated", GrantID: "g"})
	<-send
	h.Disconnect("dev_9", &ServerMessage{Type: "revoked", Reason: "bye"})
	if !closed.Load() {
		t.Fatal("expected closeFn to be called")
	}
	msg := <-send
	if msg.Type != "revoked" || msg.Reason != "bye" {
		t.Fatalf("expected revoked message on fallback send channel, got %+v", msg)
	}
}

func TestLiveGrantChangeIsBoundAndSingleUse(t *testing.T) {
	for _, tc := range []string{"accept", "not-capable", "new-socket", "stop", "wrong-tenant", "wrong-grant", "new-seq", "not-active", "expired"} {
		t.Run(tc, func(t *testing.T) {
			h := New()
			ch := make(chan ServerMessage, 4)
			conn := h.Register("device", ch, nil, func() {})
			if tc != "not-capable" {
				h.EnableChanges("device", conn)
			}
			if !h.Activate("device", conn, ServerMessage{Type: "activated", GrantID: "old", DeviceSeq: 4}) {
				t.Fatal("cannot activate")
			}
			<-ch
			g := store.Grant{DeviceID: "device", TenantID: "tenant", Kind: store.GrantShare, Status: store.GrantStatusActive, AccountID: "account", ID: "new", DeviceSeq: 5}
			if tc == "not-active" {
				g.Status = store.GrantStatusStandby
			}
			session := h.Current("device")
			if h.OfferChange(session, "other", g) {
				t.Fatal("wrong source accepted")
			}
			ok := h.OfferChange(session, "old", g)
			if tc == "not-capable" || tc == "not-active" {
				if ok || len(ch) != 0 || !h.IsOnline("device") {
					t.Fatal("unsolicited handoff")
				}
				return
			}
			if !ok || h.IsOnline("device") || h.OfferChange(session, "old", g) {
				t.Fatal("did not retire the delivery route")
			}
			m := <-ch
			if m.Type != "grant_changed" || m.ConnID != conn || m.AccessToken != "" || m.RefreshToken != "" || m.IDToken != "" {
				t.Fatal("invalid change notice")
			}
			if !h.Replacing("device", conn, AgentMessage{GrantID: "old", DeviceSeq: 4}) {
				t.Fatal("late frame not recognized")
			}
			tenant := "tenant"
			q := AgentMessage{Type: "verify", Intent: "replace", PreviousGrantID: m.PreviousGrantID, GrantID: m.GrantID, AccountID: m.AccountID, Mode: m.Mode, DeviceSeq: m.DeviceSeq}
			switch tc {
			case "new-socket":
				conn = h.Register("device", ch, nil, func() {})
			case "stop":
				h.Stop("device")
			case "wrong-tenant":
				tenant = "other"
			case "wrong-grant":
				q.GrantID = "other"
			case "new-seq":
				q.DeviceSeq++
			case "expired":
				h.conns["device"].offerUntil = time.Time{}
			}
			if h.TakeChange("device", tenant, conn, q) != (tc == "accept") || h.TakeChange("device", tenant, conn, q) {
				t.Fatal("invalid or replayed offer")
			}
		})
	}
}

func TestNegativeReturnAckIsExplicit(t *testing.T) {
	raw, err := json.Marshal(AgentMessage{Type: "return_ack", OK: false})
	if err != nil {
		t.Fatal(err)
	}
	var ack struct {
		OK *bool `json:"ok"`
	}
	if err = json.Unmarshal(raw, &ack); err != nil || ack.OK == nil || *ack.OK {
		t.Fatalf("%s %v", raw, err)
	}
}
