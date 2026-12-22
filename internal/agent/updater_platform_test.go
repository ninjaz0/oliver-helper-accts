package agent

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

func TestCheckUpdateForPlatform(t *testing.T) {
	digest := sha256Hex([]byte("fixture"))
	dmg := &update.DMGArtifact{Filename: "mac.dmg", SHA256: digest, Size: 100}
	x64 := &update.WindowsArtifact{Filename: "x64.zip", URL: "/downloads/x64.zip", SHA256: digest, Size: 200}
	arm := &update.WindowsArtifact{Filename: "arm.exe", URL: "/downloads/arm.exe", SHA256: digest, Size: 300}
	both := &update.WindowsRelease{AMD64: x64, ARM64: arm}
	for _, tc := range []struct {
		name, os, arch, version string
		mac                     *update.DMGArtifact
		win                     *update.WindowsRelease
		url                     string
		size                    int64
		available               bool
	}{
		{"Mac ignores Windows", "darwin", "arm64", "0.1.1", dmg, both, "/downloads/mac.dmg", 100, true},
		{"unsupported", "linux", "amd64", "0.1.1", dmg, both, "", 0, false},
		{"x64", "windows", "amd64", "0.1.0", dmg, both, x64.URL, 200, true},
		{"ARM64", "windows", "arm64", "0.1.1", dmg, both, arm.URL, 300, true},
		{"ARM64 fallback", "windows", "arm64", "0.1.1", nil, &update.WindowsRelease{AMD64: x64}, x64.URL, 200, true},
		{"x64 cannot run ARM64", "windows", "amd64", "0.1.1", dmg, &update.WindowsRelease{ARM64: arm}, "", 0, false},
		{"already current", "windows", "amd64", "0.2.0", dmg, both, x64.URL, 200, false},
		{"Mac only", "windows", "arm64", "0.1.1", dmg, nil, "", 0, false},
		{"Windows only", "darwin", "arm64", "0.1.1", nil, both, "", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := update.ReleaseManifest{Version: "0.2.0", Build: 2, DMG: tc.mac, Windows: tc.win}
			c := updateTestCore(t, m)
			r, err := c.checkUpdateForPlatform(t.Context(), updateParams{CurrentVersion: tc.version, CurrentBuild: 2}, tc.os, tc.arch)
			wantURL := tc.url
			if wantURL != "" {
				wantURL = c.cfg.ServerURL + wantURL
			}
			if err != nil || r.DownloadURL != wantURL || r.Available != tc.available || r.DownloadBytes != tc.size || r.FullDMGBytes != tc.size || r.IsIncremental || r.CanSelfUpdate {
				t.Fatalf("result %+v, err %v", r, err)
			}
			if tc.os == "windows" && tc.available && r.BlockReason != windowsUpdateReason {
				t.Fatalf("reason %q", r.BlockReason)
			}
		})
	}
	untrusted := *x64
	untrusted.URL = "https://elsewhere.invalid/downloads/x64.zip"
	c := updateTestCore(t, update.ReleaseManifest{Version: "0.2.0", Windows: &update.WindowsRelease{AMD64: &untrusted}})
	if r, err := c.checkUpdateForPlatform(t.Context(), updateParams{}, "windows", "amd64"); err == nil || r.DownloadURL != "" || r.Available {
		t.Fatalf("cross-origin download: %+v %v", r, err)
	}
}

func updateTestCore(t *testing.T, m update.ReleaseManifest) *Core {
	t.Helper()
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/releases/latest" {
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(m)
	}))
	t.Cleanup(ts.Close)
	return &Core{cfg: UIConfig{ServerURL: ts.URL}, UpdateHTTPClient: ts.Client()}
}

func TestWindowsApplyRequiresManualDownload(t *testing.T) {
	c := &Core{}
	if _, err := c.applyUpdateForPlatform(t.Context(), json.RawMessage(`{}`), "windows"); err == nil || err.Error() != windowsUpdateReason {
		t.Fatalf("apply: %v", err)
	}
}
