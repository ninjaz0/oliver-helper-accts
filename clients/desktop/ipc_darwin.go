package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"slices"
	"strconv"

	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

type wireMessage struct {
	ID, Event, Error string
	OK               bool
	Data             json.RawMessage
}
type ipcClient struct {
	conn    *net.UnixConn
	hello   agent.Hello
	serial  operationGate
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
	if ctx.Err() != nil {
		conn.Close()
		return nil, ctx.Err()
	}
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
	for _, m := range []string{"get_snapshot", "export_diagnostics", "stop_hosting", "set_hosting_intent", "resolve_conflict", "retry_pending_return", "stop_hosting_if_match", "retry_pending_return_if_match"} {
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
		case "background_state", "quit_requested", "update_state":
			continue
		}
		emit(pushEvent{msg.Event, data})
	}
}
func (c *ipcClient) request(ctx context.Context, method string, raw json.RawMessage) (json.RawMessage, error) {
	if err := c.serial.lock(ctx); err != nil {
		return nil, err
	}
	defer c.serial.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.seq++
	id := strconv.Itoa(c.seq)
	deadline := time.Now().Add(3 * time.Second)
	if until, ok := ctx.Deadline(); ok && until.Before(deadline) {
		deadline = until
	}
	_ = c.conn.SetWriteDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { c.conn.Close() })
	defer stop()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if json.NewEncoder(c.conn).Encode(map[string]any{"id": id, "method": method, "params": raw}) != nil {
		c.conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, agent.ErrCoreNotReady
	}
	select {
	case <-ctx.Done():
		c.conn.Close()
		return nil, ctx.Err()
	case <-c.done:
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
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
		if requiresCapability(m) {
			return nil, errUpgradeHelper
		}
		return nil, errIncompatible
	}
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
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
	case "checkup_state":
		var s agent.CheckupState
		if json.Unmarshal(data, &s) != nil || s.Result == "" {
			return nil, errIncompatible
		}
		return s, nil
	case "retry_crash_report", "get_report_outbox", "delete_queued_report", "get_pending_crashes", "dismiss_crash", "preview_report", "submit_report", "export_diagnostics", "prepare_update":
		return data, nil
	case "announcements", "announcement_read", "shop_get", "shop_buy", "shop_payment", "shop_seen", "shop_payment_link", "can_register":
		if !json.Valid(data) || len(data) == 0 || data[0] != '{' {
			return nil, errIncompatible
		}
		return data, nil
	case "exclusive_secret":
		var secret store.ExclusiveSecret
		if json.Unmarshal(data, &secret) != nil || secret.Value == "" {
			return nil, errIncompatible
		}
		return secret, nil
	case "exclusive_login_secret":
		var secret store.ExclusiveSecret
		if json.Unmarshal(data, &secret) != nil {
			return nil, errIncompatible
		}
		return secret, nil
	case "exclusive_login_start", "exclusive_login_status", "exclusive_login_fail", "exclusive_login_cancel":
		var s agent.CardSignin
		if json.Unmarshal(data, &s) != nil || s.Flow == "" && method != "exclusive_login_cancel" || s.Phase == "" { // one may be cancelled before it has a name
			return nil, errIncompatible
		}
		return s, nil
	case "stop_hosting_if_match", "retry_pending_return_if_match", "stop_hosting", "retry_pending_return":
		var r agent.StopResult
		if json.Unmarshal(data, &r) != nil || r.Snapshot.SchemaVersion != agent.SnapshotSchemaVersion {
			return nil, errIncompatible
		}
		return r, nil
	case "request_swap", "restore_personal":
		var fields map[string]json.RawMessage
		var s agent.LocalSnapshot
		if json.Unmarshal(data, &fields) != nil || json.Unmarshal(fields["snapshot"], &s) != nil || s.SchemaVersion != agent.SnapshotSchemaVersion {
			return nil, errIncompatible
		}
		snapshot, err := json.Marshal(s)
		if err != nil {
			return nil, err
		}
		fields["snapshot"] = snapshot
		return fields, nil
	default:
		var s agent.LocalSnapshot
		if json.Unmarshal(data, &s) != nil || s.SchemaVersion != agent.SnapshotSchemaVersion {
			return nil, errIncompatible
		}
		return s, nil
	}
}
