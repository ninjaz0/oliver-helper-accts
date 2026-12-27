package main

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

func TestCheckupCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan struct{}, 2)
	done := make(chan struct{}, 2)
	returned := make(chan checkupResult, 1)
	block := func(ctx context.Context, max time.Duration) {
		if d, ok := ctx.Deadline(); !ok || time.Until(d) > max {
			t.Error("missing deadline")
		}
		started <- struct{}{}
		<-ctx.Done()
		done <- struct{}{}
	}
	go func() {
		returned <- runCheckup(ctx, func(ctx context.Context) string { block(ctx, 2500*time.Millisecond); return "timeout" }, func(ctx context.Context) agent.CheckupState {
			block(ctx, 4*time.Second)
			return agent.CheckupState{Result: "timeout"}
		})
	}()
	timeout := time.After(time.Second)
	for range 2 {
		select {
		case <-started:
		case <-timeout:
			t.Fatal("not parallel")
		}
	}
	cancel()
	for range 2 {
		select {
		case <-done:
		case <-timeout:
			t.Fatal("worker still busy")
		}
	}
	select {
	case <-returned:
	case <-timeout:
		t.Fatal("blocked after cancel")
	}
}

func TestCheckupIgnoresLateCancel(t *testing.T) {
	var b Bridge
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	b.jobs.id, b.jobs.cancel = "current", cancel
	for _, id := range []string{"previous", "current"} {
		if _, err := b.checkup(t.Context(), "cancel_checkup", []byte(`{"id":"`+id+`"}`)); err != nil {
			t.Fatal(err)
		}
		if (ctx.Err() != nil) != (id == "current") {
			t.Fatal(id)
		}
	}
}

func TestCheckupBridgeScope(t *testing.T) {
	b, c, h := newTestBridge(t)
	h.untrusted = true
	if _, err := bcall(t, b, "checkup", `{"id":"current"}`); err == nil {
		t.Fatal("invisible window started a checkup")
	}
	h.untrusted = false
	if _, err := bcall(t, b, "open_window", `{"window":"settings","tab":"env","section":"checkup-error"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := bcall(t, b, "open_window", `{"window":"login","tab":"env","section":"checkup-error"}`); err == nil {
		t.Fatal("invalid route allowed")
	}
	if len(c.methods()) != 0 {
		t.Fatal("checkup must not issue Core operations", c.methods())
	}
}

func TestCheckupOfficialPage(t *testing.T) {
	var state agent.CheckupState
	if err := json.Unmarshal([]byte(`{"result":"ok","openaiStatus":{"source":"official","url":"https://example.test/"}}`), &state); err != nil {
		t.Fatal(err)
	}
	out := runCheckup(t.Context(), func(context.Context) string { return "ok" }, func(context.Context) agent.CheckupState { return state })
	if out.OfficialURL != "https://status.openai.com/" {
		t.Fatal("expected built-in official site")
	}
}
