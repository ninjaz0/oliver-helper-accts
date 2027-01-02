package agentusage

import (
	"context"
	"time"
)

type flushRequest struct {
	ctx  context.Context
	done chan struct{}
}

// Flush runs on the existing single writer. A login change can proceed
// after the deadline even if a transport or disk is unresponsive.
func (r *Runtime) Flush(parent context.Context) {
	if !r.started.Load() {
		return
	}
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	req := flushRequest{ctx, make(chan struct{})}
	select {
	case r.flush <- req:
	case <-ctx.Done():
		return
	case <-r.done:
		return
	}
	select {
	case <-req.done:
	case <-ctx.Done():
	case <-r.done:
	}
}

func (s *session) drain(req flushRequest) {
	defer close(req.done)
	if s.status.LastError == "network" {
		s.retry = time.Time{}
	}
	// Respect server backoff. Stop if the queue isn't moving, including
	// deferred events or missing acknowledgments.
	last := -1
	for req.ctx.Err() == nil && s.ctx.Err() == nil {
		s.nextUpload = time.Time{}
		if err := s.tick(req.ctx); err != nil {
			return
		}
		n := s.status.PendingOutbox
		if n == 0 || last >= 0 && n >= last || s.status.LastError != "" {
			return
		}
		last = n
	}
}

func ownerKey(c HTTPClientSnapshot) string {
	return namespace(c.ServerURL, c.TenantID, "usage-owner")
}
