//go:build darwin && cgo

package appinstall

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func temporaryPlacer(t *testing.T) *placer {
	t.Helper()
	root := t.TempDir()
	m := newPlacer(root)
	m.dirs = []string{filepath.Join(root, "Applications")}
	mustPlace(t, os.Mkdir(m.dirs[0], 0755))
	m.find = func() Found { return Found{State: Missing} }
	t.Cleanup(func() {
		m.sweep()
		absent(t, m.mount)
		absent(t, m.stage(m.dirs[0]))
	})
	return m
}

func runPlaceTool(t *testing.T, tool string, args ...string) {
	t.Helper()
	if out, err := exec.CommandContext(t.Context(), tool, args...).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v: %s", tool, err, out)
	}
}

func checkRejected(t *testing.T, ctx context.Context, path string) {
	t.Helper()
	if err := verify(ctx, path); !errors.Is(err, errBroken) {
		t.Fatal("expected a rejected signature", err)
	}
}

func TestPlaceDiskImage(t *testing.T) {
	m := temporaryPlacer(t)
	root := t.TempDir()
	src := filepath.Join(root, "source")
	app := makeApp(t, filepath.Join(src, appName), BundleID)
	contents := filepath.Join(app, "Contents")
	info := strings.Replace(plist, "%ID%", BundleID, 1)
	info = strings.Replace(info, "<dict>", "<dict><key>CFBundleExecutable</key><string>Fake</string><key>CFBundlePackageType</key><string>APPL</string>", 1)
	mustPlace(t, os.WriteFile(filepath.Join(contents, "Info.plist"), []byte(info), 0644))
	mustPlace(t, os.WriteFile(filepath.Join(contents, "MacOS", "Fake"), []byte("#!/bin/sh\nexit 0\n"), 0755))
	checkRejected(t, t.Context(), app)
	runPlaceTool(t, "/usr/bin/codesign", "-s", "-", app)
	runPlaceTool(t, "/usr/bin/codesign", "--verify", "--strict", app)
	image := filepath.Join(root, imageName)
	runPlaceTool(t, hdiutil, "create", "-srcfolder", src, "-fs", "HFS+", "-volname", "ACCTSPlace", "-format", "UDZO", image)
	// Exercise real verification twice. Only the test permits the ad-hoc copy.
	checks := 0
	m.verify = func(ctx context.Context, path string) error {
		if checks == 0 && !readOnly(path) {
			t.Fatal("writable image")
		}
		checkRejected(t, ctx, path)
		checks++
		return nil
	}
	f, err := m.install(t.Context(), image)
	mustPlace(t, err)
	if checks != 2 || f.State != Installed || f.Path != filepath.Join(m.dirs[0], appName) {
		t.Fatal(checks, f)
	}
	absent(t, m.mount)
	absent(t, m.stage(m.dirs[0]))
	unchanged(t, filepath.Join(f.Path, "Contents", "Info.plist"), info)
	runPlaceTool(t, "/usr/bin/codesign", "--verify", "--strict", f.Path)
	if !exists(image) {
		t.Fatal("image removed")
	}
}

func TestPlaceBrokenImage(t *testing.T) {
	m := temporaryPlacer(t)
	image := filepath.Join(t.TempDir(), imageName)
	mustPlace(t, os.WriteFile(image, []byte("not a disk image"), 0600))
	if _, err := m.install(t.Context(), image); !errors.Is(err, errBroken) {
		t.Fatal(err)
	}
	unchanged(t, image, "not a disk image")
	absent(t, m.mount)
}

func TestAppleSilicon(t *testing.T) {
	translated, _ := unix.SysctlUint32("sysctl.proc_translated")
	want := runtime.GOARCH == "arm64" || translated == 1
	if appleSilicon() != want {
		t.Fatalf("arch %s, translated %d", runtime.GOARCH, translated)
	}
}

func TestRealImage(t *testing.T) {
	image := os.Getenv("ACCTS_REAL_IMAGE")
	if image == "" {
		t.Skip("set ACCTS_REAL_IMAGE to a downloaded ChatGPT.dmg")
	}
	m := temporaryPlacer(t)
	f, err := m.install(t.Context(), image)
	mustPlace(t, err)
	if f.State != Installed || f.Path != filepath.Join(m.dirs[0], appName) {
		t.Fatal(f)
	}
	absent(t, m.mount)
	absent(t, m.stage(m.dirs[0]))
	mustPlace(t, verify(t.Context(), f.Path))
}
