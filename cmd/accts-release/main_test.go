package main

import (
	"archive/zip"
	"bytes"
	"debug/pe"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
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
	app := filepath.Join(root, "dist", "OliverACCTS.app")
	macFixture(t, app, "1.3.0", 130)
	icon := randBytes(3, 50<<10)
	bin, helper := randBytes(1, 600<<10), randBytes(2, 400<<10)
	prev := filepath.Join(root, "prev")
	old := filepath.Join(prev, "1.2.0", "OliverACCTS.app")
	writeApp(t, old, map[string][]byte{
		"Contents/Resources/data.bin":     bin,
		"Contents/Resources/helper.bin":   helper,
		"Contents/Resources/AppIcon.icns": icon,
	})
	bin[300000] ^= 0xff
	helper[1234] ^= 0xff
	writeApp(t, app, map[string][]byte{
		"Contents/Resources/data.bin":     bin,
		"Contents/Resources/helper.bin":   helper,
		"Contents/Resources/AppIcon.icns": icon,
		".DS_Store":                       []byte("ignored"),
	})
	signFixture(t, app)
	// Keep the unchanged executables in the baseline.
	for _, rel := range []string{"Contents/MacOS/OliverACCTS", "Contents/Helpers/accts-agent"} {
		data, err := os.ReadFile(filepath.Join(app, rel))
		if err != nil {
			t.Fatal(err)
		}
		writeApp(t, old, map[string][]byte{rel: data})
	}
	dmg := filepath.Join(root, "OliverACCTS.dmg")
	if msg, err := exec.Command("hdiutil", "create", "-srcfolder", filepath.Dir(app), "-format", "UDZO", dmg).CombinedOutput(); err != nil {
		t.Fatalf("create dmg: %v %s", err, msg)
	}
	out := filepath.Join(root, "release")

	var log bytes.Buffer
	args := []string{"-app", app, "-dmg", dmg, "-version", "1.3.0", "-build", "130", "-notes", "界面重设计", "-out", out, "-prev-dir", prev, "-published-at", "2026-12-20T08:00:00+08:00"}
	err := run(args, &log)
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
	if m.Version != "1.3.0" || m.Build != 130 || m.PublishedAt != "2026-12-20T00:00:00Z" || m.DMG == nil || m.DMG.Filename != update.ArtifactPrefix(m.Version, m.Build, m.DMG.SHA256)+".dmg" || m.DMG.URL != "/downloads/"+m.DMG.Filename {
		t.Fatalf("manifest header: %+v", m)
	}
	if len(m.MacOS.Files) != 7 {
		t.Fatalf("expected 7 files (.DS_Store skipped), got %d", len(m.MacOS.Files))
	}
	for _, f := range m.MacOS.Files {
		if (strings.Contains(f.Path, "/MacOS/") || strings.Contains(f.Path, "/Helpers/")) && f.Mode != 0o755 {
			t.Fatalf("%s lost its executable bit: %o", f.Path, f.Mode)
		}
		if _, err := os.Stat(filepath.Join(out, "files", f.GzSHA256+".gz")); err != nil {
			t.Fatalf("missing blob for %s", f.Path)
		}
	}
	// Both changed resources get small deltas.
	if len(m.MacOS.Deltas) != 2 {
		t.Fatalf("expected 2 deltas, got %+v", m.MacOS.Deltas)
	}

	// An installed 1.2.0 bundle plans an incremental update: 3 unchanged, 2 delta, 2 full.
	plan, err := update.PlanBundleUpdate(filepath.Join(prev, "1.2.0", "OliverACCTS.app"), m)
	if err != nil {
		t.Fatal(err)
	}
	if plan.UnchangedCount != 3 || plan.DeltaCount != 2 || plan.FullFileCount != 2 || plan.DownloadBytes*20 > plan.FullDMGBytes {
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
	if err := run(args, &log); err != nil {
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

func fixtureCommand(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v %s", cmd, err, output)
	}
}

func macFixture(t *testing.T, app, version string, build int) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("requires macOS build tools")
	}
	root := t.TempDir()
	writeFixture(t, filepath.Join(root, "go.mod"), []byte("module github.com/ninjaz0/oliver-helper-accts\n\ngo 1.26.0\n"))
	writeApp(t, app, map[string][]byte{"Contents/Info.plist": infoPlist(version, build)})
	for rel, pkg := range map[string]string{"Contents/MacOS/OliverACCTS": "clients/desktop", "Contents/Helpers/accts-agent": "cmd/accts-agent"} {
		if err := os.MkdirAll(filepath.Join(root, pkg), 0755); err != nil {
			t.Fatal(err)
		}
		writeFixture(t, filepath.Join(root, pkg, "main.go"), []byte(`package main
var AppVersion, AppBuild string
func main(){println(AppVersion,AppBuild)}
`))
		for _, arch := range []string{"arm64", "amd64"} {
			cmd := exec.Command("go", "build", "-trimpath", "-ldflags", fmt.Sprintf("-s -w -X main.AppVersion=%s -X main.AppBuild=%d", version, build), "-o", arch, "./"+pkg)
			cmd.Dir = root
			cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0", "GOARCH="+arch)
			fixtureCommand(t, cmd)
		}
		dst := filepath.Join(app, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
			t.Fatal(err)
		}
		fixtureCommand(t, exec.Command("lipo", "-create", "-output", dst, filepath.Join(root, "arm64"), filepath.Join(root, "amd64")))
	}
}

