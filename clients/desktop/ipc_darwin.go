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
			refreshGrantDisplay(&s)
			data = pushSnapshot(s, msg.Data)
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
		// A 0.5.0 helper can outlive the upgrade. It still hosts, so keep it.
		if m == "exclusive_login_start" {
			return nil, errors.New("后台仍是旧版本，请重启电脑后再上号")
		}
		if m == "exclusive_secret" || m == "refresh_exclusive" {
			return nil, errors.New("后台仍是旧版本，请重启电脑后再查看")
		}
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

// A compatible background helper can outlive an app upgrade. Replace only
// the expiry notice and row formatting. Preserve unrelated helper notices.
func refreshGrantDisplay(s *agent.LocalSnapshot) {
	if s.Lifecycle.ProtocolVersion != 2 || len(s.CloudGrants) == 0 && s.Grant.GrantID == "" {
		return
	}
	v := agent.BuildSnapshotView(*s, time.Now())
	s.View.SwitcherItems = v.SwitcherItems
	isExpiry := func(n agent.DesktopNotice) bool { return n.ID == "grant_expiring" }
	notices := slices.DeleteFunc(slices.Clone(s.View.Notices), isExpiry)
	if i := slices.IndexFunc(v.Notices, isExpiry); i >= 0 {
		n := v.Notices[i]
		at := slices.IndexFunc(notices, func(other agent.DesktopNotice) bool { return other.Priority > n.Priority })
		if at < 0 {
			at = len(notices)
		}
		notices = slices.Insert(notices, at, n)
	}
	s.View.Notices = notices
}

// A successful hello does not make a later incompatible snapshot safe to
// display or to use as confirmation of a completed stop.
func decodeIPCResult(method string, data json.RawMessage) (any, error) {
	switch method {
	case "retry_crash_report", "get_report_outbox", "delete_queued_report", "get_pending_crashes", "dismiss_crash", "preview_report", "submit_report", "export_diagnostics", "check_update", "apply_update":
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
		if json.Unmarshal(data, &s) != nil || s.Flow == "" || s.Phase == "" {
			return nil, errIncompatible
		}
		return s, nil
	case "stop_hosting_if_match", "retry_pending_return_if_match", "stop_hosting", "retry_pending_return":
		var r agent.StopResult
		if json.Unmarshal(data, &r) != nil || r.Snapshot.SchemaVersion != agent.SnapshotSchemaVersion {
			return nil, errIncompatible
		}
		refreshGrantDisplay(&r.Snapshot)
		return r, nil
	case "request_swap", "restore_personal", "renew_cert":
		var fields map[string]json.RawMessage
		var s agent.LocalSnapshot
		if json.Unmarshal(data, &fields) != nil || json.Unmarshal(fields["snapshot"], &s) != nil || s.SchemaVersion != agent.SnapshotSchemaVersion {
			return nil, errIncompatible
		}
		refreshGrantDisplay(&s)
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
		refreshGrantDisplay(&s)
		return s, nil
	}
}
