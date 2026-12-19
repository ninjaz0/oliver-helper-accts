package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// DiscoverCodexHomes resolves all CODEX_HOME directories to synchronize.
// Order: explicit overrides, $CODEX_HOME env var, then ~/.codex.
func DiscoverCodexHomes(explicit []string) []string {
	seen := map[string]struct{}{}
	var out []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if strings.HasPrefix(p, "~/") {
			if home, err := os.UserHomeDir(); err == nil {
				p = filepath.Join(home, p[2:])
			}
		}
		abs, err := filepath.Abs(p)
		if err == nil {
			p = abs
		}
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	for _, p := range explicit {
		add(p)
	}
	if envHome := os.Getenv("CODEX_HOME"); envHome != "" {
		add(envHome)
	}
	if len(out) == 0 {
		if home, err := os.UserHomeDir(); err == nil {
			add(filepath.Join(home, ".codex"))
		}
	}
	return out
}

// DetectAppInfo collects read-only local Codex CLI and ChatGPT/Codex Desktop App metadata.
// Never reads any credential files.
func DetectAppInfo(codexHomes []string) store.AppInfo {
	info := store.AppInfo{
		CodexHomes: codexHomes,
	}
	if info.CodexHomes == nil {
		info.CodexHomes = []string{}
	}

	// Detect Codex CLI version
	if ver := probeCodexVersion("codex"); ver != "" {
		info.CodexCLIVersion = ver
	}

	switch runtime.GOOS {
	case "darwin":
		detectMacDesktop(&info)
	case "windows":
		detectWindowsDesktop(&info)
	case "linux":
		detectLinuxDesktop(&info)
	}
	return info
}

func probeCodexVersion(bin string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--version").Output()
	if err != nil {
		return ""
	}
	s := strings.TrimSpace(string(out))
	s = strings.TrimPrefix(s, "codex-cli ")
	s = strings.TrimPrefix(s, "codex ")
	return strings.TrimSpace(s)
}

var plistKeyValRe = regexp.MustCompile(`(?s)<key>([^<]+)</key>\s*<string>([^<]*)</string>`)

func detectMacDesktop(info *store.AppInfo) {
	home, _ := os.UserHomeDir()
	candidates := []string{
		"/Applications/ChatGPT.app",
		filepath.Join(home, "Applications", "ChatGPT.app"),
		"/Applications/Codex.app",
		filepath.Join(home, "Applications", "Codex.app"),
	}
	for _, appPath := range candidates {
		plistPath := filepath.Join(appPath, "Contents", "Info.plist")
		raw, err := os.ReadFile(plistPath)
		if err != nil {
			continue
		}
		kv := map[string]string{}
		for _, m := range plistKeyValRe.FindAllStringSubmatch(string(raw), -1) {
			if len(m) == 3 {
				kv[m[1]] = m[2]
			}
		}
		info.DesktopAppName = firstStr(kv["CFBundleDisplayName"], kv["CFBundleName"], strings.TrimSuffix(filepath.Base(appPath), ".app"))
		info.DesktopAppVersion = firstStr(kv["CFBundleShortVersionString"], kv["CFBundleVersion"])
		info.DesktopBundleID = kv["CFBundleIdentifier"]
		return
	}
}

func detectWindowsDesktop(info *store.AppInfo) {
	localApp := os.Getenv("LOCALAPPDATA")
	if localApp == "" {
		return
	}
	for _, c := range []struct {
		name string
		rel  string
	}{
		{"ChatGPT", filepath.Join("Programs", "ChatGPT", "ChatGPT.exe")},
		{"Codex", filepath.Join("Programs", "Codex", "Codex.exe")},
	} {
		if _, err := os.Stat(filepath.Join(localApp, c.rel)); err == nil {
			info.DesktopAppName = c.name
			return
		}
	}
}

func detectLinuxDesktop(info *store.AppInfo) {
	for _, p := range []string{"/opt/ChatGPT", "/opt/Codex"} {
		if _, err := os.Stat(p); err == nil {
			info.DesktopAppName = filepath.Base(p)
			return
		}
	}
}

func firstStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