func signFixture(t *testing.T, app string) {
	t.Helper()
	for _, name := range []string{filepath.Join(app, "Contents/Helpers/accts-agent"), app} {
		fixtureCommand(t, exec.Command("codesign", "--force", "--sign", "-", name))
	}
}

func infoPlist(version string, build int) []byte {
	return fmt.Appendf(nil, `<plist version="1.0"><dict>
	<key>CFBundleExecutable</key><string>OliverACCTS</string>
	<key>CFBundlePackageType</key><string>APPL</string>
	<key>CFBundleIdentifier</key><string>com.oliver.accts</string>
	<key>CFBundleShortVersionString</key><string>%s</string>
	<key>CFBundleVersion</key><string>%d</string></dict></plist>`, version, build)
}

// A small PE32+ fixture with executable text, embedded SemVer and a fixed
// version resource, independent of the local cross compiler and winres.
func windowsPE(t *testing.T, machine uint16, build int) []byte {
	t.Helper()
	var b bytes.Buffer
	put := func(v any) {
		if err := binary.Write(&b, binary.LittleEndian, v); err != nil {
			t.Fatal(err)
		}
	}
	pad := func(n int) { b.Write(make([]byte, n-b.Len())) }
	b.WriteString("MZ")
	pad(60)
	put(uint32(128))
	pad(128)
	b.WriteString("PE\x00\x00")
	opt := pe.OptionalHeader64{Magic: 0x20b, AddressOfEntryPoint: 4096, NumberOfRvaAndSizes: 16}
	put(pe.FileHeader{Machine: machine, NumberOfSections: 2, SizeOfOptionalHeader: uint16(binary.Size(opt)), Characteristics: pe.IMAGE_FILE_EXECUTABLE_IMAGE})
	put(opt)
	for i, name := range []string{".text", ".rsrc"} {
		s := pe.SectionHeader32{VirtualAddress: uint32(4096 * (i + 1)), VirtualSize: 512, SizeOfRawData: 512, PointerToRawData: uint32(512 * (i + 1))}
		copy(s.Name[:], name)
		if i == 0 {
			s.Characteristics = pe.IMAGE_SCN_MEM_EXECUTE
		}
		put(s)
	}
	pad(512)
	b.WriteString("\xc3\x000.2.0\x00")
	pad(1024)
	put([]uint32{0xfeef04bd, 0x10000, 2, uint32(build), 2, uint32(build)})
	pad(1536)
	return b.Bytes()
}

