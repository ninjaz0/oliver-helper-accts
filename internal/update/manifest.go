// Package update implements the hosted desktop-client release manifest, a
// pure-Go binary delta format and the incremental bundle update planner shared
// by the Control Plane (release hosting), the release builder CLI and the
// macOS helper (self-updater).
package update

import (
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"strings"
)

// ManifestFile is the manifest file name inside a releases directory.
const ManifestFile = "manifest.json"

// MaxManifestBytes caps how much manifest JSON clients and the server accept.
const MaxManifestBytes = 4 << 20

// ReleaseManifest describes the latest published desktop client release.
type ReleaseManifest struct {
	Version     string          `json:"version"`     // SemVer e.g. "1.3.0"
	Build       int             `json:"build"`       // Monotonic int e.g. 130
	PublishedAt string          `json:"publishedAt"` // RFC3339
	Notes       string          `json:"notes"`       // Short plain-text changelog
	MinVersion  string          `json:"minVersion,omitempty"`
	DMG         *DMGArtifact    `json:"dmg,omitempty"`
	MacOS       *BundleRelease  `json:"macos,omitempty"` // Universal signed .app files + deltas
	Windows     *WindowsRelease `json:"windows,omitempty"`
}

// DMGArtifact is the full installer disk image.
type DMGArtifact struct {
	Filename string `json:"filename"`
	URL      string `json:"url"`
	SHA256   string `json:"sha256"`
	Size     int64  `json:"size"`
}

// WindowsRelease offers full downloads for each supported architecture.
type WindowsRelease struct {
	AMD64 *WindowsArtifact `json:"amd64,omitempty"`
	ARM64 *WindowsArtifact `json:"arm64,omitempty"`
}

// WindowsArtifact is a ZIP archive, executable or MSI installer.
type WindowsArtifact struct {
	Filename string `json:"filename"`
	URL      string `json:"url"`
	SHA256   string `json:"sha256"`
	Size     int64  `json:"size"`
}

// IsWindowsArtifactName restricts public Windows downloads to top-level files.
func IsWindowsArtifactName(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".zip", ".exe", ".msi":
		return isSafeBaseName(name) && !strings.Contains(name, "..")
	}
	return false
}

// BundleRelease lists every file of the signed .app bundle plus binary deltas
// from previously published versions.
type BundleRelease struct {
	Files  []FileArtifact  `json:"files"`
	Deltas []DeltaArtifact `json:"deltas,omitempty"`
}

// FileArtifact is one regular file inside OliverACCTS.app.
type FileArtifact struct {
	Path     string `json:"path"`     // relative inside OliverACCTS.app, e.g. "Contents/MacOS/OliverACCTS"
	SHA256   string `json:"sha256"`   // uncompressed target SHA-256
	Size     int64  `json:"size"`     // uncompressed size
	Mode     uint32 `json:"mode"`     // e.g. 0755 or 0644
	GzURL    string `json:"gzUrl"`    // e.g. "/downloads/files/<sha256>.gz"
	GzSHA256 string `json:"gzSha256"` // compressed blob SHA-256
	GzSize   int64  `json:"gzSize"`
}

// DeltaArtifact patches one file from a known source revision to the target.
type DeltaArtifact struct {
	FromVersion  string `json:"fromVersion"`
	Path         string `json:"path"`         // relative inside OliverACCTS.app
	SourceSHA256 string `json:"sourceSha256"` // expected local file SHA-256
	TargetSHA256 string `json:"targetSha256"` // expected output SHA-256
	PatchURL     string `json:"patchUrl"`     // e.g. "/downloads/deltas/<id>.oad"
	PatchSHA256  string `json:"patchSha256"`
	PatchSize    int64  `json:"patchSize"`
}

// ErrInvalidManifest marks a structurally unsafe or inconsistent manifest.
var ErrInvalidManifest = errors.New("invalid release manifest")

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidManifest, fmt.Sprintf(format, args...))
}

