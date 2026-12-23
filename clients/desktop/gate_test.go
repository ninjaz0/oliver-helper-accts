package main

import (
	"testing"
	"time"
)

func TestLockSoon(t *testing.T) {
	var g operationGate
	g.Lock()
	time.AfterFunc(50*time.Millisecond, g.Unlock)
	// A request that is about to end does not make the core look busy.
	if !g.lockSoon(t.Context(), 5*time.Second) {
		t.Fatal("gave up")
	}
	begin := time.Now()
	if g.lockSoon(t.Context(), 50*time.Millisecond) || time.Since(begin) > 2*time.Second {
		t.Fatal("did not give up", time.Since(begin))
	}
	g.Unlock()
	if !g.TryLock() {
		t.Fatal("a lock was left behind")
	}
}
