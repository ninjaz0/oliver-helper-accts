package scheduler

import (
	"context"
	"testing"
)

func TestExclusiveWorkersLimitAndCancellation(t *testing.T) {
	c := &Coordinator{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan string, 6)
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.exclusiveWorkers(ctx, []string{"a", "b", "c", "d", "e", "f"}, func(id string) { started <- id; <-ctx.Done() })
	}()
	for range exclusiveConcurrency {
		<-started
	}
	if got := c.ExclusiveQueued(); got != 2 {
		t.Fatal(got)
	}
	cancel()
	<-done
	if len(started) != 0 || c.ExclusiveQueued() != 0 {
		t.Fatal("continued after cancellation")
	}
}
