//go:build unix

package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"sync"
	"time"
)

type ipcRequest struct {
	ID     string          `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type ipcResponse struct {
	ID    string `json:"id"`
	OK    bool   `json:"ok"`
	Data  any    `json:"data,omitempty"`
	Error string `json:"error,omitempty"`
}

type ipcPush struct {
	Event string `json:"event"`
	Data  any    `json:"data"`
}

type ipcPeer struct {
	conn   *net.UnixConn
	mu     sync.Mutex
	enc    *json.Encoder
	pushes chan any
	done   chan struct{}
}

func (p *ipcPeer) writeJSON(v any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	_ = p.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return p.enc.Encode(v)
}

// unixSocket is a bound 0600 listener whose path is removed exactly once.
type unixSocket struct {
	ln   *net.UnixListener
	path string
	once sync.Once
}

func (u *unixSocket) close() {
	u.once.Do(func() {
		_ = u.ln.Close()
		_ = os.Remove(u.path)
	})
}

// bindUnixSocket removes a stale socket file and binds a fresh 0600 socket.
// The caller MUST hold the stateDir lock, which is what makes any leftover
// socket file provably stale.
func bindUnixSocket(socketPath string) (*unixSocket, error) {
	if err := prepareSocketPath(socketPath); err != nil {
		return nil, err
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: socketPath, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("监听本地 IPC 失败: %w", err)
	}
	if err := os.Chmod(socketPath, 0600); err != nil {
		ln.Close()
		_ = os.Remove(socketPath)
		return nil, err
	}
	return &unixSocket{ln: ln, path: socketPath}, nil
}

func prepareSocketPath(socketPath string) error {
	info, err := os.Lstat(socketPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%s 已存在且不是 Unix Socket", socketPath)
	}
	// StateDir lock is already held, so any leftover socket file is stale.
	return os.Remove(socketPath)
}

// Serve acquires the stateDir lock, binds the 0600 UDS, auto-connects if logged in,
// and serves until ctx cancels. It is Core.Run plus the Unix socket transport; the
// socket is bound only while the lock is held and removed before it is released.
func (s *LocalIPCServer) Serve(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var sock *unixSocket
	readyCh := make(chan struct{})
	runDone := make(chan error, 1)
	go func() {
		runDone <- s.Core.run(ctx, func() error {
			u, err := bindUnixSocket(s.socketPath)
			if err != nil {
				return err
			}
			sock = u
			s.Core.addStopHook(u.close)
			close(readyCh)
			return nil
		})
	}()

	select {
	case err := <-runDone:
		return err
	case <-readyCh:
	}
	// Like the pre-split server, start accepting only once the daemon is started and
	// Core admits calls; early peers simply wait in the listen backlog.
	_ = s.Core.WaitReady(ctx)
	serveUnixListener(ctx, s.Core, sock)
	cancel()
	return <-runDone
}

// ServeUnix exposes c over a 0600 same-UID Unix Domain Socket until ctx cancels or
// c stops. It waits for c.Run to hold the stateDir lock before touching socketPath,
// so start Run first. Each request is answered via c.Call; every event c emits is
// forwarded to all peers.
func ServeUnix(ctx context.Context, c *Core, socketPath string) error {
	if err := c.WaitReady(ctx); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	release, err := c.enter()
	if err != nil {
		return err
	}
	sock, err := bindUnixSocket(socketPath)
	if err == nil {
		removeHook := c.addStopHook(sock.close)
		defer removeHook()
		defer sock.close()
	}
	release()
	if err != nil {
		return err
	}
	serveUnixListener(ctx, c, sock)
	return nil
}

// serveUnixListener accepts same-UID peers on sock until ctx cancels or sock closes.
func serveUnixListener(ctx context.Context, c *Core, sock *unixSocket) {
	var peersMu sync.Mutex
	peers := make(map[*ipcPeer]struct{})
	closed := false
	snapshotPeers := func() []*ipcPeer {
		peersMu.Lock()
		defer peersMu.Unlock()
		out := make([]*ipcPeer, 0, len(peers))
		for p := range peers {
			out = append(out, p)
		}
		return out
	}
	closeAllPeers := func() {
		peersMu.Lock()
		closed = true
		peersMu.Unlock()
		for _, p := range snapshotPeers() {
			_ = p.conn.Close()
		}
	}
	// Feed the per-peer FIFO directly so a response cannot overtake
	// the snapshot emitted by that same operation.
	c.subMu.Lock()
	c.subSeq++
	id := c.subSeq
	c.sinks[id] = func(event string, data any) {
		for _, p := range snapshotPeers() {
			select {
			case p.pushes <- ipcPush{Event: event, Data: data}:
			default:
				p.conn.Close()
			}
		}
	}
	c.subMu.Unlock()
	defer func() { c.subMu.Lock(); delete(c.sinks, id); c.subMu.Unlock() }()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		select {
		case <-ctx.Done():
		case <-stop:
		}
		sock.close()
		closeAllPeers()
	})

	for {
		conn, err := sock.ln.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				break
			}
			select {
			case <-ctx.Done():
			case <-time.After(50 * time.Millisecond):
			}
			continue
		}
		if err := CheckPeer(conn, false); err != nil {
			log.Printf("rejected local IPC peer: %v", err)
			conn.Close()
			continue
		}
		peer := &ipcPeer{conn: conn, enc: json.NewEncoder(conn), pushes: make(chan any, 32), done: make(chan struct{})}
		peersMu.Lock()
		if closed {
			peersMu.Unlock()
			conn.Close()
			continue
		}
		peers[peer] = struct{}{}
		peersMu.Unlock()
		wg.Go(func() {
			for {
				select {
				case <-peer.done:
					return
				case push := <-peer.pushes:
					if peer.writeJSON(push) != nil {
						peer.conn.Close()
						return
					}
				}
			}
		})
		wg.Go(func() {
			defer close(peer.done)
			defer func() {
				peersMu.Lock()
				delete(peers, peer)
				peersMu.Unlock()
				conn.Close()
			}()
			servePeer(ctx, c, peer)
		})
	}

	close(stop)
	wg.Wait()
}

func servePeer(ctx context.Context, c *Core, peer *ipcPeer) {
	if snap, err := c.Call(ctx, "get_snapshot", nil); err == nil {
		_ = peer.writeJSON(ipcPush{Event: "snapshot", Data: snap})
	}

	viewer := false
	defer func() {
		if viewer {
			c.viewers.Add(-1)
		}
	}()
	compatible := false
	parent := false
	defer func() {
		if parent {
			c.lostParent()
			c.parent.Store(false)
			c.mu.Lock()
			c.cancelRun()
			c.mu.Unlock()
		}
	}()
	scanner := bufio.NewScanner(peer.conn)
	scanner.Buffer(make([]byte, 0, 64*1024), 2<<20)
	for scanner.Scan() {
		if ctx.Err() != nil {
			return
		}
		var req ipcRequest
		if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
			_ = peer.writeJSON(ipcResponse{OK: false, Error: "请求格式无效"})
			continue
		}
		if req.Method == "hello" {
			var p helloParams
			compatible = json.Unmarshal(req.Params, &p) == nil && compatibleVersions(p.ProtocolVersion, p.SchemaVersion)
			// A renegotiated connection must not suppress intervention
			// notifications after downgrading to diagnostics only.
			isViewer := compatible && !p.SessionParent
			if viewer != isViewer {
				viewer = isViewer
				if viewer {
					c.viewers.Add(1)
				} else {
					c.viewers.Add(-1)
				}
			}
			if compatible && p.SessionParent && c.HostMode == "session" && !parent {
				if !c.parent.CompareAndSwap(false, true) {
					_ = peer.writeJSON(ipcResponse{ID: req.ID, Error: "已有本次运行的父连接"})
					return
				}
				parent = true // A new session needs a fresh explicit account choice.
				// Except after an update, which must not end the last one.
				go c.continueResumed()
			}
		} else if parent && req.Method == LeaveSession {
			c.leaveSession() // never behind an operation that is under way
			_ = peer.writeJSON(ipcResponse{ID: req.ID, OK: true})
			continue
		} else if parent && (req.Method == QuitSession || req.Method == KeepSession) {
			var p struct{ Name string }
			_ = json.Unmarshal(req.Params, &p)
			var err error // like above
			if req.Method == QuitSession {
				err = c.QuitSession(p.Name, req.Params)
			} else {
				err = c.KeepSession(p.Name)
			}
			resp := ipcResponse{ID: req.ID, OK: err == nil}
			if err != nil {
				resp.Error = UserErrorText(err.Error())
			}
			_ = peer.writeJSON(resp)
			continue
		} else if !compatible && IsAllowedCoreMethod(req.Method) && req.Method != "get_snapshot" && req.Method != "export_diagnostics" && !(req.Method == "prepare_shutdown" && c.HostMode == "background") {
			if peer.writeJSON(ipcResponse{ID: req.ID, Error: "请先协商兼容的本地协议"}) != nil {
				return
			}
			continue
		}
		// Checkups use a dedicated one-shot connection. Stop the outbound
		// request when the window cancels it by closing this socket.
		if req.Method == "checkup_state" {
			run, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			go func() { scanner.Scan(); cancel() }()
			data, err := c.Call(run, req.Method, req.Params)
			if peer.writeJSON(ipcResponse{ID: req.ID, OK: err == nil, Data: data}) == nil {
				// Let the caller consume its reply before EOF.
				<-run.Done()
			}
			return
		}
		// Call sanitizes every error before it crosses the transport boundary.
		data, err := c.Call(ctx, req.Method, req.Params)
		resp := ipcResponse{ID: req.ID, OK: err == nil, Data: data}
		if err != nil {
			resp.Error = err.Error()
		}
		select {
		case peer.pushes <- resp:
		default:
			return
		}
	}
}

// CheckPeer verifies the account and (for signed releases) the peer's code identity.
func CheckPeer(conn *net.UnixConn, server bool) error {
	if err := verifyPeerUID(conn); err != nil {
		return err
	}
	return verifyPeerSignature(conn, server)
}
