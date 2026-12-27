package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

const noReleaseMsg = "暂无可下载的客户端版本"

// registerReleaseRoutes exposes the published desktop client release: the
// public manifest and release artifacts (installers, archives, gzipped bundle
// files, binary deltas) served read-only from ReleasesDir.
func (s *Server) registerReleaseRoutes(mux *http.ServeMux) {
	host := &releaseHost{Server: s, verified: make(map[string]*verifiedObject)}
	mux.HandleFunc("GET /api/releases/latest", host.handleReleaseLatest)
	mux.HandleFunc("GET /downloads/{subpath...}", host.handleDownload)
}

// releaseTrust is how long the digest of a file that looks unchanged is used. A
// file can also be damaged on the disk.
const releaseTrust = time.Hour

// verifiedObject is what is known about one file. mu is held while it is being
// hashed, so that everybody else waits for that result.
type verifiedObject struct {
	mu      sync.Mutex
	info    os.FileInfo
	sum     string
	checked time.Time
}

type releaseHost struct {
	*Server
	mu       sync.Mutex
	verified map[string]*verifiedObject
}

func releaseError(w http.ResponseWriter, err error) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Del("Content-Disposition")
	if errors.Is(err, fs.ErrNotExist) {
		writeErr(w, http.StatusNotFound, noReleaseMsg)
		return
	}
	logReleaseErr(err)
	w.Header().Set("Retry-After", "60")
	writeErr(w, http.StatusServiceUnavailable, "客户端发布文件暂时不可用，请稍后重试")
}

func (s *releaseHost) openRoot(w http.ResponseWriter) *os.Root {
	if s.releasesDir == "" {
		releaseError(w, fs.ErrNotExist)
		return nil
	}
	root, err := os.OpenRoot(s.releasesDir)
	if err != nil {
		releaseError(w, err)
		return nil
	}
	return root
}

func openRegular(root *os.Root, name string) (*os.File, error) {
	fi, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", name)
	}
	return root.Open(name)
}

func loadRelease(root *os.Root) (update.ReleaseManifest, error) {
	var m update.ReleaseManifest
	f, err := openRegular(root, update.ManifestFile)
	if err != nil {
		return m, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, update.MaxManifestBytes+1))
	if err != nil {
		return m, err
	}
	if len(raw) > update.MaxManifestBytes {
		return m, errors.New("manifest too large")
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, err
	}
	if err := m.Validate(); err != nil {
		return m, err
	}
	if len(m.Objects()) == 0 {
		return m, errors.New("empty release manifest")
	}
	return m, nil
}

// Check the open descriptor, not a second lookup by pathname. The digest of a
// file is reused while the inode, size and times match, for releaseTrust at
// most. Timestamps are coarse on Linux, so a file changed just before it was
// hashed could change again without a visible difference. Hash it again instead.
func (s *releaseHost) digest(f *os.File, fi os.FileInfo) (string, error) {
	s.mu.Lock()
	known := s.verified[f.Name()]
	if known == nil {
		if len(s.verified) >= 16384 {
			clear(s.verified)
		}
		known = &verifiedObject{}
		s.verified[f.Name()] = known
	}
	s.mu.Unlock()
	known.mu.Lock()
	defer known.mu.Unlock()
	if known.info != nil && os.SameFile(fi, known.info) && fi.Size() == known.info.Size() && fi.ModTime().Equal(known.info.ModTime()) &&
		changedAt(fi).Equal(changedAt(known.info)) && known.checked.Sub(changedAt(fi)) > time.Second && time.Since(known.checked) < releaseTrust {
		return known.sum, nil
	}
	started := time.Now()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", err
	}
	if n != fi.Size() {
		return "", io.ErrUnexpectedEOF
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	known.info, known.sum, known.checked = fi, sum, started
	return sum, nil
}

