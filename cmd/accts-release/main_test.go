package main

import (
	"bytes"
	"encoding/json"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/testutil"
	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

func writeApp(t *testing.T, app string, files map[string][]byte) {
	t.Helper()
	for rel, data := range files {
		p := filepath.Join(app, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		mode := os.FileMode(0o644)
		if strings.Contains(rel, "/MacOS/") || strings.Contains(rel, "/Helpers/") {
			mode = 0o755
		}
		if err := os.WriteFile(p, data, mode); err != nil {
			t.Fatal(err)
		}
	}
}

func randBytes(seed int64, n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(seed)).Read(b)
	return b
}

func TestBuildReleaseWithDeltas(t *testing.T) {
	root := t.TempDir()
	bin := randBytes(1, 600<<10)
	helper := randBytes(2, 400<<10)
	icon := randBytes(3, 50<<10)

	prev := filepath.Join(root, "prev")
	writeApp(t, filepath.Join(prev, "1.2.0", "OliverACCTS.app"), map[string][]byte{
		"Contents/MacOS/OliverACCTS":      bin,
		"Contents/Helpers/accts-agent":    helper,
		"Contents/Info.plist":             []byte("<plist>1.2.0</plist>"),
		"Contents/Resources/AppIcon.icns": icon,
	})

	newBin := append(append(append([]byte(nil), bin[:300000]...), []byte("NEW CODE PATH")...), bin[300000:]...)
	newHelper := append([]byte(nil), helper...)
	newHelper[1234] ^= 0xff
	app := filepath.Join(root, "dist", "OliverACCTS.app")
	writeApp(t, app, map[string][]byte{
		"Contents/MacOS/OliverACCTS":      newBin,
		"Contents/Helpers/accts-agent":    newHelper,
		"Contents/Info.plist":             []byte("<plist>1.3.0</plist>"),
		"Contents/Resources/AppIcon.icns": icon,
		".DS_Store":                       []byte("junk"),
	})
	dmg := filepath.Join(root, "dist", "OliverACCTS.dmg")
	_ = os.WriteFile(dmg, randBytes(4, 2<<20), 0o644)
	out := filepath.Join(root, "release")

	var log bytes.Buffer
	err := run([]string{"-app", app, "-dmg", dmg, "-version", "1.3.0", "-build", "130", "-notes", "界面重设计", "-out", out, "-prev-dir", prev, "-published-at", "2026-12-20T08:00:00+08:00"}, &log)
	if err != nil {
		t.Fatalf("build: %v\n%s", err, log.String())
	}
	raw, err := os.ReadFile(filepath.Join(out, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m update.ReleaseManifest
	if err := json.Unmarshal(raw, &m); err != nil || m.Validate() != nil {
		t.Fatalf("manifest invalid: %v", err)
	}
	if m.Version != "1.3.0" || m.Build != 130 || m.PublishedAt != "2026-12-20T00:00:00Z" || m.DMG == nil || m.DMG.Filename != "OliverACCTS-1.3.0.dmg" {
		t.Fatalf("manifest header: %+v", m)
	}
	if len(m.MacOS.Files) != 4 {
		t.Fatalf("expected 4 files (.DS_Store skipped), got %d", len(m.MacOS.Files))
	}
	for _, f := range m.MacOS.Files {
		if (strings.Contains(f.Path, "/MacOS/") || strings.Contains(f.Path, "/Helpers/")) && f.Mode != 0o755 {
			t.Fatalf("%s lost its executable bit: %o", f.Path, f.Mode)
		}
		if _, err := os.Stat(filepath.Join(out, "files", f.SHA256+".gz")); err != nil {
			t.Fatalf("missing blob for %s", f.Path)
		}
	}
	// Both changed binaries get small deltas; the plist is too small to benefit.
	if len(m.MacOS.Deltas) != 2 {
		t.Fatalf("expected 2 deltas, got %+v", m.MacOS.Deltas)
	}

	// An installed 1.2.0 bundle plans an incremental update: 1 unchanged, 2 delta, 1 full.
	plan, err := update.PlanBundleUpdate(filepath.Join(prev, "1.2.0", "OliverACCTS.app"), m)
	if err != nil {
		t.Fatal(err)
	}
	if plan.UnchangedCount != 1 || plan.DeltaCount != 2 || plan.FullFileCount != 1 || plan.DownloadBytes*20 > plan.FullDMGBytes {
		t.Fatalf("unexpected plan: %+v", plan)
	}
	for _, pf := range plan.Files {
		if pf.Delta == nil {
			continue
		}
		patch, _ := os.ReadFile(filepath.Join(out, "deltas", filepath.Base(pf.Delta.PatchURL)))
		src, _ := os.ReadFile(filepath.Join(prev, "1.2.0", "OliverACCTS.app", pf.File.Path))
		got, err := update.ApplyDelta(src, patch)
		if err != nil || sha256Hex(got) != pf.File.SHA256 {
			t.Fatalf("published delta for %s does not reproduce target: %v", pf.File.Path, err)
		}
	}

	// Re-running into the same directory is idempotent.
	if err := run([]string{"-app", app, "-version", "1.3.0", "-build", "130", "-out", out}, &log); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
}

func TestBuildRejectsBadInput(t *testing.T) {
	root := t.TempDir()
	app := filepath.Join(root, "OliverACCTS.app")
	writeApp(t, app, map[string][]byte{"Contents/Info.plist": []byte("x")})
	var log bytes.Buffer
	if err := run([]string{"-app", app, "-version", "latest", "-build", "1", "-out", filepath.Join(root, "o")}, &log); err == nil {
		t.Fatal("non-SemVer version must be rejected")
	}
	if err := run([]string{"-app", app, "-version", "1.0.0", "-build", "0", "-out", filepath.Join(root, "o")}, &log); err == nil {
		t.Fatal("build 0 must be rejected")
	}
	t.Run("symlink", func(t *testing.T) {
		testutil.Symlink(t, "Info.plist", filepath.Join(app, "Contents", "link"))
		if err := run([]string{"-app", app, "-version", "1.0.0", "-build", "1", "-out", filepath.Join(root, "o")}, &log); err == nil {
			t.Fatal("symlinks inside the bundle must be rejected")
		}
	})
}

func TestBuildRejectsNonExecutableHelper(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows synthesizes bundle modes")
	}
	dir := t.TempDir()
	app := filepath.Join(dir, "OliverACCTS.app")
	const helper = "Contents/Helpers/accts-agent"
	writeApp(t, app, map[string][]byte{helper: []byte("helper")})
	if err := os.Chmod(filepath.Join(app, helper), 0o644); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	err := run([]string{"-app", app, "-version", "1.0.0", "-build", "1", "-out", filepath.Join(dir, "out")}, &log)
	if err == nil || !strings.Contains(err.Error(), helper) {
		t.Fatalf("expected non-executable helper rejection, got %v", err)
	}
}

func TestDualPlatformRelease(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	writeApp(t, "dist/OliverACCTS.app", map[string][]byte{"Contents/Info.plist": []byte("app")})
	for name, data := range map[string]string{"mac.dmg": "dmg", "x64.ZIP": "archive", "arm.exe": "executable", "x64.msi": "installer", "empty.zip": ""} {
		if err := os.WriteFile(name, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"-version", "v0.2.0", "-build", "2", "-dmg", "mac.dmg", "-out", "release"}
	var log bytes.Buffer
	buildRelease := func(extra ...string) update.ReleaseManifest {
		t.Helper()
		log.Reset()
		if err := run(append(args, extra...), &log); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile("release/manifest.json")
		if err != nil {
			t.Fatal(err)
		}
		var m update.ReleaseManifest
		if err := json.Unmarshal(raw, &m); err != nil || m.Validate() != nil || m.MacOS == nil || m.DMG == nil {
			t.Fatalf("bad manifest: %s (%v)", raw, err)
		}
		return m
	}
	check := func(a *update.WindowsArtifact, suffix, data string) {
		t.Helper()
		name := "OliverACCTS-0.2.0-windows-" + suffix
		got, err := os.ReadFile(filepath.Join("release", name))
		if err != nil || string(got) != data || a == nil || a.Filename != name || a.URL != "/downloads/"+name || a.Size != int64(len(data)) || a.SHA256 != sha256Hex(got) || !strings.Contains(log.String(), name) {
			t.Fatalf("%s: %+v, %v, %s", name, a, err, log.String())
		}
	}
	m := buildRelease("-win-amd64", "x64.ZIP", "-win-arm64", "arm.exe")
	check(m.Windows.AMD64, "amd64.zip", "archive")
	check(m.Windows.ARM64, "arm64.exe", "executable")
	m = buildRelease("-win-amd64", "x64.msi")
	check(m.Windows.AMD64, "amd64.msi", "installer")
	if m.Windows.ARM64 != nil || buildRelease().Windows != nil {
		t.Fatal("omitted artifacts must not be published")
	}
	for _, bad := range []string{"mac.dmg", "empty.zip", "missing.exe"} {
		if err := run(append(args, "-win-arm64", bad), &log); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}
