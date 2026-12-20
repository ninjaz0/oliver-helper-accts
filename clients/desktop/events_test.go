package main

import (
	"reflect"
	"sync"
	"testing"
	"time"
)

func TestEventQueueCoalescesSnapshots(t *testing.T) {
	q := newEventQueue()
	q.push(pushEvent{Event: "snapshot", Data: 1})
	q.push(pushEvent{Event: "update_progress", Data: "a"})
	q.push(pushEvent{Event: "snapshot", Data: 2})
	q.push(pushEvent{Event: "core_error", Data: "b"})
	q.push(pushEvent{Event: "snapshot", Data: 3})
	q.close()
	q.push(pushEvent{Event: "late", Data: "dropped"})

	var got []pushEvent
	q.run(func(ev pushEvent) { got = append(got, ev) })
	want := []pushEvent{
		{Event: "update_progress", Data: "a"},
		{Event: "core_error", Data: "b"},
		{Event: "snapshot", Data: 3},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("delivered %+v, want %+v", got, want)
	}
}

func TestEventQueueDeliversInOrderAndDrainsOnClose(t *testing.T) {
	q := newEventQueue()
	var mu sync.Mutex
	var got []any
	gate := make(chan struct{})
	done := make(chan struct{})
	go func() {
		q.run(func(ev pushEvent) {
			if ev.Data == 0 {
				<-gate // a slow consumer: later events pile up meanwhile
			}
			mu.Lock()
			got = append(got, ev.Data)
			mu.Unlock()
		})
		close(done)
	}()
	q.push(pushEvent{Event: "update_progress", Data: 0})
	time.Sleep(10 * time.Millisecond)
	for i := 1; i <= 50; i++ {
		q.push(pushEvent{Event: "update_progress", Data: i})
	}
	q.close()
	close(gate)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("run did not return after close")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 51 {
		t.Fatalf("delivered %d events, want 51", len(got))
	}
	for i, v := range got {
		if v != i {
			t.Fatalf("event %d = %v (out of order)", i, v)
		}
	}
}

func TestEventQueueRunReturnsWhenClosedIdle(t *testing.T) {
	q := newEventQueue()
	done := make(chan struct{})
	go func() { q.run(func(pushEvent) {}); close(done) }()
	time.Sleep(5 * time.Millisecond)
	q.close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("idle run did not return after close")
	}
}
