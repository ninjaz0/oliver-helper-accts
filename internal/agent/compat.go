package agent

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"time"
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
	return Hello{nil, "", 2, SnapshotSchemaVersion, BuildVersion(), mode, slices.Clone(CoreMethods), compatibleVersions(protocol, schema), os.Getpid()}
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

// InspectLocal supplies the disconnected UI without starting a writer or watcher.
func InspectLocal(dir string, homes []string) LocalSnapshot {
	return inspectionCore(dir, homes).Snapshot()
}

// InspectCloud refreshes the disconnected account list without starting a
// writer, activating a session, or persisting the returned device profile.
// The shell keeps the app inventory from InspectLocal. The short-lived cloud
// helper has no shared probe cache and must not launch the CLI on each poll.
func InspectCloud(ctx context.Context, dir string, homes []string) LocalSnapshot {
	c := inspectionCore(dir, homes)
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

func inspectionCore(dir string, homes []string) *Core {
	c := loadCore(dir, homes)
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

// AwaitParent gives the shell of a session time to connect, and reports whether
// it has. The time begins when it can: at the start the Core may first have to
// ask ChatGPT to quit and put the person's own login back, which takes as long as
// ChatGPT does, and must not be cut short.
func (c *Core) AwaitParent(ctx context.Context, limit time.Duration) bool {
	if c.WaitReady(ctx) != nil {
		return false
	}
	select {
	case <-ctx.Done():
	case <-time.After(limit):
	}
	return c.HasSessionParent()
}
