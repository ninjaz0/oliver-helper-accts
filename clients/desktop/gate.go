package main

import (
	"context"
	"sync"
)

// operationGate serializes calls without leaving a cancelled writer queued.
type operationGate struct {
	once  sync.Once
	token chan struct{}
}

func (g *operationGate) init() { g.once.Do(func() { g.token = make(chan struct{}, 1) }) }
func (g *operationGate) TryLock() bool {
	g.init()
	select {
	case g.token <- struct{}{}:
		return true
	default:
		return false
	}
}
func (g *operationGate) lock(ctx context.Context) error {
	g.init()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case g.token <- struct{}{}:
		if err := ctx.Err(); err != nil {
			g.Unlock()
			return err
		}
		return nil
	}
}
func (g *operationGate) Lock()   { _ = g.lock(context.Background()) }
func (g *operationGate) Unlock() { <-g.token }
