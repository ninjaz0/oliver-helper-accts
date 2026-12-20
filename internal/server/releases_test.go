package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

func hexSum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestReleaseHostingEndpoints(t *testing.T) {
	f := newGatewayFixture(t, nil)
	base := t.TempDir()
	dir := filepath.Join(base, "releases")
	for _, d := range []string{dir, filepath.Join(dir, "files"), filepath.Join(dir, "deltas")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f.releasesDir = dir
	h := f.Handler()

	do := func(method, target string, hdr map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, target, nil)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	// 1. Nothing published yet.
	if w := do("GET", "/api/releases/latest", nil); w.Code != 404 || !strings.Contains(w.Body.String(), "暂无可下载的客户端版本") {
		t.Fatalf("missing manifest: %d %s", w.Code, w.Body.String())
	}
	if w := do("GET", "/downloads/latest.dmg", nil); w.Code != 404 {
		t.Fatalf("latest.dmg without release: %d", w.Code)
	}

	// 2. Publish a release.
	dmg := []byte(strings.Repeat("DMG-BYTES-", 1000))
	blob := []byte("gzip-blob")
	blobName := hexSum([]byte("file-content")) + ".gz"
	patch := []byte("OAD1-patch")
	_ = os.WriteFile(filepath.Join(dir, "OliverACCTS-1.3.0.dmg"), dmg, 0o644)
	_ = os.WriteFile(filepath.Join(dir, "files", blobName), blob, 0o644)
	_ = os.WriteFile(filepath.Join(dir, "deltas", "1.2.0-1.3.0-abcd1234.oad"), patch, 0o644)
	secret := []byte("TOP-SECRET")
	_ = os.WriteFile(filepath.Join(dir, ".hidden.dmg"), secret, 0o644)
	_ = os.WriteFile(filepath.Join(base, "outside.dmg"), secret, 0o644)
	if err := os.Symlink(filepath.Join(base, "outside.dmg"), filepath.Join(dir, "escape.dmg")); err != nil {
		t.Fatal(err)
	}
	m := update.ReleaseManifest{
		Version: "1.3.0", Build: 130, PublishedAt: "2026-12-20T00:00:00Z", Notes: "界面重设计",
		DMG: &update.DMGArtifact{Filename: "OliverACCTS-1.3.0.dmg", URL: "/downloads/latest.dmg", SHA256: hexSum(dmg), Size: int64(len(dmg))},
		MacOS: &update.BundleRelease{Files: []update.FileArtifact{{
			Path: "Contents/Info.plist", SHA256: hexSum([]byte("file-content")), Size: 12, Mode: 0o644,
			GzURL: "/downloads/files/" + blobName, GzSHA256: hexSum(blob), GzSize: int64(len(blob)),
		}}},
	}
	raw, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(dir, update.ManifestFile), raw, 0o644); err != nil {
		t.Fatal(err)
	}

	w := do("GET", "/api/releases/latest", nil)
	var got update.ReleaseManifest
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Version != "1.3.0" || got.DMG.SHA256 != hexSum(dmg) {
		t.Fatalf("latest manifest: %d %s", w.Code, w.Body.String())
	}
	if w.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("manifest Cache-Control = %q", w.Header().Get("Cache-Control"))
	}

	// 3. latest.dmg: attachment with versioned filename, Range support.
	w = do("GET", "/downloads/latest.dmg", nil)
	if w.Code != 200 || !bytesEqual(w.Body.Bytes(), dmg) {
		t.Fatalf("latest.dmg: %d len=%d", w.Code, w.Body.Len())
	}
	if cd := w.Header().Get("Content-Disposition"); cd != `attachment; filename="OliverACCTS-1.3.0.dmg"` {
		t.Fatalf("Content-Disposition = %q", cd)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/x-apple-diskimage" {
		t.Fatalf("dmg Content-Type = %q", ct)
	}
	if w = do("GET", "/downloads/latest.dmg", map[string]string{"Range": "bytes=0-9"}); w.Code != http.StatusPartialContent || w.Body.String() != "DMG-BYTES-" {
		t.Fatalf("range request: %d %q", w.Code, w.Body.String())
	}

	// 4. Content-addressed artifacts.
	w = do("GET", "/downloads/files/"+blobName, nil)
	if w.Code != 200 || w.Body.String() != string(blob) || w.Header().Get("Content-Type") != "application/gzip" || !strings.Contains(w.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("files blob: %d %q %v", w.Code, w.Body.String(), w.Header())
	}
	if w = do("GET", "/downloads/deltas/1.2.0-1.3.0-abcd1234.oad", nil); w.Code != 200 || w.Body.String() != string(patch) {
		t.Fatalf("delta: %d", w.Code)
	}
	if w = do("HEAD", "/downloads/OliverACCTS-1.3.0.dmg", nil); w.Code != 200 || w.Header().Get("Content-Length") != "10000" {
		t.Fatalf("HEAD dmg: %d %v", w.Code, w.Header())
	}

	// 5. Traversal, hidden files, symlink escapes and unexpected shapes never leak.
	for _, p := range []string{
		"/downloads/manifest.json",
		"/downloads/.hidden.dmg",
		"/downloads/escape.dmg",
		"/downloads/files/../manifest.json",
		"/downloads/%2e%2e/outside.dmg",
		"/downloads/..%2foutside.dmg",
		"/downloads/files/not-a-hash.gz",
		"/downloads/files/" + blobName + "/x",
		"/downloads/deltas/../../outside.dmg",
		"/downloads/other/thing.oad",
		"/downloads/",
	} {
		w := do("GET", p, nil)
		if w.Code == 200 || strings.Contains(w.Body.String(), "TOP-SECRET") {
			t.Fatalf("%s must be rejected, got %d %q", p, w.Code, w.Body.String())
		}
	}

	// 6. A broken manifest is treated as "no release".
	_ = os.WriteFile(filepath.Join(dir, update.ManifestFile), []byte(`{"version":"1.3.0","macos":{"files":[{"path":"../x"}]}}`), 0o644)
	if w := do("GET", "/api/releases/latest", nil); w.Code != 404 {
		t.Fatalf("invalid manifest must 404, got %d", w.Code)
	}
}

func bytesEqual(a, b []byte) bool { return string(a) == string(b) }