// IsSHA256Hex reports whether s is a lowercase 64-char hex SHA-256 digest.
func IsSHA256Hex(s string) bool {
	if len(s) != 64 || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// ValidateBundlePath rejects anything but a clean, relative, forward-slash
// path below the bundle root: no "..", no absolute paths, no empty or hidden
// traversal components, no backslashes or NUL bytes.
func ValidateBundlePath(p string) error {
	if p == "" || len(p) > 1024 {
		return invalidf("文件路径为空或过长")
	}
	if strings.ContainsAny(p, "\\\x00") || strings.HasPrefix(p, "/") {
		return invalidf("文件路径不安全: %q", p)
	}
	if path.Clean(p) != p {
		return invalidf("文件路径未规范化: %q", p)
	}
	for _, part := range strings.Split(p, "/") {
		if part == "" || part == "." || part == ".." {
			return invalidf("文件路径不安全: %q", p)
		}
	}
	return nil
}

// NormalizeMode keeps only permission bits and falls back to 0644.
func NormalizeMode(m uint32) uint32 {
	m &= 0o777
	if m == 0 {
		return 0o644
	}
	return m
}

// Validate checks the manifest is internally consistent and path-safe.
func (m *ReleaseManifest) Validate() error {
	if m == nil {
		return invalidf("manifest 为空")
	}
	if _, ok := parseSemVer(m.Version); !ok {
		return invalidf("版本号无效: %q", m.Version)
	}
	if m.Build < 0 {
		return invalidf("构建号无效")
	}
	if m.DMG != nil {
		if !IsSHA256Hex(m.DMG.SHA256) || m.DMG.Size <= 0 || !isSafeBaseName(m.DMG.Filename) {
			return invalidf("安装包信息无效")
		}
	}
	if m.Windows != nil {
		for _, a := range []*WindowsArtifact{m.Windows.AMD64, m.Windows.ARM64} {
			if a != nil && (!IsWindowsArtifactName(a.Filename) || !IsSHA256Hex(a.SHA256) || a.Size <= 0 || strings.TrimSpace(a.URL) == "") {
				return invalidf("Windows 安装包信息无效: %q", a.Filename)
			}
		}
	}
	if m.MacOS == nil {
		return nil
	}
	files := make(map[string]FileArtifact, len(m.MacOS.Files))
	for _, f := range m.MacOS.Files {
		if err := ValidateBundlePath(f.Path); err != nil {
			return err
		}
		if _, dup := files[f.Path]; dup {
			return invalidf("文件路径重复: %q", f.Path)
		}
		if !IsSHA256Hex(f.SHA256) || !IsSHA256Hex(f.GzSHA256) || f.Size < 0 || f.GzSize <= 0 || strings.TrimSpace(f.GzURL) == "" {
			return invalidf("文件条目无效: %q", f.Path)
		}
		files[f.Path] = f
	}
	// A file may not also be a directory prefix of another file.
	for p := range files {
		for dir := path.Dir(p); dir != "."; dir = path.Dir(dir) {
			if _, clash := files[dir]; clash {
				return invalidf("文件与目录路径冲突: %q", dir)
			}
		}
	}
	for _, d := range m.MacOS.Deltas {
		if err := ValidateBundlePath(d.Path); err != nil {
			return err
		}
		if !IsSHA256Hex(d.SourceSHA256) || !IsSHA256Hex(d.TargetSHA256) || !IsSHA256Hex(d.PatchSHA256) || d.PatchSize <= 0 || strings.TrimSpace(d.PatchURL) == "" {
			return invalidf("增量条目无效: %q", d.Path)
		}
	}
	return nil
}

func isSafeBaseName(name string) bool {
	if name == "" || len(name) > 255 || strings.HasPrefix(name, ".") {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

// IsSafeArtifactName reports whether name is a plain file name made only of
// [A-Za-z0-9._-] that does not start with a dot.
func IsSafeArtifactName(name string) bool { return isSafeBaseName(name) }
