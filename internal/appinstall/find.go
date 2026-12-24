// Package appinstall finds the ChatGPT desktop app on this computer and, once a
// person asks for it, installs it from OpenAI's own address. See
// docs/install-apps. It never touches a login.
package appinstall

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Whether ChatGPT is there. Unknown means that this computer could not say, which
// must never be shown as missing: somebody would install it twice.
const (
	Installed = "installed"
	Missing   = "missing"
	Unknown   = "unknown"
)

// BundleID is ChatGPT for the Mac. It was called Codex before, and its folder may
// still be. ChatGPT Classic has another one and never reads the Codex login.
const BundleID = "com.openai.codex"

// Found describes the ChatGPT of this computer.
type Found struct {
	State   string
	Name    string // ChatGPT or Codex
	Version string
	// Path is what opens it: an application folder on a Mac, a program or a Start
	// menu entry on Windows.
	Path string
}

// Find looks for ChatGPT. It only reads and starts nothing.
func Find() Found { return find() }

// macPlaces are the folders that people and the installer use, best one first.
func macPlaces(home string) []string {
	return []string{
		"/Applications/ChatGPT.app", filepath.Join(home, "Applications", "ChatGPT.app"),
		"/Applications/Codex.app", filepath.Join(home, "Applications", "Codex.app"),
	}
}

// findBundle returns the first ChatGPT among some folders and those that the
// system knows. usable leaves out copies nobody works with, for example on the
// disk image they came on.
func findBundle(places, system []string, usable func(string) bool) Found {
	for i, app := range append(append([]string{}, places...), system...) {
		info, err := readBundle(app)
		// The system has already compared the identifier of what it lists.
		known := i >= len(places) && err != nil && exists(app)
		if info.id != BundleID && !known || !usable(app) {
			continue
		}
		name := info.name
		if name == "" {
			name = strings.TrimSuffix(filepath.Base(app), ".app")
		}
		return Found{State: Installed, Name: name, Version: info.version, Path: app}
	}
	return Found{State: Missing}
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// ours is a copy that is not in its place yet, see placer.
func ours(p string) bool { return strings.Contains(p, "/"+stagePrefix) }

const stagePrefix = ".accts-chatgpt-"

// inTrash also covers the trash of other disks.
func inTrash(p string) bool {
	return strings.Contains(p, "/.Trash/") || strings.Contains(p, "/.Trashes/")
}

type bundle struct{ id, name, version string }

var plistString = regexp.MustCompile(`(?s)<key>([^<]+)</key>\s*<string>([^<]*)</string>`)

func readBundle(app string) (b bundle, err error) {
	raw, err := os.ReadFile(filepath.Join(app, "Contents", "Info.plist"))
	if err != nil {
		return b, err
	}
	kv := map[string]string{}
	for _, m := range plistString.FindAllStringSubmatch(string(raw), -1) {
		if _, twice := kv[m[1]]; !twice { // nested ones come later
			kv[m[1]] = strings.TrimSpace(m[2])
		}
	}
	first := func(keys ...string) string {
		for _, k := range keys {
			if kv[k] != "" {
				return kv[k]
			}
		}
		return ""
	}
	return bundle{kv["CFBundleIdentifier"], first("CFBundleDisplayName", "CFBundleName"),
		first("CFBundleShortVersionString", "CFBundleVersion")}, nil
}

// Families are the Store packages of ChatGPT, see desktopPackages in
// internal/agent. ChatGPT Classic is another package.
var Families = []string{"OpenAI.Codex_2p2nqsd0c76g0", "OpenAI.CodexBeta_2p2nqsd0c76g0"}

// packageVersion takes the version out of a full package name, such as
// OpenAI.Codex_26.1218.6710.0_x64__2p2nqsd0c76g0.
func packageVersion(full string) string {
	if parts := strings.Split(full, "_"); len(parts) == 5 {
		return parts[1]
	}
	return ""
}
