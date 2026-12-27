package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"slices"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

// Never start a session or hold the host operation gate over the network.
func (h *macHost) checkupState(ctx context.Context, raw json.RawMessage) (any, error) {
	unknown := agent.CheckupState{Result: "unknown"}
	if !h.op.lockSoon(ctx, snapshotPatience) {
		return unknown, nil
	}
	client, closed := h.client, h.closed
	enabled := client == nil && !closed && h.service.status() == "enabled"
	h.op.Unlock()
	if closed || ctx.Err() != nil {
		return unknown, nil
	}
	if client != nil {
		if !slices.Contains(client.hello.SupportedMethods, "checkup_state") {
			return unknown, nil
		}
		return h.callDirectly(ctx, "checkup_state", raw)
	}
	if h.Snapshot().View.Lifecycle.ReadOnly {
		return unknown, nil
	}
	if _, err := os.Lstat(agent.DefaultSocketPath(h.dir)); err == nil {
		return h.callDirectly(ctx, "checkup_state", raw)
	} else if enabled || !os.IsNotExist(err) {
		return unknown, nil
	}
	cmd := exec.CommandContext(ctx, h.helper, "inspect-cloud", "-checkup", "-state-dir", h.dir)
	cmd.Stdin = bytes.NewReader(raw)
	data, err := cmd.Output()
	if err != nil {
		return unknown, nil
	}
	return decodeIPCResult("checkup_state", data)
}
