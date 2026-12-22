package main

import (
	"context"
	"io"
	"os/exec"
	"time"
)

// egressHelperRetry is the wait after a helper that ended by itself.
const egressHelperRetry = time.Minute

// egressHelper runs "accts-agent observe-egress" for a shell without a Core of
// its own, see docs/egress-ip. The zero value is ready for use, by one
// goroutine at a time.
type egressHelper struct {
	hold  io.Closer     // the helper lives until this closes, at the latest when this process ends
	done  chan struct{} // nil = not running
	tail  *helperTail
	retry time.Time
}

// follow starts or stops the helper. It does not wait for either, so it has to
// be called regularly.
func (e *egressHelper) follow(want bool, helper, dir string, now time.Time) {
	if e.done != nil {
		select {
		case <-e.done:
			e.done = nil
			if !e.tail.expected.Load() {
				e.retry = now.Add(egressHelperRetry)
			}
		default:
			if !want && !e.tail.expected.Swap(true) {
				_ = e.hold.Close()
			}
			return
		}
	}
	if !want || now.Before(e.retry) {
		return
	}
	tail, done := &helperTail{}, make(chan struct{})
	cmd := exec.Command(helper, "observe-egress", "-state-dir", dir)
	cmd.Stderr = tail
	hold, err := cmd.StdinPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		e.retry = now.Add(egressHelperRetry)
		return
	}
	e.hold, e.done, e.tail = hold, done, tail
	go func() {
		defer close(done)
		if err := cmd.Wait(); err != nil && cmd.ProcessState != nil {
			tail.exited(dir, cmd.ProcessState.Pid(), cmd.ProcessState.ExitCode())
		}
	}()
}

// wait gives a helper that was told to stop the time to say goodbye.
func (e *egressHelper) wait(ctx context.Context) {
	if e.done == nil {
		return
	}
	select {
	case <-e.done:
	case <-ctx.Done():
	}
}
