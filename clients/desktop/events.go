package main

import "sync"

// pushEvent is the payload of the "core:push" Wails event: { event, data }.
type pushEvent struct {
	Event string `json:"event"`
	Data  any    `json:"data"`
}

// eventQueue decouples Core subscribers (which must not block) from Wails event
// delivery. Order is preserved, except that a newer "snapshot" replaces any
// snapshot still waiting, so a slow WebView never falls behind on stale state.
type eventQueue struct {
	mu              sync.Mutex
	cond            *sync.Cond
	items           []pushEvent
	closed          bool
	prepareSnapshot func(any) any
}

func newEventQueue() *eventQueue {
	q := &eventQueue{}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *eventQueue) push(ev pushEvent) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	if ev.Event == "snapshot" {
		if q.prepareSnapshot != nil {
			ev.Data = q.prepareSnapshot(ev.Data)
		}
		for i, it := range q.items {
			if it.Event == "snapshot" {
				q.items = append(q.items[:i], q.items[i+1:]...)
				break
			}
		}
	}
	q.items = append(q.items, ev)
	q.cond.Signal()
}

// run delivers events to fn in order until close; it returns once drained.
func (q *eventQueue) run(fn func(pushEvent)) {
	for {
		q.mu.Lock()
		for len(q.items) == 0 && !q.closed {
			q.cond.Wait()
		}
		if len(q.items) == 0 && q.closed {
			q.mu.Unlock()
			return
		}
		ev := q.items[0]
		q.items[0] = pushEvent{}
		q.items = q.items[1:]
		q.mu.Unlock()
		fn(ev)
	}
}

func (q *eventQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.cond.Broadcast()
	q.mu.Unlock()
}
