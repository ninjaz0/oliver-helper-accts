package server

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestFlowManagerAtomicPKCEClaimAndDeviceCancelRace(t *testing.T) {
	fm := newFlowManager(time.Now)
	defer fm.CancelAll()
	now := time.Now()
	fm.byID["pkce_1"] = &loginFlow{method: linkMethod, status: "pending",
		id:      "pkce_1",
		state:   "state-xyz",
		expires: now.Add(10 * time.Minute),
	}

	// 16 concurrent claims: exactly 1 must succeed.
	var winners atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fm.mu.Lock()
			defer fm.mu.Unlock()
			if _, ok := fm.claimLocked(fm.byID["pkce_1"], "state-xyz"); ok {
				winners.Add(1)
			}
		}()
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("expected exactly 1 PKCE claim winner, got %d", winners.Load())
	}

	// Concurrent device cancel vs claim: mutually exclusive!
	for trial := 0; trial < 50; trial++ {
		id := "flow_race"
		fm.mu.Lock()
		f := &loginFlow{id: id, method: deviceMethod, status: "pending", expires: now.Add(time.Minute)}
		fm.byID[id] = f
		fm.mu.Unlock()

		var claimed, cancelled atomic.Bool
		var rwg sync.WaitGroup
		rwg.Add(2)
		go func() {
			defer rwg.Done()
			fm.mu.Lock()
			defer fm.mu.Unlock()
			if _, ok := fm.claimLocked(f, ""); ok {
				claimed.Store(true)
			}
		}()
		go func() {
			defer rwg.Done()
			fm.mu.Lock()
			defer fm.mu.Unlock()
			if fm.cancelLocked(f) {
				cancelled.Store(true)
			}
		}()
		rwg.Wait()
		if f.timer != nil {
			f.timer.Stop()
		}
		if claimed.Load() == cancelled.Load() {
			t.Fatalf("trial %d: expected mutually exclusive claim vs cancel, got claimed=%v cancelled=%v", trial, claimed.Load(), cancelled.Load())
		}
	}
}