var installerHash = regexp.MustCompile(`^OliverACCTS-.+-b[0-9]+-([0-9a-f]{12})(?:\.dmg|-windows-(?:amd64|arm64)\.(?:zip|exe|msi))$`)
var deltaHash = regexp.MustCompile(`-([0-9a-f]{12})\.oad$`)

func (s *releaseHost) verify(f *os.File, obj update.ReleaseObject) (os.FileInfo, string, bool, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, "", false, err
	}
	if !fi.Mode().IsRegular() || fi.Size() == 0 || obj.SHA256 != "" && fi.Size() != obj.Size {
		return nil, "", false, fmt.Errorf("wrong size or type: %s", obj.Name)
	}
	sum, err := s.digest(f, fi)
	if err != nil {
		return nil, "", false, err
	}
	if obj.SHA256 != "" && sum != obj.SHA256 {
		return nil, "", false, fmt.Errorf("digest mismatch: %s", obj.Name)
	}
	match := installerHash.FindStringSubmatch(obj.Name)
	if strings.HasPrefix(obj.Name, "deltas/") {
		match = deltaHash.FindStringSubmatch(obj.Name)
	}
	if match != nil && !strings.HasPrefix(sum, match[1]) {
		return nil, "", false, fmt.Errorf("filename digest mismatch: %s", obj.Name)
	}
	immutable := match != nil
	if strings.HasPrefix(obj.Name, "files/") {
		immutable = obj.Name == "files/"+sum+".gz" || obj.SHA256 != ""
		if !immutable {
			return nil, "", false, fmt.Errorf("invalid gzip object: %s", obj.Name)
		}
	}
	return fi, sum, immutable, nil
}

