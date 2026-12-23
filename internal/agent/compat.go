package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
)

// Build is injected into release helpers by the bundle builder.
var Build string

type Hello struct {
	WriteReady       *bool    `json:"writeReady,omitempty"`
	WriteBlock       string   `json:"writeBlock,omitempty"`
	ProtocolVersion  int      `json:"protocolVersion"`
	SchemaVersion    int      `json:"schemaVersion"`
	Build            string   `json:"build"`
	HostMode         string   `json:"hostMode"`
	SupportedMethods []string `json:"supportedMethods"`
	Compatible       bool     `json:"compatible"`
	PID              int      `json:"pid"`
	// Egress says that this Core observes exit addresses, so the shell need
	// not. A background service from before 0.6 may outlive an update of it.
	Egress bool `json:"egress,omitempty"`
}

func compatibleVersions(protocol, schema int) bool {
	return protocol == 2 && schema == SnapshotSchemaVersion
}

func BuildVersion() string {
	b := Build
	if b == "" {
		if info, ok := debug.ReadBuildInfo(); ok {
			b = info.Main.Version
		}
	}
	if b == "" || b == "(devel)" {
		b = "dev"
	}
	return b
}
func handshake(mode string, protocol, schema int) Hello {
	return Hello{nil, "", 2, SnapshotSchemaVersion, BuildVersion(), mode, slices.Clone(CoreMethods), compatibleVersions(protocol, schema), os.Getpid(), true}
}

// DefaultSocketPath follows HelperSupervisor.defaultSocketPath (UTF-8 byte lengths).
func DefaultSocketPath(dir string) string {
	p := filepath.Join(dir, "agent.sock")
	if len(p) < 96 {
		return p
	}
	hash := sha256.Sum256([]byte(dir))
	return filepath.Join(os.TempDir(), fmt.Sprintf("oliver-accts-%d-%x.sock", os.Getuid(), hash[:6]))
}

// CheckCompat deliberately avoids NewCore, locks, recovery, and all network I/O.
// It accepts legacy markers but never interprets ownership as permission to write.
func CheckCompat(dir string, homes []string, protocol, schema int) (Hello, error) {
	h := handshake("check", protocol, schema)
	ready := false
	h.WriteReady = &ready
	fail := func() (Hello, error) {
		h.Compatible = false
		if h.WriteBlock == "" {
			h.WriteBlock = badState
		}
		return h, errors.New(h.WriteBlock)
	}
	if _, e := ReadUpdateRecord(dir); e != nil {
		h.WriteBlock = e.Error()
		return fail()
	}
	if checkUpdateJournal(dir) != nil {
		h.WriteBlock = "更新交接未完成"
	}
	if !h.Compatible {
		return fail()
	}
	l, err := loadLifecycle(dir)
	if err != nil {
		return fail()
	}
	var cfg UIConfig
	raw, err := readOptionalFile(filepath.Join(dir, "ui-config.json"))
	if err != nil || raw != nil && (bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &cfg) != nil) {
		return fail()
	}
	if len(homes) == 0 {
		homes = cfg.CodexHomes
	}
	homes = DiscoverCodexHomes(homes)
	for home := range l.Baselines {
		homes = append(homes, home)
	}
	if l.Op != nil {
		for home := range l.Op.Homes {
			homes = append(homes, home)
		}
	}
	d := Daemon{StateDir: dir}
	if len(homes) == 0 || d.loadLocalState() != nil {
		return fail()
	}
	if raw, err := readOptionalFile(d.offlineParkPath()); err != nil || raw != nil && d.offlinePark == nil {
		return fail()
	}
	st := d.state
	if st.GrantID != "" && (st.AccountID == "" || st.Mode != "lease" && st.Mode != "share") {
		return fail()
	}
	if p := l.PendingReturn; p != nil && (p.DeviceID != "" && p.DeviceID != cfg.DeviceID || st.GrantID != "" && (p.GrantID != st.GrantID || p.AccountID != st.AccountID)) {
		return fail()
	}
	if stash, err := NewPersonalStash(dir).loadLocked(); err != nil || stash.Version != personalStashVersion {
		return fail()
	}
	for _, home := range homes {
		m, err := ReadMarker(home)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || m.ManagedBy != managedBy || m.Version < 0 || m.Version > 1 || m.Phase != "" && m.Phase != phasePreparing && m.Phase != phaseManaged && m.Phase != phaseRestoring {
			return fail()
		}
		if _, _, err := readHome(home); err != nil {
			return fail()
		}
	}
	if err := NewCodexWriter(homes, dir).checkPendingPush(); err != nil && h.WriteBlock == "" {
		h.WriteBlock = err.Error()
	}
	if st.Cleanup != nil && h.WriteBlock == "" {
		h.WriteBlock = "上次清理未完成，请重启恢复"
	}
	ready = h.WriteBlock == ""
	return h, nil
}

// InspectLocal supplies the disconnected UI without starting a writer or watcher.
func InspectLocal(dir, identity string, homes []string) LocalSnapshot {
	return inspectionCore(dir, identity, homes).Snapshot()
}

// InspectCloud refreshes the disconnected account list without starting a
// writer, activating a session, or persisting the returned device profile.
// The shell keeps the app inventory from InspectLocal. The short-lived cloud
// helper has no shared probe cache and must not launch the CLI on each poll.
func InspectCloud(ctx context.Context, dir, identity string, homes []string) LocalSnapshot {
	c := inspectionCore(dir, identity, homes)
	s := c.snapshot(nil)
	if !s.Enrolled || s.View.Lifecycle.ReadOnly {
		return s
	}
	if _, err := ValidateServerURL(c.cfg.ServerURL, c.cfg.InsecureLocal); err != nil || c.unconfirmedServer {
		s.CloudListHint = "无法确认云端账号，请检查登录配置"
		return s
	}
	// v2 cannot match a returned profile without a local device ID. Keep the
	// existing identity check and give older installations a recovery action.
	if c.cfg.DeviceID == "" {
		s.CloudListHint = "缺少设备标识，请重新登录后查看云端账号"
		return s
	}
	if _, err := c.refreshCloudGrants(ctx); err != nil {
		if errors.Is(err, errStateUnauthorized) {
			return c.snapshot(nil)
		}
		s.CloudListHint = "云端账号加载失败，请检查网络后重试"
		return s
	}
	// There is no Core to do it on a Mac that hosts nothing.
	c.postUpdateOutcome(ctx)
	return c.snapshot(nil)
}

func inspectionCore(dir, identity string, homes []string) *Core {
	c := loadCore(dir, identity, homes)
	c.HostMode = "none"
	l, err := loadLifecycle(dir)
	// Read-only inspection must not strand an old "app open" record in the
	// conflict UI. Only the locked session helper may persist the migration.
	l.discardLegacyBusy()
	c.life = l
	if l.Op != nil && len(l.Conflicts) == 0 {
		c.desk.phase = "waiting_cleanup"
	}
	_, stashErr := c.personalStash.loadLocked()
	if err != nil || stashErr != nil || c.invalidLife || c.daemon.loadErr != nil {
		c.invalidate()
	}
	return c
}
func (c *Core) HasSessionParent() bool { return c.parent.Load() }
