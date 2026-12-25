package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/appinstall"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// DiscoverCodexHomes uses one source in priority order: explicit directories,
// $CODEX_HOME, then ~/.codex. Preserve order because the first home owns leases.
func DiscoverCodexHomes(explicit []string) []string {
	if len(explicit) == 0 {
		if env := strings.TrimSpace(os.Getenv("CODEX_HOME")); env != "" {
			explicit = []string{env}
		} else if home, err := os.UserHomeDir(); err == nil {
			explicit = []string{filepath.Join(home, ".codex")}
		}
	}
	seen := map[string]struct{}{}
	var out []string
	for _, p := range explicit {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if strings.HasPrefix(filepath.ToSlash(p), "~/") {
			home, err := os.UserHomeDir()
			if err != nil {
				continue
			}
			p = filepath.Join(home, p[2:])
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			continue
		}
		p = resolveHome(filepath.Clean(abs))
		key := p
		if runtime.GOOS == "windows" {
			key = strings.ToLower(key)
		}
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			out = append(out, p)
		}
	}
	return out
}

// Resolve existing ancestors too: a new home must keep the same stash key
// after it is created beneath a symlink.
func resolveHome(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return resolved
	}
	if parent := filepath.Dir(path); parent != path && errors.Is(err, os.ErrNotExist) {
		return filepath.Join(resolveHome(parent), filepath.Base(path))
	}
	return path
}

var appInfoCache struct {
	sync.Mutex
	expires time.Time
	info    atomic.Pointer[store.AppInfo]
}

// DetectAppInfo collects read-only local Codex CLI and ChatGPT/Codex Desktop App metadata.
// Never reads any credential files.
func DetectAppInfo(codexHomes []string) store.AppInfo {
	appInfoCache.Lock()
	defer appInfoCache.Unlock()
	if time.Now().After(appInfoCache.expires) {
		info := probeAppInfo()
		appInfoCache.info.Store(&info)
		appInfoCache.expires = time.Now().Add(10 * time.Minute)
	}
	return cachedAppInfo(codexHomes)
}

// Desktop transitions must not launch or wait for a CLI version probe. Keep
// the last completed inventory available even while the next probe is running.
func cachedAppInfo(codexHomes []string) store.AppInfo {
	last := appInfoCache.info.Load()
	if last == nil {
		return store.AppInfo{}
	}
	info := *last
	info.CodexHomes = append([]string{}, codexHomes...)
	return info
}

type inventoryProbe struct {
	Status         string
	DesktopUnknown bool
	At             time.Time
}

var lastInventoryProbe atomic.Pointer[inventoryProbe]

func probeAppInfo() store.AppInfo {
	version, status := probeCodex()
	info := store.AppInfo{CodexCLIVersion: version}
	known := detectDesktop(&info)
	lastInventoryProbe.Store(&inventoryProbe{status, !known, time.Now().UTC()})
	return info
}

// probeCodex asks the Codex command line for its version, wherever it was
// installed.
func probeCodex() (version, status string) {
	switch f := appinstall.FindCodex(); f.State {
	case appinstall.Installed:
		return probeCodexCLI(f.Path)
	case appinstall.Missing:
		return "", "not_found"
	}
	return "", "failed"
}

func probeCodexVersion(bin string) string { version, _ := probeCodexCLI(bin); return version }
func probeCodexCLI(bin string) (string, string) {
	// Some CLI versions create tmp/arg0-* even for --version. A read-only
	// inventory must never create files in the user's credential directory.
	home, err := os.MkdirTemp("", "accts-version-*")
	if err != nil {
		return "", "failed"
	}
	defer os.RemoveAll(home)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := newHiddenCommand(ctx, bin, "--version")
	cmd.Env = append(cmd.Environ(), "CODEX_HOME="+home)
	if filepath.IsAbs(bin) { // The one of npm needs the node next to it.
		cmd.Env = append(cmd.Env, "PATH="+filepath.Dir(bin)+string(filepath.ListSeparator)+os.Getenv("PATH"))
	}
	out, err := cmd.Output()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "", "timeout"
	}
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return "", "not_found"
	}
	if err != nil {
		return "", "failed"
	}
	s := strings.TrimSpace(string(out))
	s = strings.TrimPrefix(s, "codex-cli ")
	s = strings.TrimPrefix(s, "codex ")
	if strings.TrimSpace(s) == "" {
		return "", "empty"
	}
	return strings.TrimSpace(s), "ok"
}

// detectDesktop fills in the installed ChatGPT. It reports false if this
// computer could not say whether there is one.
func detectDesktop(info *store.AppInfo) bool {
	app := appinstall.Find()
	info.DesktopAppName, info.DesktopAppVersion = app.Name, app.Version
	if runtime.GOOS == "darwin" && app.State == appinstall.Installed {
		info.DesktopBundleID = appinstall.BundleID
		info.DesktopEmbeddedCLIVersion = readEmbeddedCodexVersion(app.Path)
	}
	return app.State != appinstall.Unknown
}

func readEmbeddedCodexVersion(appPath string) string {
	raw, err := os.ReadFile(filepath.Join(appPath, "Contents", "Resources", "codex-cli", "codex-package.json"))
	if err != nil {
		return ""
	}
	var pkg struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(raw, &pkg) != nil {
		return ""
	}
	return strings.TrimSpace(pkg.Version)
}

var desktopRunningCache struct {
	sync.Mutex
	expires time.Time
	running bool
}

// desktopRunningProbe is replaced in tests.
var desktopRunningProbe = isPlatformDesktopAppRunning

// IsDesktopAppRunning performs a cached (3s TTL) read-only check for a running ChatGPT or Codex desktop app.
func IsDesktopAppRunning() bool { return desktopRunning(false) }

// A window reads the state right before it switches an account, and asks first
// only if that restarts ChatGPT. "Not running" therefore has to be true now. A
// remembered "running" costs at most a needless question.
func desktopRunningForWindow() bool { return desktopRunning(true) }

func desktopRunning(distrustStopped bool) bool {
	c := &desktopRunningCache
	c.Lock()
	started := time.Now()
	if started.Before(c.expires) && (c.running || !distrustStopped) {
		defer c.Unlock()
		return c.running
	}
	c.Unlock()

	running := desktopRunningProbe()
	c.Lock()
	defer c.Unlock()
	// Another reader may have seen the app start while our query was in
	// flight. Keep that warning without extending its lifetime.
	if !running && c.running && started.Before(c.expires) {
		return true
	}
	c.running = running
	c.expires = time.Now().Add(3 * time.Second)
	return running
}

func firstStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
