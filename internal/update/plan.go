package update

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

type semVer struct {
	core [3]string
	pre  []string
}

func numeric(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

func identifiers(s string, pre bool) bool {
	for id := range strings.SplitSeq(s, ".") {
		if id == "" || (pre && len(id) > 1 && id[0] == '0' && numeric(id)) {
			return false
		}
		for _, c := range id {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

// IsSemVer checks a canonical SemVer 2.0 release identity. Only readers support
// legacy v prefixes, abbreviated cores and leading zeros.
func IsSemVer(v string) bool {
	_, ok := parseVersion(v, true)
	return ok
}

func parseSemVer(v string) (semVer, bool) {
	return parseVersion(strings.TrimPrefix(strings.TrimSpace(v), "v"), false)
}

func parseVersion(v string, strict bool) (semVer, bool) {
	var sv semVer
	v, meta, hasMeta := strings.Cut(v, "+")
	if hasMeta && !identifiers(meta, false) {
		return sv, false
	}
	v, pre, hasPre := strings.Cut(v, "-")
	if hasPre {
		// The original publisher accepted empty dot segments and underscores.
		if !identifiers(pre, strict) && (strict || pre == "" || !IsSafeArtifactName(v+"-"+pre)) {
			return sv, false
		}
		sv.pre = strings.Split(pre, ".")
	}
	parts := strings.Split(v, ".")
	if len(parts) > 3 || strict && len(parts) != 3 {
		return sv, false
	}
	for i, p := range parts {
		if !numeric(p) || strict && len(p) > 1 && p[0] == '0' {
			return sv, false
		}
		sv.core[i] = strings.TrimLeft(p, "0")
	}
	return sv, true
}

// Avoid machine integer limits for arbitrarily long SemVer numbers.
func compareNumber(a, b string) int {
	if d := cmp.Compare(len(a), len(b)); d != 0 {
		return d
	}
	return strings.Compare(a, b)
}

// CompareVersions compares SemVer precedence, ignoring build metadata.
// Unparseable versions sort lowest.
func CompareVersions(a, b string) int {
	va, oka := parseSemVer(a)
	vb, okb := parseSemVer(b)
	if !oka && !okb {
		return 0
	}
	if !oka {
		return -1
	}
	if !okb {
		return 1
	}
	for i, x := range va.core {
		if d := compareNumber(x, vb.core[i]); d != 0 {
			return d
		}
	}
	if va.pre == nil || vb.pre == nil {
		return cmp.Compare(len(vb.pre), len(va.pre))
	}
	for i := 0; i < min(len(va.pre), len(vb.pre)); i++ {
		x, y := va.pre[i], vb.pre[i]
		switch nx, ny := numeric(x), numeric(y); {
		case nx && ny:
			if d := compareNumber(strings.TrimLeft(x, "0"), strings.TrimLeft(y, "0")); d != 0 {
				return d
			}
		case nx:
			return -1
		case ny:
			return 1
		default:
			if d := strings.Compare(x, y); d != 0 {
				return d
			}
		}
	}
	return cmp.Compare(len(va.pre), len(vb.pre))
}

// CompareReleases breaks equal SemVer precedence by the separate build number.
func CompareReleases(a, b ReleaseManifest) int {
	if d := CompareVersions(a.Version, b.Version); d != 0 {
		return d
	}
	return cmp.Compare(a.Build, b.Build)
}

// IsNewer reports whether rel supersedes the running client.
func IsNewer(curVersion string, curBuild int, rel ReleaseManifest) bool {
	_, ok := parseSemVer(rel.Version)
	return ok && CompareReleases(rel, ReleaseManifest{Version: curVersion, Build: curBuild}) > 0
}

// File update strategies chosen by PlanBundleUpdate.
const (
	ActionUnchanged = "unchanged"
	ActionDelta     = "delta"
	ActionFull      = "full"
)

// PlannedFile is the chosen strategy for one target bundle file.
type PlannedFile struct {
	File          FileArtifact
	Action        string
	Delta         *DeltaArtifact // set when Action == ActionDelta
	LocalSHA256   string         // "" when the file is missing or unreadable
	DownloadBytes int64
}

// UpdatePlan is the full incremental update plan for an installed bundle.
type UpdatePlan struct {
	Files          []PlannedFile
	DownloadBytes  int64
	FullDMGBytes   int64
	UnchangedCount int
	DeltaCount     int
	FullFileCount  int
	IsIncremental  bool
}

// ErrNoBundleRelease means the manifest carries no self-update file list.
var ErrNoBundleRelease = errors.New("该版本未提供应用内更新文件，请下载安装包更新")

// SafeJoin resolves rel below root without following symlinks: every path
// component below root must be a real directory and the leaf, if present, a
// regular file. It returns the joined path and whether the leaf exists.
func SafeJoin(root, rel string) (string, bool, error) {
	if err := ValidateBundlePath(rel); err != nil {
		return "", false, err
	}
	parts := strings.Split(rel, "/")
	cur := root
	for i, part := range parts {
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			return filepath.Join(root, filepath.FromSlash(rel)), false, nil
		}
		if err != nil {
			return "", false, err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", false, fmt.Errorf("拒绝跟随符号链接: %s", rel)
		}
		last := i == len(parts)-1
		if !last && !fi.IsDir() {
			return "", false, fmt.Errorf("路径组件不是目录: %s", rel)
		}
		if last && !fi.Mode().IsRegular() {
			return "", false, fmt.Errorf("不是普通文件: %s", rel)
		}
	}
	return cur, true, nil
}

// HashFile returns the lowercase hex SHA-256 of a file.
func HashFile(p string) (string, int64, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// PlanBundleUpdate inspects the installed bundle and chooses, per target file:
// reuse the identical local copy, apply the smallest matching binary delta, or
// download the full gzipped file.
func PlanBundleUpdate(installedAppPath string, manifest ReleaseManifest) (UpdatePlan, error) {
	if err := manifest.Validate(); err != nil {
		return UpdatePlan{}, err
	}
	if manifest.MacOS == nil || len(manifest.MacOS.Files) == 0 {
		return UpdatePlan{}, ErrNoBundleRelease
	}
	deltasByPath := map[string][]DeltaArtifact{}
	for _, d := range manifest.MacOS.Deltas {
		deltasByPath[d.Path] = append(deltasByPath[d.Path], d)
	}

	var plan UpdatePlan
	var gzTotal int64
	for _, f := range manifest.MacOS.Files {
		gzTotal += f.GzSize
		pf := PlannedFile{File: f, Action: ActionFull, DownloadBytes: f.GzSize}
		if installedAppPath != "" {
			if p, ok, err := SafeJoin(installedAppPath, f.Path); err == nil && ok {
				if sum, _, err := HashFile(p); err == nil {
					pf.LocalSHA256 = sum
				}
			}
		}
		switch {
		case pf.LocalSHA256 != "" && pf.LocalSHA256 == f.SHA256:
			pf.Action, pf.DownloadBytes = ActionUnchanged, 0
		case pf.LocalSHA256 != "":
			var best *DeltaArtifact
			for i := range deltasByPath[f.Path] {
				d := &deltasByPath[f.Path][i]
				if d.SourceSHA256 == pf.LocalSHA256 && d.TargetSHA256 == f.SHA256 && d.PatchSize < f.GzSize &&
					(best == nil || d.PatchSize < best.PatchSize) {
					best = d
				}
			}
			if best != nil {
				d := *best
				pf.Action, pf.Delta, pf.DownloadBytes = ActionDelta, &d, d.PatchSize
			}
		}
		switch pf.Action {
		case ActionUnchanged:
			plan.UnchangedCount++
		case ActionDelta:
			plan.DeltaCount++
		default:
			plan.FullFileCount++
		}
		plan.DownloadBytes += pf.DownloadBytes
		plan.Files = append(plan.Files, pf)
	}
	plan.FullDMGBytes = gzTotal
	if manifest.DMG != nil && manifest.DMG.Size > 0 {
		plan.FullDMGBytes = manifest.DMG.Size
	}
	plan.IsIncremental = plan.DownloadBytes < plan.FullDMGBytes || plan.UnchangedCount > 0 || plan.DeltaCount > 0
	return plan, nil
}
