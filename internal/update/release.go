package update

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// A client installs a release by itself only if somebody who holds a release
// key has signed the description of it. The server passes the signed bytes on
// and cannot change them, so whoever controls the server can hold an update
// back but cannot make a client run something else.

const (
	Product         = "oliver-accts"
	releaseFormat   = "oliver-accts-release-v1"
	signaturePrefix = releaseFormat + "\n"
	// MaxReleaseBytes limits a signed description, MaxReleaseTotal all files of
	// one platform together.
	MaxReleaseBytes = 4 << 20
	MaxReleaseTotal = 512 << 20
	maxReleaseFiles = 512
)

// WindowsProgram is the only file of the Windows application.
const WindowsProgram = "OliverACCTS.exe"

// Release describes everything a client needs to update itself to one build.
type Release struct {
	Product     string `json:"product"`
	Version     string `json:"version"`
	Build       int    `json:"build"`
	PublishedAt string `json:"publishedAt"`
	Notes       string `json:"notes,omitempty"`
	// MinBuild is the oldest build that may go to this one directly. Older ones
	// have to be installed by hand.
	MinBuild int                       `json:"minBuild,omitempty"`
	MacOS    *BundleRelease            `json:"macos,omitempty"`
	Windows  map[string]*BundleRelease `json:"windows,omitempty"` // amd64, arm64
}

// Files returns what to install on a platform, or nil.
func (r *Release) Files(goos, goarch string) *BundleRelease {
	switch goos {
	case "darwin":
		return r.MacOS
	case "windows":
		// The program for x64 runs on ARM64 as well, but the other way round it does not.
		if b := r.Windows[goarch]; b != nil || goarch != "arm64" {
			return b
		}
		return r.Windows["amd64"]
	}
	return nil
}

// Validate checks that the description is complete and all its paths are safe.
func (r *Release) Validate() error {
	if r.Product != Product {
		return invalidf("不是本产品的发布信息: %q", r.Product)
	}
	if !IsSemVer(r.Version) || r.Build <= 0 || r.Build > 65535 {
		return invalidf("版本或构建号无效")
	}
	if r.MinBuild < 0 || r.MinBuild > r.Build {
		return invalidf("最低可升级版本无效")
	}
	if _, err := time.Parse(time.RFC3339, r.PublishedAt); err != nil {
		return invalidf("发布时间无效")
	}
	if r.MacOS == nil && len(r.Windows) == 0 {
		return invalidf("没有可安装的文件")
	}
	if r.MacOS != nil {
		if err := r.MacOS.validate(r.Version); err != nil {
			return err
		}
		for _, p := range []string{"Contents/MacOS/OliverACCTS", "Contents/Helpers/accts-agent"} {
			if !slices.ContainsFunc(r.MacOS.Files, func(f FileArtifact) bool { return f.Path == p && f.Size > 0 && f.Mode&0100 != 0 }) {
				return invalidf("缺少有效的应用文件: %s", p)
			}
		}
		for _, p := range []string{"Contents/Info.plist", "Contents/_CodeSignature/CodeResources"} {
			if !slices.ContainsFunc(r.MacOS.Files, func(f FileArtifact) bool { return f.Path == p && f.Size > 0 }) {
				return invalidf("缺少有效的应用文件: %s", p)
			}
		}
	}
	for arch, b := range r.Windows {
		if arch != "amd64" && arch != "arm64" || b == nil {
			return invalidf("未知的 Windows 架构: %q", arch)
		}
		if err := b.validate(r.Version); err != nil {
			return err
		}
		if len(b.Files) != 1 || b.Files[0].Path != WindowsProgram || b.Files[0].Size == 0 {
			return invalidf("Windows %s 必须只包含 %s", arch, WindowsProgram)
		}
	}
	return nil
}

func (b *BundleRelease) validate(version string) error {
	if err := (&ReleaseManifest{Version: version, MacOS: b}).Validate(); err != nil {
		return err
	}
	if len(b.Files) == 0 || len(b.Files) > maxReleaseFiles || len(b.Deltas) > 64*maxReleaseFiles {
		return invalidf("文件数量无效")
	}
	targets := map[string]string{}
	var total int64
	for _, f := range b.Files {
		if f.Size > MaxDeltaTarget || f.GzSize > MaxDeltaTarget || f.GzURL != "/downloads/files/"+f.GzSHA256+".gz" {
			return invalidf("文件地址或大小无效: %s", f.Path)
		}
		total += f.Size
		targets[f.Path] = f.SHA256
	}
	if total > MaxReleaseTotal {
		return invalidf("文件总大小超限")
	}
	for _, d := range b.Deltas {
		name, ok := strings.CutPrefix(d.PatchURL, "/downloads/deltas/")
		if !ok || !IsSafeArtifactName(name) || d.TargetSHA256 != targets[d.Path] || d.PatchSize > MaxDeltaTarget {
			return invalidf("增量条目无效: %q", d.Path)
		}
	}
	return nil
}

// Objects lists the hosted files that this release refers to.
func (r *Release) Objects() []ReleaseObject {
	seen := map[string]bool{}
	var out []ReleaseObject
	for _, b := range append([]*BundleRelease{r.MacOS}, r.Windows["amd64"], r.Windows["arm64"]) {
		if b == nil {
			continue
		}
		for _, o := range (&ReleaseManifest{MacOS: b}).Objects() {
			if !seen[o.Name] {
				seen[o.Name] = true
				out = append(out, o)
			}
		}
	}
	return out
}

