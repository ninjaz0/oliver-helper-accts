package main

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

// One checkup per settings window. A late cancel from a hidden window must
// never stop its successor. Nothing here owns the host operation/quit gate.
type checkupJobs struct {
	mu     sync.Mutex
	id     string
	cancel context.CancelFunc
}
type checkupResult struct {
	// Set by the shell, never read from an incident or the server.
	OfficialURL string             `json:"officialURL,omitempty"`
	Site        string             `json:"site"`
	Cloud       agent.CheckupState `json:"cloud"`
}

func (b *Bridge) checkup(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	var p struct {
		ID        string
		DeviceID  string
		BindingID string
		TenantID  string
		ServerURL string
	}
	if decodeParams(raw, &p) != nil || p.ID == "" || len(p.ID) > 80 {
		return nil, errors.New("体检编号无效")
	}
	j := &b.jobs
	j.mu.Lock()
	if method == "cancel_checkup" {
		if j.cancel != nil && j.id == p.ID {
			j.cancel()
		}
		j.mu.Unlock()
		return nil, nil
	}
	if j.cancel != nil {
		j.cancel()
	}
	ctx, cancel := context.WithTimeout(ctx, 4500*time.Millisecond)
	j.id, j.cancel = p.ID, cancel
	j.mu.Unlock()
	defer cancel()
	return runCheckup(ctx, agent.CheckupSite, func(ctx context.Context) agent.CheckupState {
		if p.DeviceID == "" {
			return agent.CheckupState{Result: "skipped"}
		}
		return agent.InspectCheckup(ctx, b.fallback.Dir, agent.UIConfig{DeviceID: p.DeviceID, TenantID: p.TenantID, BindingID: p.BindingID, ServerURL: p.ServerURL})
	}), nil
}

func runCheckup(ctx context.Context, site func(context.Context) string, cloud func(context.Context) agent.CheckupState) checkupResult {
	sctx, stopSite := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer stopSite()
	cctx, stopCloud := context.WithTimeout(ctx, 4*time.Second)
	defer stopCloud()
	sites := make(chan string, 1)
	clouds := make(chan agent.CheckupState, 1)
	go func() { sites <- site(sctx) }()
	go func() { clouds <- cloud(cctx) }()
	out := checkupResult{Site: "timeout", Cloud: agent.CheckupState{Result: "timeout"}}
	select {
	case out.Site = <-sites:
	case <-sctx.Done():
	}
	select {
	case out.Cloud = <-clouds:
		if out.Cloud.Incident != nil {
			out.OfficialURL = "https://status.openai.com/"
		}
	case <-cctx.Done():
	}
	return out
}
