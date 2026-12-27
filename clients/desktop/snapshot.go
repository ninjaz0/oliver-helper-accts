package main

import (
	"encoding/json"
	"os"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

type serverTarget struct {
	ServerURL      string `json:"serverUrl"`
	ServerEditable bool   `json:"serverEditable"`
	ServerSource   string `json:"serverSource"`
}

func loginTarget(s agent.LocalSnapshot) serverTarget {
	cfg := s.Config
	editable := s.BindingStatus == "none" && !s.Enrolled &&
		cfg.DeviceID == "" && cfg.Username == "" && cfg.TenantID == "" && s.Grant.GrantID == "" &&
		!s.HasPendingUpload && s.Lifecycle.PendingReturn == nil && len(s.Lifecycle.Conflicts) == 0 &&
		s.Lifecycle.DesktopPhase == "" && !s.View.Lifecycle.ReadOnly
	source := "configured"
	switch {
	case cfg.ServerURL == "":
		source = "unset"
	case s.Enrolled || s.BindingStatus == "bound":
		source = "bound"
	case !s.ServerConfirmed:
		source = "unconfirmed"
	case cfg.ServerURL == strings.TrimRight(strings.TrimSpace(os.Getenv("OLIVER_ACCTS_SERVER_URL")), "/"):
		source = "environment"
	case cfg.ServerURL == agent.DefaultServerURL:
		source = "default"
	}
	return serverTarget{cfg.ServerURL, editable, source}
}

type desktopSnapshot struct {
	trayReceived time.Time // local receipt of a queued snapshot, before any UI work
	agent.LocalSnapshot
	serverTarget
	HostRevision     uint64 `json:"hostRevision"`
	Stale            bool   `json:"stale"`
	Cached           bool   `json:"cached,omitempty"`
	Busy             bool   `json:"busy"`
	ThemeSessionOnly bool   `json:"themeSessionOnly"`
}

func (b *Bridge) presentSnapshot(s agent.LocalSnapshot, seq uint64) desktopSnapshot {
	b.mu.Lock()
	theme := b.sessionTheme
	b.mu.Unlock()
	if theme != "" {
		s.Config.Theme = theme
	}
	return desktopSnapshot{LocalSnapshot: s, serverTarget: loginTarget(s), HostRevision: seq, ThemeSessionOnly: theme != ""}
}

// Reserve revisions before starting reads and before queueing broadcasts,
// so a late response cannot outrank a push received while it was in flight.
func (b *Bridge) presentResult(result any, seq uint64) any {
	switch r := result.(type) {
	case agent.LocalSnapshot:
		return b.presentSnapshot(r, seq)
	case desktopSnapshot:
		s := b.presentSnapshot(r.LocalSnapshot, seq)
		s.Stale, s.Busy, s.Cached = r.Stale, r.Busy, r.Cached
		return s
	case agent.StopResult:
		return struct {
			agent.StopResult
			Snapshot desktopSnapshot `json:"snapshot"`
		}{r, b.presentSnapshot(r.Snapshot, seq)}
	}
	return result
}

func (b *Bridge) presentEnvelope(result any, seq uint64) (any, error) {
	raw, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	if data, ok := fields["snapshot"]; ok {
		var s agent.LocalSnapshot
		if err = json.Unmarshal(data, &s); err != nil {
			return nil, err
		}
		fields["snapshot"], err = json.Marshal(b.presentSnapshot(s, seq))
	}
	return fields, err
}
