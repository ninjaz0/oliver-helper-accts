package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

type embeddedHost struct{ *agent.Core }

func newDesktopCore(dir string, rt runtimeInfo) (desktopCore, error) {
	c, err := agent.NewCore(dir, nil)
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
func systemEndEvent() bool                 { return false } // see systemEnds

// handOver freezes the Core in this process. It keeps the state lock until the
// process ends, which is what the installer waits for. A Core that never started
// has nothing to leave behind, and must not keep its own repair away.
func (h embeddedHost) handOver(ctx context.Context, r agent.UpdateRecord, force bool) error {
	ready := h.Ready()
	r.CoreWorked = ready && h.works() == nil
	if ready {
		if err := prepareHandOver(ctx, h.Core, r, force); err != nil {
			return err
		}
	}
	r.Phase = agent.UpdateReady
	if err := r.Save(h.StateDir()); err != nil {
		h.abandonHandOver()
		return err
	}
	return nil
}

func (h embeddedHost) abandonHandOver() {
	_ = agent.ClearUpdateRecord(h.StateDir())
	_, _ = h.Core.Call(context.Background(), "export_diagnostics", nil) // It notices the missing record.
}

func (h embeddedHost) lockForUpdate(ctx context.Context, on bool) error {
	return lockCore(ctx, h.Core, on)
}

func (h embeddedHost) quitSession(name string) error { return h.QuitSession(name) }
func (h embeddedHost) keepSession(name string)       { _ = h.KeepSession(name) }

func (h embeddedHost) works() error { return readable(h.Snapshot()) }

func (h embeddedHost) Call(ctx context.Context, m string, p json.RawMessage) (any, error) {
	if requiresCapability(m) {
		raw, _ := json.Marshal(map[string]any{"protocolVersion": 2, "schemaVersion": agent.SnapshotSchemaVersion})
		info, err := h.Core.Call(ctx, "hello", raw)
		if err != nil {
			return nil, err
		}
		hello, ok := info.(agent.Hello)
		if !ok || !hello.Compatible || !slices.Contains(hello.SupportedMethods, m) {
			return nil, errUpgradeHelper
		}
	}
	if err := stillWanted(ctx, m, p); err != nil {
		return nil, err
	}
	if cloudChoice(m, p) && h.Snapshot().Lifecycle.Intent == "stopped" {
		if m == "switch_account_if_match" {
			var err error
			if p, err = withHostingIntent(p, "session"); err != nil {
				return nil, err
			}
		} else if _, err := h.Core.Call(ctx, "set_hosting_intent", json.RawMessage(`{"intent":"session"}`)); err != nil {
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
	if err := stillWanted(ctx, m, p); err != nil {
		return nil, err
	}
	res, err := h.Core.Call(ctx, m, p)
	if err != nil {
		return nil, err
	}
	switch v := res.(type) {
	case agent.StopResult:
		return withStopExit(v, "not_applicable"), nil
	case agent.LocalSnapshot:
		if m == "logout" || m == "logout_if_match" || m == "reset_identity" {
			return withSystemExit(v, "not_applicable"), nil
		}
	}
	return res, nil
}
