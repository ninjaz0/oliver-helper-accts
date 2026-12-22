// Package update implements the hosted desktop-client release manifest, a
// pure-Go binary delta format and the incremental bundle update planner shared
// by the Control Plane (release hosting), the release builder CLI and the
// macOS helper (self-updater).
package update

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"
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

// ArtifactPrefix encodes '+' as '_' (which is never present in SemVer).
// The caller supplies a validated version and full SHA-256.
func ArtifactPrefix(version string, build int, digest string) string {
	return fmt.Sprintf("OliverACCTS-%s-b%d-%.12s", strings.ReplaceAll(version, "+", "_"), build, digest)
}

// ValidateForPublish adds producer constraints without imposing them on old
// manifests or the empty probe used by readers. MinVersion is advisory.
func (m *ReleaseManifest) ValidateForPublish() error {
	if err := m.Validate(); err != nil {
		return err
	}
	if !IsSemVer(m.Version) || m.Build <= 0 {
		return invalidf("需要 SemVer 和正整数构建号")
	}
	if m.MinVersion != "" && (!IsSemVer(m.MinVersion) || CompareVersions(m.MinVersion, m.Version) > 0) {
		return invalidf("最低版本无效: %q", m.MinVersion)
	}
	if _, err := time.Parse(time.RFC3339, m.PublishedAt); err != nil {
		return invalidf("发布时间无效")
	}
	if m.Windows == nil && m.MacOS == nil && m.DMG == nil {
		return invalidf("没有发布制品")
	}
	if a := m.DMG; a != nil && (a.Filename != ArtifactPrefix(m.Version, m.Build, a.SHA256)+".dmg" || a.URL != "/downloads/"+a.Filename) {
		return invalidf("DMG 名称或地址无效")
	}
	if w := m.Windows; w != nil {
		if w.AMD64 == nil && w.ARM64 == nil || m.Build > 65535 {
			return invalidf("Windows 制品为空或构建号超过 65535")
		}
		for arch, a := range map[string]*WindowsArtifact{"amd64": w.AMD64, "arm64": w.ARM64} {
			if a != nil && (a.Filename != ArtifactPrefix(m.Version, m.Build, a.SHA256)+"-windows-"+arch+path.Ext(a.Filename) || a.URL != "/downloads/"+a.Filename) {
				return invalidf("Windows %s 名称或地址无效", arch)
			}
		}
	}
	if m.MacOS == nil {
		return nil
	}
	files := map[string]FileArtifact{}
	for _, f := range m.MacOS.Files {
		if f.GzURL != "/downloads/files/"+f.GzSHA256+".gz" || f.Size > MaxDeltaTarget || f.GzSize > MaxDeltaTarget {
			return invalidf("文件地址或大小无效: %s", f.Path)
		}
		files[f.Path] = f
	}
	for _, p := range []string{"Contents/Info.plist", "Contents/MacOS/OliverACCTS", "Contents/Helpers/accts-agent"} {
		if f := files[p]; f.Size == 0 || p != "Contents/Info.plist" && f.Mode&0100 == 0 {
			return invalidf("缺少有效的应用文件: %s", p)
		}
	}
	for _, d := range m.MacOS.Deltas {
		name := path.Base(d.PatchURL)
		_, validSource := parseSemVer(d.FromVersion)
		if !validSource || CompareVersions(d.FromVersion, m.Version) >= 0 ||
			d.TargetSHA256 != files[d.Path].SHA256 || d.PatchSize > MaxDeltaTarget ||
			!IsSafeArtifactName(name) || !strings.HasSuffix(name, "-"+d.PatchSHA256[:12]+".oad") ||
			d.PatchURL != "/downloads/deltas/"+name {
			return invalidf("增量与发布版本不匹配: %s", d.Path)
		}
	}
	return nil
}

// MarshalForPublish checks the exact bytes that will become manifest.json.
func (m *ReleaseManifest) MarshalForPublish() ([]byte, error) {
	if err := m.ValidateForPublish(); err != nil {
		return nil, err
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	raw = append(raw, '\n')
	if len(raw) > MaxManifestBytes {
		return nil, invalidf("manifest.json 为 %d 字节，超过 %d 字节上限", len(raw), MaxManifestBytes)
	}
	return raw, nil
}

// ReleaseObject is a byte-for-byte download referenced by a validated manifest.
type ReleaseObject struct {
	Name, SHA256 string
	Size         int64
}

// Objects enumerates hosted objects. Legacy installers may use latest aliases
// in URL, but Filename always identifies their on-disk object.
func (m *ReleaseManifest) Objects() []ReleaseObject {
	var objects []ReleaseObject
	if a := m.DMG; a != nil {
		objects = append(objects, ReleaseObject{a.Filename, a.SHA256, a.Size})
	}
	if w := m.Windows; w != nil {
		for _, a := range []*WindowsArtifact{w.AMD64, w.ARM64} {
			if a != nil {
				objects = append(objects, ReleaseObject{a.Filename, a.SHA256, a.Size})
			}
		}
	}
	if m.MacOS != nil {
		for _, a := range m.MacOS.Files {
			objects = append(objects, ReleaseObject{strings.TrimPrefix(a.GzURL, "/downloads/"), a.GzSHA256, a.GzSize})
		}
		for _, a := range m.MacOS.Deltas {
			objects = append(objects, ReleaseObject{strings.TrimPrefix(a.PatchURL, "/downloads/"), a.PatchSHA256, a.PatchSize})
		}
	}
	return objects
}
