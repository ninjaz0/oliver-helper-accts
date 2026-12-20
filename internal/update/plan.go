package update

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type semVer struct {
	major, minor, patch int
	pre                 string
}

// parseSemVer accepts "MAJOR[.MINOR[.PATCH]][-pre][+build]" with an optional "v" prefix.
func parseSemVer(v string) (semVer, bool) {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexByte(v, '+'); i >= 0 {
		v = v[:i]
	}
	var sv semVer
	if i := strings.IndexByte(v, '-'); i >= 0 {
		sv.pre = v[i+1:]
		v = v[:i]
		if sv.pre == "" {
			return semVer{}, false
		}
	}
	parts := strings.Split(v, ".")
	if len(parts) == 0 || len(parts) > 3 {
		return semVer{}, false
	}
	nums := [3]int{}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || p == "" {
			return semVer{}, false
		}
		nums[i] = n
	}
	sv.major, sv.minor, sv.patch = nums[0], nums[1], nums[2]
	return sv, true
}

// CompareVersions returns -1, 0 or 1. Unparseable versions sort lowest; a
// pre-release sorts below the same release ("1.3.0-beta" < "1.3.0").
func CompareVersions(a, b string) int {
	va, oka := parseSemVer(a)
	vb, okb := parseSemVer(b)
	switch {
	case !oka && !okb:
		return 0
	case !oka:
		return -1
	case !okb:
		return 1
	}
	for _, d := range [3][2]int{{va.major, vb.major}, {va.minor, vb.minor}, {va.patch, vb.patch}} {
		if d[0] != d[1] {
			if d[0] < d[1] {
				return -1
			}
			return 1
		}
	}
	switch {
	case va.pre == vb.pre:
		return 0
	case va.pre == "":
		return 1
	case vb.pre == "":
		return -1
	case va.pre < vb.pre:
		return -1
	default:
		return 1
	}
}

// IsNewer reports whether rel supersedes the running client: a higher SemVer,
// or the same SemVer with a higher build number.
func IsNewer(curVersion string, curBuild int, rel ReleaseManifest) bool {
	if _, ok := parseSemVer(rel.Version); !ok {
		return false
	}
	switch CompareVersions(rel.Version, curVersion) {
	case 1:
		return true
	case 0:
		return rel.Build > curBuild
	default:
		return false
	}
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
