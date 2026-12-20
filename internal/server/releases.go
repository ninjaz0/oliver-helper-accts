package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

const noReleaseMsg = "暂无可下载的客户端版本"

// registerReleaseRoutes exposes the published desktop client release: the
// public manifest and release artifacts (installers, archives, gzipped bundle
// files, binary deltas) served read-only from ReleasesDir.
func (s *Server) registerReleaseRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/releases/latest", s.handleReleaseLatest)
	mux.HandleFunc("GET /downloads/latest.dmg", s.handleLatestDMG)
	mux.HandleFunc("GET /downloads/latest-windows-amd64", s.handleLatestWindows("amd64"))
	mux.HandleFunc("GET /downloads/latest-windows-arm64", s.handleLatestWindows("arm64"))
	mux.HandleFunc("GET /downloads/{subpath...}", s.handleDownload)
}

// loadRelease reads and validates <ReleasesDir>/manifest.json.
func (s *Server) loadRelease() (update.ReleaseManifest, error) {
	var m update.ReleaseManifest
	if s.releasesDir == "" {
		return m, fs.ErrNotExist
	}
	root, err := os.OpenRoot(s.releasesDir)
	if err != nil {
		return m, err
	}
	defer root.Close()
	f, err := root.Open(update.ManifestFile)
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
	return m, nil
}

func (s *Server) handleReleaseLatest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-cache")
	m, err := s.loadRelease()
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			logReleaseErr(err)
		}
		writeErr(w, http.StatusNotFound, noReleaseMsg)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) handleLatestDMG(w http.ResponseWriter, r *http.Request) {
	m, err := s.loadRelease()
	if err != nil || m.DMG == nil {
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			logReleaseErr(err)
		}
		writeErr(w, http.StatusNotFound, noReleaseMsg)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="OliverACCTS-%s.dmg"`, sanitizeVersion(m.Version)))
	s.serveReleaseFile(w, r, m.DMG.Filename)
}

func (s *Server) handleLatestWindows(arch string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		m, err := s.loadRelease()
		if err != nil || m.Windows == nil {
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				logReleaseErr(err)
			}
			writeErr(w, http.StatusNotFound, noReleaseMsg)
			return
		}
		a := m.Windows.AMD64
		if arch == "arm64" {
			a = m.Windows.ARM64
		}
		if a == nil {
			writeErr(w, http.StatusNotFound, noReleaseMsg)
			return
		}
		s.serveReleaseFile(w, r, a.Filename)
	}
}

// handleDownload serves only the artifact shapes the release builder emits.
func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	rel := r.PathValue("subpath")
	name, ok := allowedReleasePath(rel)
	if !ok {
		writeErr(w, http.StatusNotFound, "文件不存在")
		return
	}
	if strings.HasPrefix(name, "files/") || strings.HasPrefix(name, "deltas/") {
		// Content-addressed or version-pinned: safe to cache forever.
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	s.serveReleaseFile(w, r, name)
}

func allowedReleasePath(rel string) (string, bool) {
	if rel == "" || strings.ContainsAny(rel, "\\\x00") || path.Clean(rel) != rel || strings.HasPrefix(rel, "/") {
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

func (s *Server) serveReleaseFile(w http.ResponseWriter, r *http.Request, name string) {
	if s.releasesDir == "" {
		writeErr(w, http.StatusNotFound, "文件不存在")
		return
	}
	root, err := os.OpenRoot(s.releasesDir)
	if err != nil {
		writeErr(w, http.StatusNotFound, "文件不存在")
		return
	}
	defer root.Close()
	// os.Root refuses "..", absolute paths and symlinks escaping the directory.
	f, err := root.Open(name)
	if err != nil {
		writeErr(w, http.StatusNotFound, "文件不存在")
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		writeErr(w, http.StatusNotFound, "文件不存在")
		return
	}
	if update.IsWindowsArtifactName(name) {
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, name))
	}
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
	http.ServeContent(w, r, "", fi.ModTime(), f)
}

func sanitizeVersion(v string) string {
	var b strings.Builder
	for _, r := range v {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '.' || r == '-' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "latest"
	}
	return b.String()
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
