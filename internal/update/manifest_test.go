package update

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
)

func TestWindowsManifest(t *testing.T) {
	good := WindowsArtifact{Filename: "OliverACCTS-0.2.0-windows-amd64.zip", URL: "/downloads/OliverACCTS-0.2.0-windows-amd64.zip", SHA256: sum([]byte("zip")), Size: 3}
	for _, win := range []*WindowsRelease{nil, {AMD64: &good}, {ARM64: &good}, {AMD64: &good, ARM64: &good}} {
		m := ReleaseManifest{Version: "0.2.0", Windows: win}
		if err := m.Validate(); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(m)
		if err != nil || strings.Contains(string(raw), `"windows"`) != (win != nil) {
			t.Fatalf("unexpected JSON: %s (%v)", raw, err)
		}
	}

	for _, change := range []func(*WindowsArtifact){
		func(a *WindowsArtifact) { a.Filename = "../bad.zip" },
		func(a *WindowsArtifact) { a.Filename = ".hidden.exe" },
		func(a *WindowsArtifact) { a.Filename = "bad..msi" },
		func(a *WindowsArtifact) { a.SHA256 = "not-a-digest" },
		func(a *WindowsArtifact) { a.Size = 0 },
		func(a *WindowsArtifact) { a.URL = "  " },
		func(a *WindowsArtifact) { a.URL = "/downloads/latest-windows-amd64" },
	} {
		bad := good
		change(&bad)
		for _, win := range []*WindowsRelease{{AMD64: &bad, ARM64: &good}, {ARM64: &bad, AMD64: &good}} {
			m := ReleaseManifest{Version: "0.2.0", Windows: win}
			if err := m.Validate(); !errors.Is(err, ErrInvalidManifest) {
				t.Fatalf("accepted %+v: %v", bad, err)
			}
		}
	}
}

func TestManifestPublishLimits(t *testing.T) {
	m := ReleaseManifest{Version: "1.2.3", Build: 2, PublishedAt: "2026-01-01T00:00:00Z"}
	if m.Validate() != nil || m.ValidateForPublish() == nil {
		t.Fatal("empty reader probe must not be publishable")
	}
	name := ArtifactPrefix(m.Version, m.Build, sum(nil)) + ".dmg"
	m.DMG = &DMGArtifact{Filename: name, URL: "/downloads/" + name, SHA256: sum(nil), Size: 1}
	for _, v := range []string{"1.2.4", "1.2", "01.0.0", "1.2.3-rc.01"} {
		m.MinVersion = v
		if m.ValidateForPublish() == nil {
			t.Fatalf("accepted minVersion %q", v)
		}
	}
	m.MinVersion = m.Version
	m.Notes = "<>&"
	base, err := m.MarshalForPublish()
	if err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{MaxManifestBytes - 1, MaxManifestBytes, MaxManifestBytes + 1} {
		m.Notes = "<>&" + strings.Repeat("x", size-len(base))
		raw, err := m.MarshalForPublish()
		if size > MaxManifestBytes {
			if err == nil || !strings.Contains(err.Error(), strconv.Itoa(size)) {
				t.Fatalf("expected measured size, got %v", err)
			}
		} else if err != nil || len(raw) != size || raw[size-1] != '\n' {
			t.Fatalf("size %d: got %d, %v", size, len(raw), err)
		}
	}
}