func (s *releaseHost) handleReleaseLatest(w http.ResponseWriter, r *http.Request) {
	root := s.openRoot(w)
	if root == nil {
		return
	}
	defer root.Close()
	m, err := loadRelease(root)
	if err != nil {
		releaseError(w, err)
		return
	}
	for _, obj := range m.Objects() {
		if _, ok := allowedReleasePath(obj.Name); !ok {
			releaseError(w, update.ErrInvalidManifest)
			return
		}
		f, err := openRegular(root, obj.Name)
		if err == nil {
			_, _, _, err = s.verify(f, obj)
			f.Close()
		}
		if err != nil {
			// ENOENT for a referenced object is a broken publication.
			releaseError(w, fmt.Errorf("release object %s: %v", obj.Name, err))
			return
		}
	}
	raw, err := json.Marshal(m)
	if err != nil || len(raw)+1 > update.MaxManifestBytes {
		releaseError(w, update.ErrInvalidManifest)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Write(append(raw, '\n'))
}

func (s *releaseHost) handleDownload(w http.ResponseWriter, r *http.Request) {
	name, ok := allowedReleasePath(r.PathValue("subpath"))
	if !ok {
		releaseError(w, fs.ErrNotExist)
		return
	}
	root := s.openRoot(w)
	if root == nil {
		return
	}
	defer root.Close()
	obj := update.ReleaseObject{Name: name}
	// Historical pinned URLs remain usable after latest moves on.
	if m, err := loadRelease(root); err == nil {
		for _, a := range m.Objects() {
			if a.Name == name {
				obj = a
				break
			}
		}
	}
	s.serveReleaseFile(w, r, root, obj)
}

func allowedReleasePath(rel string) (string, bool) {
	if rel == "" || strings.EqualFold(rel, "latest.dmg") || strings.ContainsAny(rel, "\\\x00") || path.Clean(rel) != rel || strings.HasPrefix(rel, "/") {
		return "", false
	}
	parts := strings.Split(rel, "/")
	for _, p := range parts {
		if !update.IsSafeArtifactName(p) {
			return "", false
		}
	}
	switch {
	case len(parts) == 1 && (strings.HasSuffix(rel, ".dmg") || update.IsWindowsArtifactName(rel)):
	case len(parts) == 2 && parts[0] == "files" && strings.HasSuffix(parts[1], ".gz") && update.IsSHA256Hex(strings.TrimSuffix(parts[1], ".gz")):
	case len(parts) == 2 && parts[0] == "deltas" && strings.HasSuffix(parts[1], ".oad"):
	default:
		return "", false
	}
	return rel, true
}

func (s *releaseHost) serveReleaseFile(w http.ResponseWriter, r *http.Request, root *os.Root, obj update.ReleaseObject) {
	name := obj.Name
	f, err := openRegular(root, name)
	if err != nil {
		if obj.SHA256 != "" {
			err = fmt.Errorf("release object %s: %v", name, err)
		}
		releaseError(w, err)
		return
	}
	defer f.Close()
	fi, sum, immutable, err := s.verify(f, obj)
	if err != nil {
		releaseError(w, err)
		return
	}
	stream := &releaseStream{ResponseWriter: w, controller: http.NewResponseController(w), immutable: immutable,
		until: time.Now().Add(downloadStall + time.Duration(fi.Size()/downloadRate)*time.Second)}
	if update.IsWindowsArtifactName(name) || strings.HasSuffix(name, ".dmg") {
		stream.attachment = name
	}
	w.Header().Set("ETag", `"`+sum+`"`)
	switch strings.ToLower(path.Ext(name)) {
	case ".zip":
		w.Header().Set("Content-Type", "application/zip")
	case ".exe":
		w.Header().Set("Content-Type", "application/vnd.microsoft.portable-executable")
	case ".msi":
		w.Header().Set("Content-Type", "application/x-msi")
	case ".dmg":
		w.Header().Set("Content-Type", "application/x-apple-diskimage")
	case ".gz":
		w.Header().Set("Content-Type", "application/gzip")
	default:
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	http.ServeContent(stream, r, "", fi.ModTime(), f)
}

const (
	// downloadStall is how long one piece may take. The proxy in front reads
	// some megabytes ahead and then nothing until a slow user has taken most of
	// them, so this is far more than the limit of the other requests.
	downloadStall = 10 * time.Minute
	// downloadRate, in bytes per second, is the slowest download that may go on
	// to its end. Nobody can hold a connection longer than that takes.
	downloadRate = 8 << 10
)

// ServeContent decides the status (including 304, 412 and 416). Commit
// download headers only once that decision has been made.
type releaseStream struct {
	http.ResponseWriter
	controller *http.ResponseController
	immutable  bool
	attachment string
	until      time.Time // the end of the whole download
	sent       int64
}

func (w *releaseStream) WriteHeader(code int) {
	h := w.Header()
	switch code {
	case http.StatusOK, http.StatusPartialContent, http.StatusNotModified:
		h.Set("Cache-Control", "no-cache")
		if w.immutable {
			h.Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		if w.attachment != "" {
			h.Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, w.attachment))
		}
	default:
		h.Set("Cache-Control", "no-store")
		h.Del("Content-Disposition")
		h.Del("ETag")
		h.Del("Content-Type")
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *releaseStream) Write(p []byte) (int, error) {
	// Wrapping Write also prevents a ReaderFrom fast path from bypassing
	// deadline renewal. Unsupported writers retain their existing timeout.
	deadline := time.Now().Add(downloadStall)
	if deadline.After(w.until) {
		deadline = w.until
	}
	if err := w.controller.SetWriteDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return 0, err
	}
	n, err := w.ResponseWriter.Write(p)
	w.sent += int64(n)
	if err != nil {
		log.Printf("release download interrupted after %d bytes: %v", w.sent, err)
	}
	return n, err
}

var lastReleaseLog atomic.Int64

func logReleaseErr(err error) {
	// Rate-limit: a broken manifest should not flood the log on every poll.
	now := time.Now().Unix()
	if prev := lastReleaseLog.Load(); now-prev < 60 || !lastReleaseLog.CompareAndSwap(prev, now) {
		return
	}
	log.Printf("release manifest unavailable: %v", err)
}