// ReleaseKey is the public half of a release key.
type ReleaseKey struct {
	Name   string
	Public ed25519.PublicKey
}

// ID names a key by its content, so that a signature cannot point to another one.
func (k ReleaseKey) ID() string {
	s := sha256.Sum256(k.Public)
	return hex.EncodeToString(s[:8])
}

func (k ReleaseKey) String() string {
	return k.Name + " " + base64.StdEncoding.EncodeToString(k.Public)
}

// The keys that this program trusts. There are none in the source until the
// owner of the product has made them, see docs/auto-update/keys.md.
//
//go:embed release_keys.txt
var releaseKeys string

var builtinKeys, builtinErr = ParseReleaseKeys(releaseKeys)

// BuiltinKeys returns the keys compiled into this program. Without any, a client
// never installs an update by itself.
func BuiltinKeys() []ReleaseKey { return slices.Clone(builtinKeys) }

// ErrNoReleaseKeys stops a build for users that could never be updated.
var ErrNoReleaseKeys = errors.New("internal/update/release_keys.txt 需要 main 和 backup 两把不同的发布公钥，见 docs/auto-update/keys.md")

// CheckBuiltinKeys tells whether this source tree may be built for users.
func CheckBuiltinKeys() error { return checkKeys(builtinKeys, builtinErr) }

func checkKeys(keys []ReleaseKey, err error) error {
	if err != nil {
		return err
	}
	if len(keys) != 2 || keys[0].Name != "main" || keys[1].Name != "backup" {
		return ErrNoReleaseKeys
	}
	return nil
}

// ParseReleaseKeys reads lines of a name and a public key. Lines that start with
// # are comments.
func ParseReleaseKeys(text string) ([]ReleaseKey, error) {
	var keys []ReleaseKey
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, errors.New("发布公钥格式无效")
		}
		raw, err := base64.StdEncoding.Strict().DecodeString(fields[1])
		if err != nil || len(raw) != ed25519.PublicKeySize || bytes.Equal(raw, make([]byte, len(raw))) {
			return nil, fmt.Errorf("发布公钥 %s 无效", fields[0])
		}
		for _, k := range keys {
			if k.Name == fields[0] || bytes.Equal(k.Public, raw) {
				return nil, fmt.Errorf("发布公钥 %s 重复", fields[0])
			}
		}
		keys = append(keys, ReleaseKey{fields[0], raw})
	}
	return keys, nil
}

type releaseSignature struct {
	Key       string `json:"key"`
	Signature []byte `json:"signature"`
}

type signedRelease struct {
	Format     string             `json:"format"`
	Payload    []byte             `json:"payload"`
	Signatures []releaseSignature `json:"signatures"`
}

// SignRelease wraps the exact bytes of a description together with a signature.
func SignRelease(payload []byte, key ed25519.PrivateKey) ([]byte, error) {
	if _, err := decodeRelease(payload); err != nil {
		return nil, err
	}
	pub, ok := key.Public().(ed25519.PublicKey)
	if !ok || len(key) != ed25519.PrivateKeySize {
		return nil, errors.New("发布私钥无效")
	}
	sig := ed25519.Sign(key, append([]byte(signaturePrefix), payload...))
	raw, err := json.Marshal(signedRelease{releaseFormat, payload, []releaseSignature{{ReleaseKey{Public: pub}.ID(), sig}}})
	if err == nil && len(raw) > MaxReleaseBytes {
		err = invalidf("发布信息过大")
	}
	return raw, err
}

// ErrUntrustedRelease means that none of the keys has signed the release.
var ErrUntrustedRelease = errors.New("更新的发布签名无效，已拒绝安装")

// OpenRelease returns the description only if one of the keys has signed it.
// Nothing in raw is used before that.
func OpenRelease(raw []byte, keys []ReleaseKey) (*Release, error) {
	if len(raw) > MaxReleaseBytes {
		return nil, invalidf("发布信息过大")
	}
	var s signedRelease
	if json.Unmarshal(raw, &s) != nil || s.Format != releaseFormat || len(s.Signatures) == 0 || len(s.Signatures) > 8 {
		return nil, ErrUntrustedRelease
	}
	message := append([]byte(signaturePrefix), s.Payload...)
	for _, sig := range s.Signatures {
		for _, k := range keys {
			if len(k.Public) == ed25519.PublicKeySize && k.ID() == sig.Key && ed25519.Verify(k.Public, message, sig.Signature) {
				return decodeRelease(s.Payload)
			}
		}
	}
	return nil, ErrUntrustedRelease
}

func decodeRelease(payload []byte) (*Release, error) {
	var r Release
	if json.Unmarshal(payload, &r) != nil {
		return nil, invalidf("发布信息格式无效")
	}
	if err := r.Validate(); err != nil {
		return nil, err
	}
	return &r, nil
}

// PlanFiles chooses for each file whether to keep the installed one, to patch it
// or to download it.
func PlanFiles(installed string, b *BundleRelease) (UpdatePlan, error) {
	return PlanBundleUpdate(installed, ReleaseManifest{Version: "0.0.0", MacOS: b})
}
