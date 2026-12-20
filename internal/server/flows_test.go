package server

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestFlowManagerAtomicPKCEClaimAndDeviceCancelRace(t *testing.T) {
	fm := newFlowManager()
	now := time.Now()
	fm.pkces["pkce_1"] = &pkceFlow{
		ID:        "pkce_1",
		State:     "state-xyz",
		ExpiresAt: now.Add(10 * time.Minute),
	}

	// 16 concurrent claims: exactly 1 must succeed.
	var winners atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if pf, ok := fm.claimPKCEFlow("pkce_1", now); ok && pf.ID == "pkce_1" {
				winners.Add(1)
			}
		}()
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("expected exactly 1 PKCE claim winner, got %d", winners.Load())
	}

	// Concurrent device cancel vs claimDeviceFlowForCompletion: mutually exclusive!
	for trial := 0; trial < 50; trial++ {
		id := "flow_race"
		fm.mu.Lock()
		fm.devices[id] = &deviceFlow{ID: id, Status: "pending", ExpiresAt: now.Add(time.Minute)}
		fm.mu.Unlock()

		var claimed, cancelled atomic.Bool
		var rwg sync.WaitGroup
		rwg.Add(2)
		go func() {
			defer rwg.Done()
			if _, _, _, _, _, ok := fm.claimDeviceFlowForCompletion(id); ok {
				claimed.Store(true)
			}
		}()
		go func() {
			defer rwg.Done()
			if fm.cancelDeviceFlow(id) {
				cancelled.Store(true)
			}
		}()
		rwg.Wait()
		if claimed.Load() == cancelled.Load() {
			t.Fatalf("trial %d: expected mutually exclusive claim vs cancel, got claimed=%v cancelled=%v", trial, claimed.Load(), cancelled.Load())
		}
	}
}
