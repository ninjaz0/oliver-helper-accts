package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

type wireMessage struct {
	ID, Event, Error string
	OK               bool
	Data             json.RawMessage
}
type ipcClient struct {
	conn    *net.UnixConn
	hello   agent.Hello
	serial  sync.Mutex
	seq     int
	replies chan wireMessage
	done    chan struct{}
}

var errIncompatible = errors.New("后台版本不兼容，请重新安装 Oliver ACCTS")

func dialIPC(ctx context.Context, path string, parent bool, emit func(pushEvent)) (*ipcClient, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return nil, agent.ErrCoreNotReady
	}
	c := &ipcClient{conn: conn.(*net.UnixConn), replies: make(chan wireMessage, 1), done: make(chan struct{})}
	if err := agent.CheckPeer(c.conn, true); err != nil {
		conn.Close()
		return nil, errIncompatible
	}
	// Ignore all unsolicited data until the peer has negotiated this schema.
	negotiated := make(chan struct{})
	go c.read(negotiated, emit)
	raw, _ := json.Marshal(map[string]any{"protocolVersion": 2, "schemaVersion": agent.SnapshotSchemaVersion, "clientType": "desktop", "clientBuild": appBuildNumber(), "sessionParent": parent})
	data, err := c.request(ctx, "hello", raw)
	h := &c.hello
	if err != nil || json.Unmarshal(data, h) != nil || !compatibleHello(*h) || (h.HostMode != "background" && h.HostMode != "session") || parent && h.HostMode != "session" {
		conn.Close()
		return nil, errIncompatible
	}
	close(negotiated)
	return c, nil
}
func compatibleHello(h agent.Hello) bool {
	if !h.Compatible || h.ProtocolVersion != 2 || h.SchemaVersion != agent.SnapshotSchemaVersion || h.Build == "" {
		return false
	}
	for _, m := range []string{"get_snapshot", "export_diagnostics", "stop_hosting", "set_hosting_intent", "resolve_conflict", "retry_pending_return"} {
		if !slices.Contains(h.SupportedMethods, m) {
			return false
		}
	}
	return true
}
func (c *ipcClient) read(negotiated <-chan struct{}, emit func(pushEvent)) {
	defer close(c.done)
	defer c.conn.Close()
	scan := bufio.NewScanner(c.conn)
	scan.Buffer(nil, 8<<20)
	for scan.Scan() {
		var msg wireMessage
		if json.Unmarshal(scan.Bytes(), &msg) != nil {
			return
		}
		if msg.ID != "" {
			select {
			case c.replies <- msg:
			default:
				return
			}
			continue
		}
		select {
		case <-negotiated:
		default:
			continue
		}
		if emit == nil {
			continue
		}
		var data any = msg.Data
		switch msg.Event {
		case "snapshot":
			var s agent.LocalSnapshot
			if json.Unmarshal(msg.Data, &s) != nil || s.SchemaVersion != agent.SnapshotSchemaVersion {
				return
			}
			data = s
		case "update_progress":
			var p agent.UpdateProgress
			if json.Unmarshal(msg.Data, &p) != nil {
				return
			}
			data = p
		case "background_state", "quit_requested", "update_state":
			continue
		}
		emit(pushEvent{msg.Event, data})
	}
}
func (c *ipcClient) request(ctx context.Context, method string, raw json.RawMessage) (json.RawMessage, error) {
	c.serial.Lock()
	defer c.serial.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.seq++
	id := strconv.Itoa(c.seq)
	_ = c.conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if json.NewEncoder(c.conn).Encode(map[string]any{"id": id, "method": method, "params": raw}) != nil {
		c.conn.Close()
		return nil, agent.ErrCoreNotReady
	}
	select {
	case <-ctx.Done():
		c.conn.Close()
		return nil, ctx.Err()
	case <-c.done:
		return nil, agent.ErrCoreNotReady
	case r := <-c.replies:
		if r.ID != id {
			c.conn.Close()
			return nil, errIncompatible
		}
		if !r.OK {
			return nil, errors.New(r.Error)
		}
		return r.Data, nil
	}
}
func (c *ipcClient) Call(ctx context.Context, m string, raw json.RawMessage) (any, error) {
	if !slices.Contains(c.hello.SupportedMethods, m) {
		return nil, errIncompatible
	}
	timeout := 35 * time.Second
	if m == "apply_update" {
		timeout = 11 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	data, err := c.request(ctx, m, raw)
	if err != nil {
		return nil, err
	}
	return decodeIPCResult(m, data)
}

// A successful hello does not make a later incompatible snapshot safe to
// display or to use as confirmation of a completed stop.
func decodeIPCResult(method string, data json.RawMessage) (any, error) {
	switch method {
	case "get_pending_crashes", "dismiss_crash", "preview_report", "submit_report", "export_diagnostics", "check_update", "apply_update":
		return data, nil
	case "stop_hosting", "retry_pending_return":
		var r agent.StopResult
		if json.Unmarshal(data, &r) != nil || r.Snapshot.SchemaVersion != agent.SnapshotSchemaVersion {
			return nil, errIncompatible
		}
		return r, nil
	case "request_swap", "restore_personal", "renew_cert":
		var wrapped struct{ Snapshot agent.LocalSnapshot }
		if json.Unmarshal(data, &wrapped) != nil || wrapped.Snapshot.SchemaVersion != agent.SnapshotSchemaVersion {
			return nil, errIncompatible
		}
		return data, nil
	default:
		var s agent.LocalSnapshot
		if json.Unmarshal(data, &s) != nil || s.SchemaVersion != agent.SnapshotSchemaVersion {
			return nil, errIncompatible
		}
		return s, nil
	}
}
