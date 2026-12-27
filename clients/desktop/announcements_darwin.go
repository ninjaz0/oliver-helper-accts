package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

// An idle Mac has no IPC server. Use the same short-lived helper as
// inspect-cloud. Never activate hosting or hold the operation gate over HTTP.
func (h *macHost) announcements(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	if err := h.op.lock(ctx); err != nil {
		return nil, err
	}
	s, connected, closed := h.Snapshot(), h.client != nil, h.closed
	h.op.Unlock()
	if closed {
		return nil, agent.ErrCoreNotReady
	}
	if connected {
		return h.callDirectly(ctx, method, raw)
	}
	var p agent.AnnouncementQuery
	changed := errors.New("公告已变化，请重新查看")
	if json.Unmarshal(raw, &p) != nil {
		return nil, changed
	}
	p.ServerURL, p.Read = s.Config.ServerURL, method == "announcement_read"
	matches := func(s agent.LocalSnapshot) bool {
		return s.Enrolled && !s.View.Lifecycle.ReadOnly && p.DeviceID != "" && p.DeviceID == s.Config.DeviceID && p.ServerURL == s.Config.ServerURL &&
			s.Bulletins != nil && s.Bulletins.HasAnnouncements && p.Version != "" && s.Bulletins.Version == p.Version && s.Bulletins.Until > time.Now().UnixMilli()
	}
	if !matches(s) {
		return nil, changed
	}
	data, _ := json.Marshal(p)
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, h.helper, "inspect-announcements", "-state-dir", h.dir)
	cmd.Stdin = bytes.NewReader(data)
	result, err := cmd.Output()
	var reply struct {
		OK bool `json:"ok"`
	}
	if err != nil || json.Unmarshal(result, &reply) != nil || p.Read && !reply.OK {
		return nil, errors.New("公告同步失败，请稍后重试")
	}
	if err := h.op.lock(ctx); err != nil {
		return nil, err
	}
	defer h.op.Unlock()
	s = h.Snapshot()
	if h.closed || h.client != nil || !matches(s) {
		return nil, changed
	}
	if p.Read {
		h.inspectSeq++ // an older inspect-cloud must not put back a read notice
		s.Bulletins = s.Bulletins.AfterRead(p)
		h.publish(pushEvent{"snapshot", s})
	}
	return json.RawMessage(result), nil
}
