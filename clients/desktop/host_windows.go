package main

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

type embeddedHost struct{ *agent.Core }

func newDesktopCore(dir string, rt runtimeInfo) (desktopCore, error) {
	c, err := agent.NewCore(dir, "", nil)
	if err != nil {
		return nil, err
	}
	return embeddedHost{c}, nil
}
func (h embeddedHost) background() backgroundState {
	return backgroundState{Kind: "embedded", SystemStatus: "unsupported", Connected: h.Ready(), StatusText: "退出将暂停托管。"}
}
func (h embeddedHost) setBackground(context.Context, bool) (backgroundState, error) {
	return h.background(), errUnsupported
}
func (embeddedHost) openLoginItems() error { return errUnsupported }
func userQuitEvent() bool                  { return false }

func (h embeddedHost) Call(ctx context.Context, m string, p json.RawMessage) (any, error) {
	if cloudChoice(m, p) && h.Snapshot().Lifecycle.Intent == "stopped" {
		if _, err := h.Core.Call(ctx, "set_hosting_intent", json.RawMessage(`{"intent":"session"}`)); err != nil {
			return nil, err
		}
	}
	if m == "logout" || m == "reset_identity" {
		result, err := h.Core.Call(ctx, "stop_hosting", nil)
		if err != nil {
			return nil, err
		}
		if r := result.(agent.StopResult); !r.LocalCleaned || r.PendingReturn != nil {
			return nil, errors.New("请先完成归还或处理本机冲突")
		}
	}
	return h.Core.Call(ctx, m, p)
}
