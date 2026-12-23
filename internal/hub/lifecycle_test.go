package hub

import "testing"

func TestRestrictedSessionAndReplacement(t *testing.T) {
	h := New()
	q := make(chan ServerMessage, 8)
	old := h.Register("d", q, nil, nil)
	id := h.Register("d", q, nil, nil)
	push := ServerMessage{Type: "token_push", GrantID: "g", DeviceSeq: 3}
	if h.IsOnline("d") || h.Send("d", push) || h.SendTo("d", id, push) {
		t.Fatal("restricted session accepted dispatch")
	}
	if !h.Activate("d", id, ServerMessage{Type: "activated", GrantID: "g", DeviceSeq: 3}) || !h.SendTo("d", id, push) {
		t.Fatal("activation failed")
	}
	if (<-q).Type != "activated" || (<-q).Type != "token_push" {
		t.Fatal("out of order")
	}
	push.DeviceSeq++
	if h.Send("d", push) || h.SendTo("d", old, ServerMessage{}) || h.Deactivate("d", old) || !h.IsOnline("d") {
		t.Fatal("stale dispatch")
	}
	h.Stop("d")
	if h.IsOnline("d") || h.Activate("d", id, ServerMessage{Type: "activated", GrantID: "g", DeviceSeq: 4}) {
		t.Fatal("stopped session reactivated")
	}
}
