package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/testutil"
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
	blobName := hexSum(blob) + ".gz"
	patch := []byte("OAD1-patch")
	_ = os.WriteFile(filepath.Join(dir, "OliverACCTS-1.3.0.dmg"), dmg, 0o644)
	_ = os.WriteFile(filepath.Join(dir, "files", blobName), blob, 0o644)
	_ = os.WriteFile(filepath.Join(dir, "deltas", "1.2.0-1.3.0-abcd1234.oad"), patch, 0o644)
	secret := []byte("TOP-SECRET")
	_ = os.WriteFile(filepath.Join(dir, ".hidden.dmg"), secret, 0o644)
	_ = os.WriteFile(filepath.Join(base, "outside.dmg"), secret, 0o644)
	m := update.ReleaseManifest{
		Version: "1.3.0", Build: 130, PublishedAt: "2026-12-20T00:00:00Z", Notes: "界面重设计",
		DMG: &update.DMGArtifact{Filename: "OliverACCTS-1.3.0.dmg", URL: "/downloads/OliverACCTS-1.3.0.dmg", SHA256: hexSum(dmg), Size: int64(len(dmg))},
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

	// 3. Follow the manifest, including for range requests.
	w = do("GET", got.DMG.URL, nil)
	if w.Code != 200 || !bytesEqual(w.Body.Bytes(), dmg) {
		t.Fatalf("installer: %d len=%d", w.Code, w.Body.Len())
	}
	if cd := w.Header().Get("Content-Disposition"); cd != `attachment; filename="OliverACCTS-1.3.0.dmg"` {
		t.Fatalf("Content-Disposition = %q", cd)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/x-apple-diskimage" {
		t.Fatalf("dmg Content-Type = %q", ct)
	}
	if w = do("GET", got.DMG.URL, map[string]string{"Range": "bytes=0-9"}); w.Code != http.StatusPartialContent || w.Body.String() != "DMG-BYTES-" {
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
	t.Run("symlink", func(t *testing.T) {
		testutil.Symlink(t, filepath.Join(base, "outside.dmg"), filepath.Join(dir, "escape.dmg"))
		w := do("GET", "/downloads/escape.dmg", nil)
		if w.Code == 200 || strings.Contains(w.Body.String(), "TOP-SECRET") {
			t.Fatalf("symlink escape: %d %q", w.Code, w.Body.String())
		}
	})
	for _, p := range []string{
		"/downloads/manifest.json",
		"/downloads/.hidden.dmg",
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

	// 6. A broken publication is retryable.
	_ = os.WriteFile(filepath.Join(dir, update.ManifestFile), []byte(`{"version":"1.3.0","macos":{"files":[{"path":"../x"}]}}`), 0o644)
	if w := do("GET", "/api/releases/latest", nil); w.Code != 503 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("invalid manifest must 503, got %d", w.Code)
	}
}

func bytesEqual(a, b []byte) bool { return string(a) == string(b) }

func TestWindowsReleaseDownloads(t *testing.T) {
	s := newGatewayFixture(t, nil)
	dir := t.TempDir()
	s.releasesDir = dir
	h := s.Handler()
	get := func(target, byteRange string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/downloads/"+target, nil)
		if byteRange != "" {
			req.Header.Set("Range", byteRange)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	win := &update.WindowsRelease{}
	publish := func() {
		raw, err := json.Marshal(update.ReleaseManifest{Version: "0.2.0", Windows: win})
		if err != nil {
			t.Fatal(err)
		}
		write(update.ManifestFile, raw)
	}
	for _, tc := range []struct{ arch, ext, mime string }{
		{"amd64", ".zip", "application/zip"},
		{"arm64", ".exe", "application/vnd.microsoft.portable-executable"},
		{"amd64", ".msi", "application/x-msi"},
	} {
		name := "OliverACCTS-0.2.0-windows-" + tc.arch + tc.ext
		data := []byte(tc.arch + tc.ext)
		write(name, data)
		a := &update.WindowsArtifact{Filename: name, URL: "/downloads/" + name, Size: int64(len(data)), SHA256: hexSum(data)}
		if tc.arch == "amd64" {
			win.AMD64 = a
		} else {
			win.ARM64 = a
		}
		publish()
		w := get(name, "")
		if w.Code != 200 || w.Body.String() != string(data) || w.Header().Get("Content-Type") != tc.mime || w.Header().Get("Cache-Control") != "no-cache" || w.Header().Get("Content-Disposition") != `attachment; filename="`+name+`"` {
			t.Fatalf("%s: %d %v %q", name, w.Code, w.Header(), w.Body.String())
		}
		w = get(name, "bytes=1-3")
		if w.Code != 206 || w.Body.String() != string(data[1:4]) || w.Header().Get("Content-Range") != "bytes 1-3/9" {
			t.Fatalf("range %s: %d %v %q", name, w.Code, w.Header(), w.Body.String())
		}
	}
	for _, name := range []string{".hidden.zip", "a..b.exe", "../secret.msi", "files/private.exe", "a\\bad.zip", "test.zip/foo.msi"} {
		if _, ok := allowedReleasePath(name); ok {
			t.Fatalf("allowed %q", name)
		}
	}
	write(".hidden.zip", []byte("hidden"))
	write("a..b.exe", []byte("hidden"))
	for _, target := range []string{".hidden.zip", "a..b.exe", "%2e%2e/secret.msi", "..%2fsecret.exe", "files%2fprivate.zip", "latest-windows-386"} {
		if w := get(target, ""); w.Code != 404 {
			t.Fatalf("%s: %d", target, w.Code)
		}
	}
	win.AMD64.Filename = "manifest.json"
	publish()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/releases/latest", nil))
	if w.Code != 503 {
		t.Fatalf("unsafe manifest filename: %d", w.Code)
	}
}

func TestReleaseDownloadSnapshotsAndErrors(t *testing.T) {
	s := newGatewayFixture(t, nil)
	dir := t.TempDir()
	s.releasesDir = dir
	h := s.Handler()
	check := func(target string, status int, cache string, headers ...string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("GET", target, nil)
		for i := 0; i < len(headers); i += 2 {
			r.Header.Set(headers[i], headers[i+1])
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		got := w.Result().Header
		if w.Code != status || got.Get("Cache-Control") != cache || status >= 400 && (got.Get("Content-Disposition") != "" || strings.Contains(got.Get("Content-Type"), "diskimage")) {
			t.Fatalf("%s: %d %v", target, w.Code, got)
		}
		return w
	}
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	const latest = "/api/releases/latest"

	const immutable = "public, max-age=31536000, immutable"

	check("/downloads/files/"+hexSum(nil)+".gz", 404, "no-store")
	check("/downloads/deltas/absent.oad", 404, "no-store")
	for _, raw := range []string{"{", strings.Repeat(" ", update.MaxManifestBytes+1)} {
		write(update.ManifestFile, []byte(raw))
		check(latest, 503, "no-store")
	}
	publish := func(build int, body string) string {
		sum := hexSum([]byte(body))
		name := update.ArtifactPrefix("1.0.0", build, sum) + ".dmg"
		m := update.ReleaseManifest{Version: "1.0.0", Build: build, DMG: &update.DMGArtifact{Filename: name, URL: "/downloads/" + name, SHA256: sum, Size: int64(len(body))}}
		raw, _ := json.Marshal(m)
		write(update.ManifestFile, raw)
		return name
	}
	first := publish(1, "original")
	for _, url := range []string{latest, "/downloads/" + first} {
		check(url, 503, "no-store")
	}
	write(first, []byte("original"))
	check(latest, 200, "no-cache")
	pinned := "/downloads/" + first
	etag := check(pinned, 200, immutable).Header().Get("ETag")
	check(pinned, 206, immutable, "Range", "bytes=1-2")
	check(pinned, 304, immutable, "If-None-Match", etag)
	check(pinned, 412, "no-store", "If-Match", `"wrong"`)
	check(pinned, 416, "no-store", "Range", "bytes=999-")
	for _, bad := range []string{"short", "modified"} {
		write(first, []byte(bad))
		for _, url := range []string{latest, pinned} {
			check(url, 503, "no-store")
		}
		write(first, []byte("original"))
		check(latest, 200, "no-cache")
	}
	second := publish(2, "next")
	write(second, []byte("next"))
	if check(pinned, 200, immutable).Body.String() != "original" || check("/downloads/"+second, 200, immutable, "If-None-Match", etag).Body.String() != "next" {
		t.Fatal("pinned and latest downloads crossed generations")
	}
	write("latest.dmg", []byte("stale"))
	for _, path := range []string{"/downloads/latest.dmg", "/downloads/latest-windows-arm64", "/downloads/latest-windows-amd64"} {
		check(path, 404, "no-store")
	}
}

// Scale down one minute to exercise many deadline renewals over real TCP.
type slowReleaseWriter struct {
	http.ResponseWriter
	renewals *atomic.Int32
}

func (w slowReleaseWriter) SetWriteDeadline(deadline time.Time) error {
	if time.Until(deadline) > 50*time.Second {
		w.renewals.Add(1)
	}
	return http.NewResponseController(w.ResponseWriter).SetWriteDeadline(time.Now().Add(150 * time.Millisecond))
}
func (w slowReleaseWriter) Write(p []byte) (int, error) {
	time.Sleep(20 * time.Millisecond)
	return w.ResponseWriter.Write(p)
}

// pipeListener serves connections in memory, on the clock of a test bubble.
type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}
func (l *pipeListener) Close() error   { close(l.closed); return nil }
func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

// A proxy in front may take a lot at once and then nothing for minutes, while a
// slow user empties its buffer. That must not end the download, but nobody may
// hold a connection for as long as they like either.
func TestReleaseDownloadLimits(t *testing.T) {
	dir := t.TempDir()
	data := []byte(strings.Repeat("0123456789abcdef", 4<<20/16))
	name := update.ArtifactPrefix("1.0.0", 1, hexSum(data)) + ".dmg"
	if err := os.WriteFile(filepath.Join(dir, name), data, 0644); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name  string
		chunk int // bytes the client takes every pause
		pause time.Duration
		whole bool
		by    time.Duration // when it is over at the latest
	}{
		{"at once", 1 << 20, 0, true, time.Second},
		{"minutes between large pieces", 1 << 20, 3 * time.Minute, true, 17 * time.Minute},
		{"16 KB a second", 16 << 10, time.Second, true, 5 * time.Minute},
		{"1 KB a second", 1 << 10, time.Second, false, 20 * time.Minute},
		{"nothing at all", 0, time.Second, false, 11 * time.Minute},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				mux := http.NewServeMux()
				(&Server{releasesDir: dir}).registerReleaseRoutes(mux)
				l := &pipeListener{make(chan net.Conn), make(chan struct{})}
				// Like the real server.
				srv := &http.Server{Handler: mux, WriteTimeout: time.Minute}
				served := make(chan struct{})
				go func() { defer close(served); _ = srv.Serve(l) }()
				defer func() { srv.Close(); <-served }()
				client, server := net.Pipe()
				defer client.Close()
				l.conns <- server
				began, got := time.Now(), 0
				if _, err := io.WriteString(client, "GET /downloads/"+name+" HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n"); err != nil {
					t.Fatal(err)
				}
				var err error
				buf := make([]byte, max(c.chunk, 1))
				for err == nil && time.Since(began) < 24*time.Hour {
					time.Sleep(c.pause)
					if c.chunk == 0 {
						// The server gives up by itself, which the other end only
						// notices when it reads at last.
						if time.Since(began) < c.by {
							continue
						}
					}
					var n int
					n, err = io.ReadFull(client, buf)
					got += n
				}
				if whole := got > len(data); whole != c.whole || time.Since(began) > c.by+c.pause {
					t.Fatalf("got %d of %d bytes in %v", got, len(data), time.Since(began))
				}
			})
		})
	}
}

func TestReleaseSlowDownloadRenewsWriteDeadline(t *testing.T) {
	s := newGatewayFixture(t, nil)
	s.releasesDir = t.TempDir()
	data := []byte(strings.Repeat("slow", 128<<10))
	name := update.ArtifactPrefix("1.0.0", 1, hexSum(data)) + ".dmg"
	if err := os.WriteFile(filepath.Join(s.releasesDir, name), data, 0644); err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	var renewals atomic.Int32
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(slowReleaseWriter{w, &renewals}, r)
	}))
	ts.Config.WriteTimeout = 150 * time.Millisecond
	ts.Start()
	defer ts.Close()
	res, err := ts.Client().Get(ts.URL + "/downloads/" + name)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil || hexSum(b) != hexSum(data) || renewals.Load() < 3 {
		t.Fatalf("read %d bytes with %d renewals: %v", len(b), renewals.Load(), err)
	}
}
