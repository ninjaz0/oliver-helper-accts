package main

import (
	"net"
	"net/http"
	"sync"
	"time"
)

// unusedPatience is how long a new connection may still ask for something after
// the server has begun to end. It is told to come back later by then.
const unusedPatience = 200 * time.Millisecond

// unusedConns knows the connections on which nobody has asked for anything. The
// proxy opens some in advance, and http.Server.Shutdown waits for five seconds
// whether a request arrives on them after all.
type unusedConns struct {
	mu  sync.Mutex
	all map[net.Conn]struct{}
}

// watch is for http.Server.ConnState. A connection stays new until its first
// request has been read.
func (u *unusedConns) watch(c net.Conn, state http.ConnState) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if state != http.StateNew {
		delete(u.all, c)
		return
	}
	if u.all == nil {
		u.all = map[net.Conn]struct{}{}
	}
	u.all[c] = struct{}{}
}

func (u *unusedConns) close() {
	u.mu.Lock()
	defer u.mu.Unlock()
	for c := range u.all {
		_ = c.Close()
	}
}