func windowsZip(t *testing.T, exe []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	w, err := z.Create("OliverACCTS.exe")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(exe); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func writeFixture(t *testing.T, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(name, data, 0644); err != nil {
		t.Fatal(err)
	}
}

func TestDualPlatformRelease(t *testing.T) {
	t.Chdir(t.TempDir())
	macFixture(t, "dist/OliverACCTS.app", "0.2.0", 2)
	signFixture(t, "dist/OliverACCTS.app")
	x64 := windowsZip(t, windowsPE(t, pe.IMAGE_FILE_MACHINE_AMD64, 2))
	arm := windowsPE(t, pe.IMAGE_FILE_MACHINE_ARM64, 2)
	writeFixture(t, "x64.ZIP", x64)
	writeFixture(t, "arm.exe", arm)
	args := []string{"-version", "0.2.0", "-build", "2", "-out", "release", "-win-amd64", "x64.ZIP", "-win-arm64", "arm.exe"}
	var log bytes.Buffer
	if err := run(args, &log); err != nil {
		t.Fatal(err)
	}
	m, err := previous("release")
	if err != nil || m.MacOS == nil || m.Windows == nil || m.ValidateForPublish() != nil {
		t.Fatalf("invalid manifest: %+v %v", m, err)
	}
	check := func(a *update.WindowsArtifact, suffix string, data []byte) {
		t.Helper()
		name := "OliverACCTS-0.2.0-b2-" + sha256Hex(data)[:12] + "-windows-" + suffix
		got, err := os.ReadFile(filepath.Join("release", name))
		if err != nil || !bytes.Equal(got, data) || a == nil || a.Filename != name || a.URL != "/downloads/"+name || a.Size != int64(len(data)) || a.SHA256 != sha256Hex(got) || !strings.Contains(log.String(), name) {
			t.Fatalf("%s: %+v %v", name, a, err)
		}
	}
	check(m.Windows.AMD64, "amd64.zip", x64)
	check(m.Windows.ARM64, "arm64.exe", arm)
}

func TestReleaseRejectsBadArtifacts(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, ext := range []string{".zip", ".exe", ".msi"} {
		writeFixture(t, "fake"+ext, []byte("fake"))
		if err := run([]string{"-windows-only", "-version", "0.2.0", "-build", "2", "-win-amd64", "fake" + ext}, io.Discard); err == nil {
			t.Errorf("accepted fake %s", ext)
		}
	}
	for i, bad := range [][]byte{windowsZip(t, []byte("fake")), windowsZip(t, windowsPE(t, pe.IMAGE_FILE_MACHINE_ARM64, 2)), windowsZip(t, windowsPE(t, pe.IMAGE_FILE_MACHINE_AMD64, 3))} {
		writeFixture(t, "bad.zip", bad)
		if err := verifyWindows("bad.zip", "amd64", "0.2.0", 2); err == nil {
			t.Fatalf("accepted wrong payload %d", i)
		}
	}
	writeFixture(t, "bad.dmg", randBytes(5, 2048))
	if err := verifyDMG("bad.dmg", nil); err == nil {
		t.Fatal("accepted fake DMG")
	}
	writeApp(t, "empty.app", map[string][]byte{"Contents/Info.plist": infoPlist("0.2.0", 2)})
	if err := run([]string{"-app", "empty.app", "-version", "0.2.0", "-build", "2"}, io.Discard); err == nil {
		t.Fatal("accepted empty bundle")
	}
	t.Run("identity", func(t *testing.T) {
		macFixture(t, "bad.app", "0.2.0", 2)
		for _, plist := range [][]byte{nil, []byte("fake"), infoPlist("0.2.1", 2), infoPlist("0.2.0", 3)} {
			writeApp(t, "bad.app", map[string][]byte{"Contents/Info.plist": plist})
			if err := run([]string{"-app", "bad.app", "-version", "0.2.0", "-build", "2"}, io.Discard); err == nil || !strings.Contains(err.Error(), "Info.plist") {
				t.Fatal("accepted mismatched plist")
			}
		}
	})
}

func TestReleaseAtomicWindowsOnly(t *testing.T) {
	t.Chdir(t.TempDir())
	args := func(build int) []string {
		return []string{"-windows-only", "-win-amd64", "x.exe", "-version", "0.2.0", "-build", strconv.Itoa(build), "-out", "release"}
	}
	x := windowsPE(t, pe.IMAGE_FILE_MACHINE_AMD64, 2)
	writeFixture(t, "x.exe", x)
	if err := run(args(2), io.Discard); err != nil {
		t.Fatal(err)
	}
	writeApp(t, "dist/OliverACCTS.app", map[string][]byte{"Contents/Info.plist": []byte("stale")})
	m, err := previous("release")
	if err != nil || m.MacOS != nil || m.Windows.AMD64 == nil || m.Windows.ARM64 != nil {
		t.Fatalf("Windows only: %+v %v", m, err)
	}
	read := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join("release", name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	before := read(update.ManifestFile)
	if err := run(args(2), io.Discard); err != nil {
		t.Fatal(err)
	}
	assertOld := func() {
		t.Helper()
		if !bytes.Equal(before, read(update.ManifestFile)) || !bytes.Equal(x, read(m.Windows.AMD64.Filename)) {
			t.Fatal("published snapshot changed")
		}
	}
	assertOld()
	for _, tc := range []struct {
		build int
		data  []byte
		extra []string
	}{
		{2, append(bytes.Clone(x), 1), nil},
		{1, windowsPE(t, pe.IMAGE_FILE_MACHINE_AMD64, 1), nil},
		{3, windowsPE(t, pe.IMAGE_FILE_MACHINE_AMD64, 3), []string{"-win-arm64", "absent.exe"}},
		{3, windowsPE(t, pe.IMAGE_FILE_MACHINE_AMD64, 3), []string{"-notes", strings.Repeat("x", update.MaxManifestBytes)}},
		{3, windowsPE(t, pe.IMAGE_FILE_MACHINE_AMD64, 3), []string{"-app", "stale.app"}},
	} {
		writeFixture(t, "x.exe", tc.data)
		if err := run(append(args(tc.build), tc.extra...), io.Discard); err == nil {
			t.Fatalf("accepted build %d", tc.build)
		}
		assertOld()
	}
	y := windowsPE(t, pe.IMAGE_FILE_MACHINE_AMD64, 3)
	writeFixture(t, "x.exe", y)
	name := update.ArtifactPrefix("0.2.0", 3, sha256Hex(y)) + "-windows-amd64.exe"
	writeFixture(t, filepath.Join("release", name), []byte("collision"))
	if err := run(args(3), io.Discard); err == nil || string(read(name)) != "collision" {
		t.Fatal("overwrote conflicting object")
	}
	assertOld()
	if err := os.Remove(filepath.Join("release", name)); err != nil {
		t.Fatal(err)
	}
	if err := run(args(3), io.Discard); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(x, read(m.Windows.AMD64.Filename)) || !bytes.Equal(y, read(name)) {
		t.Fatal("missing generation")
	}
}

func TestReleaseConcurrentPromotion(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "release")
	start := make(chan struct{})
	const count = 6
	done := make(chan error, count)
	for i := 1; i <= count; i++ {
		src := filepath.Join(dir, fmt.Sprintf("%d.exe", i))
		writeFixture(t, src, windowsPE(t, pe.IMAGE_FILE_MACHINE_AMD64, i))
		go func() {
			<-start
			err := run([]string{"-windows-only", "-version", "0.2.0", "-build", strconv.Itoa(i), "-win-amd64", src, "-out", out}, io.Discard)
			if i < count && err != nil && strings.Contains(err.Error(), "拒绝回退") {
				err = nil
			}
			done <- err
		}()
	}
	close(start)
	for range count {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	m, err := previous(out)
	if err != nil || m == nil || m.Build != count {
		t.Fatalf("concurrent publication rolled back: %+v %v", m, err)
	}
}

func TestReleaseGzipNeverReplaced(t *testing.T) {
	dir := t.TempDir()
	data := randBytes(123, 8192)
	f := bundleFile{data: data, sum: sha256Hex(data)}
	sum, n, err := storeGz(dir, f)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "files", sum+".gz")
	if hash, size, err := update.HashFile(path); err != nil || hash != sum || size != n {
		t.Fatalf("gzip identity: %s %d %v", hash, size, err)
	}
	if _, _, err := storeGz(dir, f); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, path, []byte("conflict"))
	if _, _, err := storeGz(dir, f); err == nil {
		t.Fatal("overwrote conflicting gzip")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "conflict" {
		t.Fatalf("object changed: %v", err)
	}
}
