package agent

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agentusage"
)

// Called before admitting calls or starting the daemon, once per Run.
// A stalled worker from an earlier run owns only its old Runtime.
func (c *Core) initUsageLocked() {
	c.usageRunID = rand.Text()
	c.usage = agentusage.New(agentusage.Config{
		StateDir: c.stateDir, CollectorVersion: firstStr(AppVersion, Build, "dev"),
		Probe: usageOwnershipProbe, HTTPProvider: c.usageHTTPProvider,
		Now: c.Now, NowMono: c.NowMono, Steady: c.Steady, HasStaleProcess: usageStaleProcess,
	})
	c.syncUsageOptionsLocked()
	c.freezeUsage()
}

func (c *Core) syncUsageOptionsLocked() {
	if c.usage != nil {
		c.usage.SetLocalOptions(agentusage.LocalOptions{
			LegacyEstimation: c.cfg.UsageLegacyEstimation, DedicatedHomes: c.cfg.UsageDedicatedHomes,
		})
	}
}

// Only canonical, configured paths can opt in. In particular, an empty list
// must never invoke DiscoverCodexHomes' default-home fallback.
func dedicatedSubset(paths, homes []string) []string {
	var out []string
	for _, h := range paths {
		if slices.Contains(homes, h) && !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	return out
}

// All evidence writers run on the lifecycle side under lifeMu. The worker
// receives a copy and never needs the lock or a reference to the daemon.
func (c *Core) freezeUsage() {
	if c.usage == nil {
		return
	}
	c.usageEvidence = agentusage.Evidence{RunID: c.usageRunID, Revision: c.usageRev.Add(1), Epoch: c.life.Epoch}
	c.usage.PublishEnd(c.usageEvidence)
}

// Suspend only a verified refresh of the installed grant. An unrelated
// freeze always advances Revision and breaks continuity.
func (c *Core) pauseUsage(grant string) {
	e := &c.usageEvidence
	if c.usage == nil || !e.Active || e.GrantID != grant || e.Epoch != c.life.Epoch {
		c.freezeUsage()
		return
	}
	for _, path := range e.Homes {
		if !usageOwnershipProbe(path, *e).Owned {
			c.freezeUsage()
			return
		}
	}
	e.Active = false
	e.OpInProgress = true
	c.usage.PublishEvidence(*e)
}

func (s *v2Stream) activateUsage(st LocalState) {
	c, v := s.core, s.verified
	if c.usage == nil {
		return
	}
	now := c.clock()
	if st.OfflineWiped || st.Returning || st.ReturnWiped || st.GrantID != v.GrantID || st.AccountID != v.AccountID || st.Mode != v.Mode ||
		!c.permitted() || c.confirm == nil || !now.wall.Before(c.confirm.deadlineWall) || !now.mono.Before(c.confirm.deadlineMono) {
		c.freezeUsage()
		return
	}
	c.usageEvidence = agentusage.Evidence{
		RunID: c.usageRunID, Revision: c.usageRev.Add(1), Epoch: s.epoch, DeviceSeq: v.DeviceSeq,
		ServerURL: s.cfg.ServerURL, TenantID: v.TenantID, DeviceID: v.DeviceID,
		GrantID: st.GrantID, AccountID: st.AccountID, ChatGPTAccountID: st.ChatGPTAccountID,
		ChatGPTUserID: st.ChatGPTUserID, Mode: st.Mode, Active: true, StartedAt: c.Now().Round(0),
		DeadlineWall: c.usageDeadline(), DeadlineMono: c.confirm.deadlineMono, DeadlineSteady: c.confirm.deadlineWall,
		Homes: slices.Clone(s.d.Writer.TargetHomes(st.Mode)),
	}
	c.usage.PublishEvidence(c.usageEvidence)
}

// usageDeadline is the end of the confirmation on the clock of the computer. The
// collector compares it with the times that Codex has written.
func (c *Core) usageDeadline() time.Time {
	return c.Now().Round(0).Add(c.confirm.deadlineWall.Sub(c.clock().wall))
}

func (s *v2Stream) extendUsage() {
	c, v := s.core, s.verified
	e := &c.usageEvidence
	if !e.Active || e.Epoch != s.epoch || e.DeviceSeq != v.DeviceSeq || e.GrantID != v.GrantID ||
		e.AccountID != v.AccountID || e.Mode != v.Mode || e.DeviceID != v.DeviceID || e.TenantID != v.TenantID {
		return
	}
	// A heartbeat cannot activate a grant or bridge an intervening freeze.
	e.DeadlineWall, e.DeadlineMono = c.usageDeadline(), c.confirm.deadlineMono
	e.DeadlineSteady = c.confirm.deadlineWall
	c.usage.PublishEvidence(*e)
}

func usageOwnershipProbe(home string, ev agentusage.Evidence) agentusage.ProbeResult {
	return probeWithMarker(home, ev, ReadMarker)
}

func probeWithMarker(home string, ev agentusage.Evidence, readMarker func(string) (*ManagedMarker, error)) agentusage.ProbeResult {
	m1, err1 := readMarker(home)
	raw, err := readOptionalFile(filepath.Join(home, "auth.json"))
	m2, err2 := readMarker(home)
	if err != nil || raw == nil {
		return agentusage.ProbeResult{}
	}
	absent := errors.Is(err1, os.ErrNotExist) && errors.Is(err2, os.ErrNotExist)
	if !absent {
		if err1 != nil || err2 != nil || m1 == nil || m2 == nil || *m1 != *m2 {
			return agentusage.ProbeResult{}
		}
		// Codex may rotate both lease tokens before the marker is updated.
		rotatedLease := m1.ManagedBy == managedBy && m1.Version >= 0 && m1.Version <= 1 &&
			m1.Mode == "lease" && m1.Phase == phaseManaged && m1.GrantID != "" && m1.AccountID != ""
		if m1.ownsAuth(raw) || (rotatedLease && m1.matchesLease(raw)) {
			if m1.Phase == phaseManaged && m1.GrantID == ev.GrantID && m1.AccountID == ev.AccountID &&
				m1.Mode == ev.Mode && m1.ChatGPTAccountID == ev.ChatGPTAccountID && m1.ChatGPTUserID == ev.ChatGPTUserID {
				return agentusage.ProbeResult{Owned: true, GrantID: m1.GrantID, AccountID: m1.AccountID,
					ChatGPTAccountID: m1.ChatGPTAccountID, ChatGPTUserID: m1.ChatGPTUserID, Mode: m1.Mode}
			}
			return agentusage.ProbeResult{}
		}
	}
	_, ui, account, ok := personalIdentity(raw)
	if !ok || (account == "" && ui.ChatGPTUserID == "") ||
		(account == ev.ChatGPTAccountID && ui.ChatGPTUserID == ev.ChatGPTUserID) ||
		(!absent && account == m1.ChatGPTAccountID && ui.ChatGPTUserID == m1.ChatGPTUserID) {
		return agentusage.ProbeResult{}
	}
	return agentusage.ProbeResult{NonManagedIdentity: true}
}

func (c *Core) flushUsage(ctx context.Context) {
	if c.usage != nil {
		c.usage.Flush(ctx)
	}
}

func (c *Core) usageHTTPProvider() agentusage.HTTPClientSnapshot {
	var empty agentusage.HTTPClientSnapshot
	c.mu.Lock()
	if !c.canAuthenticateUploadLocked() || c.usageChangingIdentity.Load() {
		c.mu.Unlock()
		return empty
	}
	cfg, gen := c.cfg, c.identityGen
	// Isolate credential and CA file IO from the daemon's mutex. Only copy
	// the inputs used by authModeLocked and buildClientLocked.
	source := Core{tokenPath: c.tokenPath, cfg: UIConfig{ServerURL: cfg.ServerURL, CAPath: cfg.CAPath}}
	c.mu.Unlock()
	if cfg.TenantID == "" || cfg.DeviceID == "" {
		return empty
	}
	if _, err := ValidateServerURL(cfg.ServerURL, cfg.InsecureLocal); err != nil || source.authModeLocked() == "" {
		return empty
	}
	client, _, err := source.buildClientLocked()
	if err != nil {
		return empty
	}
	c.mu.Lock()
	valid := gen == c.identityGen && !c.usageChangingIdentity.Load() && c.canAuthenticateUploadLocked() &&
		cfg.TenantID == c.cfg.TenantID && cfg.DeviceID == c.cfg.DeviceID && cfg.ServerURL == c.cfg.ServerURL
	c.mu.Unlock()
	if !valid {
		client.CloseIdleConnections()
		return empty
	}
	return agentusage.HTTPClientSnapshot{Client: client, ServerURL: cfg.ServerURL, TenantID: cfg.TenantID, DeviceID: cfg.DeviceID, OK: true}
}

func usageStaleProcess(startedAt time.Time) (bool, bool) {
	if runtime.GOOS == "windows" && !startedAt.IsZero() {
		return staleWindowsProcess(startedAt)
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" || startedAt.IsZero() {
		return true, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	cmd := newHiddenCommand(ctx, "/bin/ps", "-eo", "lstart=,comm=")
	cmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC")
	out, err := cmd.Output()
	if err != nil || ctx.Err() != nil {
		return true, false
	}
	return staleFromPS(string(out), startedAt)
}

func staleFromPS(output string, startedAt time.Time) (bool, bool) {
	for line := range strings.SplitSeq(strings.TrimSpace(output), "\n") {
		line = strings.TrimSpace(line)
		if len(line) <= len(time.ANSIC) {
			return true, false
		}
		start, err := time.Parse(time.ANSIC, line[:len(time.ANSIC)])
		if err != nil {
			return true, false
		}
		name := strings.ToLower(strings.TrimSpace(line[len(time.ANSIC):]))
		if name == "" {
			return true, false
		}
		if usageExecutable(name) && !start.After(startedAt) {
			return true, true
		}
	}
	return false, true
}

func usageExecutable(name string) bool {
	switch strings.ToLower(filepath.Base(strings.ReplaceAll(name, `\`, "/"))) {
	case "codex", "codex.exe", "chatgpt", "chatgpt.exe", "codex helper", "codex helper (renderer)", "codex helper (gpu)", "codex helper (plugin)", "chatgpt helper", "chatgpt helper (renderer)", "chatgpt helper (gpu)", "chatgpt helper (plugin)":
		return true
	}
	return false
}
