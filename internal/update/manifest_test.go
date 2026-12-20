package update

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestWindowsManifest(t *testing.T) {
	good := WindowsArtifact{Filename: "OliverACCTS-0.2.0-windows-amd64.zip", URL: "/downloads/latest-windows-amd64", SHA256: sum([]byte("zip")), Size: 3}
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
