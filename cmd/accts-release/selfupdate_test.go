package main

import (
	"bytes"
	"crypto/ed25519"
	"debug/buildinfo"
	"debug/pe"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

func TestSelfUpdateDescription(t *testing.T) {
	t.Chdir(t.TempDir())
	exe := func(build int, extra string) []byte {
		return append(append(windowsPE(t, pe.IMAGE_FILE_MACHINE_AMD64, build), randBytes(9, 200<<10)...), extra...)
	}
	args := []string{"-windows-only", "-self-update", "-min-build", "1", "-win-amd64", "x.zip", "-version", "0.2.0", "-build", "2", "-out", "release"}
	writeFixture(t, "x.zip", windowsZip(t, exe(2, "")))

	// The source has no keys, or the program was built without them.
	old := releaseKeys
	defer func() { releaseKeys = old }()
	releaseKeys = func() ([]update.ReleaseKey, error) { return nil, update.ErrNoReleaseKeys }
	if err := run(args, io.Discard); !errors.Is(err, update.ErrNoReleaseKeys) {
		t.Fatal(err)
	}
	var keys []update.ReleaseKey
	text := "# The list begins with a comment.\n"
	for i, name := range []string{"main", "backup"} {
		seed := make([]byte, 32)
		seed[0] = byte(i + 1)
		k := update.ReleaseKey{Name: name, Public: ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)}
		keys = append(keys, k)
		text += k.String() + "\n"
	}
	releaseKeys = func() ([]update.ReleaseKey, error) { return keys, nil }
	if err := run(args, io.Discard); err == nil || !strings.Contains(err.Error(), "公钥") {
		t.Fatal(err)
	}
	if _, err := os.Stat("release/manifest.json"); err == nil {
		t.Fatal("published something that cannot be updated")
	}

	// A plain go build, without what the build script does to Wails.
	writeFixture(t, "x.zip", windowsZip(t, exe(2, text)))
	wails := &debug.Module{Path: "github.com/wailsapp/wails/v3", Version: "v3.1.0"}
	defer func(old func(io.ReaderAt) (*buildinfo.BuildInfo, error)) { readBuildInfo = old }(readBuildInfo)
	readBuildInfo = func(io.ReaderAt) (*buildinfo.BuildInfo, error) {
		return &debug.BuildInfo{Deps: []*debug.Module{{Path: "x"}, wails}}, nil
	}
	if err := run(args, io.Discard); err == nil || !strings.Contains(err.Error(), "build-windows.sh") {
		t.Fatal(err)
	}
	wails.Replace = &debug.Module{Path: "/tmp/x/mod/wails", Version: "(devel)"}

	previous := "prev/0.1.9/windows-amd64"
	if err := os.MkdirAll(previous, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(previous, update.WindowsProgram), exe(1, "older"))
	program := exe(2, text)
	writeFixture(t, "x.zip", windowsZip(t, program))
	args = append(args, "-prev-dir", "prev")
	var out bytes.Buffer
	for range 2 { // a repeated run changes nothing
		if err := run(args, &out); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile("release/release-2.json")
	if err != nil {
		t.Fatal(err)
	}
	var r update.Release
	if err := json.Unmarshal(raw, &r); err != nil || r.Validate() != nil || r.MinBuild != 1 || r.MacOS != nil {
		t.Fatalf("%+v %v", r, err)
	}
	plan, err := update.PlanFiles(previous, r.Windows["amd64"])
	if err != nil || plan.DeltaCount != 1 {
		t.Fatalf("%+v %v", plan, err)
	}
	patch, err := os.ReadFile(filepath.Join("release", "deltas", filepath.Base(plan.Files[0].Delta.PatchURL)))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := update.ApplyDelta(exe(1, "older"), patch); err != nil || !bytes.Equal(got, program) {
		t.Fatal("the patch does not give the new program", err)
	}
	for _, o := range r.Objects() {
		if sum, size, err := update.HashFile(filepath.Join("release", o.Name)); err != nil || sum != o.SHA256 || size != o.Size {
			t.Fatal(o, err)
		}
	}
}

func TestVerifyMacHelperKeys(t *testing.T) {
	old := releaseKeys
	defer func() { releaseKeys = old }()
	k := update.ReleaseKey{Name: "main", Public: ed25519.NewKeyFromSeed(bytes.Repeat([]byte{1}, 32)).Public().(ed25519.PublicKey)}
	releaseKeys = func() ([]update.ReleaseKey, error) { return []update.ReleaseKey{k}, nil }
	files := map[string]bundleFile{
		"Contents/MacOS/OliverACCTS":   {data: []byte(k.String() + "\n")},
		"Contents/Helpers/accts-agent": {data: []byte("helper")},
	}
	if err := verifyKeys(options{}, files); err == nil {
		t.Fatal("accepted a helper without keys")
	}
}
