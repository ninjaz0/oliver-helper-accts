// Command accts-release turns a built OliverACCTS.app (+ optional DMG and Windows downloads) into a
// hostable release directory for the Control Plane:
//
//	<out>/manifest.json
//	<out>/OliverACCTS-<version>-b<build>-<hash>.dmg
//	<out>/OliverACCTS-<version>-b<build>-<hash>-windows-<arch>.<zip|exe|msi>
//	<out>/files/<sha256>.gz                    every bundle file, gzipped
//	<out>/deltas/<from>-<to>-<hash>.oad        binary deltas from older bundles
//
// Run against the destination release directory to enforce publication ordering.
package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "accts-release:", err)
		os.Exit(1)
	}
}

type options struct {
	windowsOnly, selfUpdate                                         bool
	winAMD64, winARM64                                              string
	app, dmg, version, notes, out, prevDir, publishedAt, minVersion string
	build, minBuild                                                 int
}

func run(args []string, stdout io.Writer) error {
	fsFlags := flag.NewFlagSet("accts-release", flag.ContinueOnError)
	var o options
	validate := fsFlags.Bool("check-version", false, "仅校验发行版本号")
	fsFlags.BoolVar(&o.windowsOnly, "windows-only", false, "replace latest with Windows downloads only (omit macOS)")
	fsFlags.StringVar(&o.app, "app", "", "built, signed bundle (default dist/OliverACCTS.app)")
	fsFlags.StringVar(&o.dmg, "dmg", "", "installer disk image (optional)")
	fsFlags.StringVar(&o.winAMD64, "win-amd64", "", "optional Windows x64 download (.zip, .exe or .msi)")
	fsFlags.StringVar(&o.winARM64, "win-arm64", "", "optional Windows ARM64 download (.zip, .exe or .msi)")
	fsFlags.StringVar(&o.version, "version", "", "SemVer of this build, e.g. 1.3.0 (required)")
	fsFlags.IntVar(&o.build, "build", 0, "monotonic build number, e.g. 130 (required)")
	fsFlags.StringVar(&o.notes, "notes", "", "short plain-text release notes")
	fsFlags.StringVar(&o.out, "out", "dist/release", "output release directory")
	fsFlags.StringVar(&o.prevDir, "prev-dir", "", "optional dir with <oldVersion>/OliverACCTS.app and <oldVersion>/windows-<arch>/OliverACCTS.exe to diff against")
	fsFlags.StringVar(&o.publishedAt, "published-at", "", "RFC3339 publish time (default: now)")
	fsFlags.StringVar(&o.minVersion, "min-version", "", "advisory minimum supported SemVer (does not block updates)")
	fsFlags.BoolVar(&o.selfUpdate, "self-update", false, "also write release-<build>.json for accts-sign, from which clients update themselves")
	fsFlags.IntVar(&o.minBuild, "min-build", 0, "oldest build that may update itself directly to this one (with -self-update)")
	if err := fsFlags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fsFlags.NArg() != 0 {
		return errors.New("不接受位置参数")
	}
	if *validate {
		if !update.IsSemVer(o.version) {
			return errors.New("发行版本号无效")
		}
		return nil
	}
	if o.windowsOnly {
		if o.app != "" || o.dmg != "" || o.prevDir != "" && !o.selfUpdate || o.winAMD64 == "" && o.winARM64 == "" {
			return errors.New("-windows-only 需要 Windows 制品，不能指定 -app、-dmg 或 -prev-dir")
		}
	} else if o.app == "" {
		o.app = "dist/OliverACCTS.app"
	}
	return build(o, stdout)
}

type bundleFile struct {
	rel  string
	mode uint32
	data []byte
	sum  string
}

// readBundle loads every regular file of an .app bundle (skipping .DS_Store).
// Symlinks are rejected: the updater only reconstructs regular files.
func readBundle(app string) (map[string]bundleFile, error) {
	fi, err := os.Stat(app)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() || !strings.HasSuffix(app, ".app") {
		return nil, fmt.Errorf("%s 不是 .app 应用包", app)
	}
	files := map[string]bundleFile{}
	err = filepath.WalkDir(app, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Name() == ".DS_Store" {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(app, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.Type()&fs.ModeSymlink != 0 || !d.Type().IsRegular() {
			return fmt.Errorf("不支持非普通文件 %s（请勿在应用包中使用符号链接）", rel)
		}
		if err := update.ValidateBundlePath(rel); err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Size() > update.MaxDeltaTarget {
			return fmt.Errorf("%s 超过单文件更新限制", rel)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		s := sha256.Sum256(data)
		mode := update.NormalizeMode(uint32(info.Mode().Perm()))
		files[rel] = bundleFile{rel: rel, mode: mode, data: data, sum: hex.EncodeToString(s[:])}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("%s 中没有文件", app)
	}
	return files, nil
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// writeAtomic writes data via a temp file + link so a half-written artifact
// is never served.
func writeAtomic(p string, data []byte, mode os.FileMode) error {
	return writeAtomicFrom(p, bytes.NewReader(data), int64(len(data)), mode)
}

func writeAtomicFrom(p string, src io.Reader, size int64, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := io.CopyN(tmp, src, size); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), mode); err != nil {
		return err
	}
	if err := os.Link(tmp.Name(), p); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return err
		}
		a, _, err := update.HashFile(tmp.Name())
		if err != nil {
			return err
		}
		b, _, err := update.HashFile(p)
		if err != nil {
			return err
		}
		if a != b {
			return fmt.Errorf("拒绝覆盖不同内容: %s", p)
		}
	}
	return nil
}

func stageInstaller(stage string, m update.ReleaseManifest, arch, src string, files map[string]bundleFile) (*update.WindowsArtifact, error) {
	if src == "" {
		return nil, nil
	}
	ext := strings.ToLower(filepath.Ext(src))
	if arch != "" && !update.IsWindowsArtifactName("installer"+ext) {
		return nil, fmt.Errorf("-win-%s 仅支持 .zip、.exe 或 .msi 文件", arch)
	}
	fi, err := os.Stat(src)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Size() == 0 {
		return nil, fmt.Errorf("%s 需要非空的普通文件", src)
	}
	f, err := os.Open(src)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	tmp := filepath.Join(stage, ".installer"+ext)
	h := sha256.New()
	if err := writeAtomicFrom(tmp, io.TeeReader(f, h), fi.Size(), 0644); err != nil {
		return nil, err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	name := update.ArtifactPrefix(m.Version, m.Build, sum)
	if arch == "" {
		name += ".dmg"
		err = verifyDMG(tmp, files)
	} else {
		name += "-windows-" + arch + ext
		err = verifyWindows(tmp, arch, m.Version, m.Build)
	}
	if err != nil {
		return nil, fmt.Errorf("校验 %s: %w", src, err)
	}
	if !update.IsSafeArtifactName(name) {
		return nil, fmt.Errorf("制品名无效: %s", name)
	}
	if err := os.Link(tmp, filepath.Join(stage, name)); err != nil {
		return nil, err
	}
	if err := os.Remove(tmp); err != nil {
		return nil, err
	}
	return &update.WindowsArtifact{Filename: name, URL: "/downloads/" + name, SHA256: sum, Size: fi.Size()}, nil
}

func gzipBytes(b []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	if _, err := zw.Write(b); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// storeGz writes files/<sha>.gz once and returns the stored blob's digest and size.
func storeGz(out string, f bundleFile) (string, int64, error) {
	gz, err := gzipBytes(f.data)
	if err != nil {
		return "", 0, err
	}
	p := filepath.Join(out, "files", sha256Hex(gz)+".gz")
	if err := writeAtomic(p, gz, 0o644); err != nil {
		return "", 0, err
	}
	return sha256Hex(gz), int64(len(gz)), nil
}

func storeFiles(out string, files map[string]bundleFile) ([]update.FileArtifact, error) {
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var list []update.FileArtifact
	for _, p := range paths {
		f := files[p]
		gzSum, gzSize, err := storeGz(out, f)
		if err != nil {
			return nil, fmt.Errorf("压缩 %s 失败: %w", p, err)
		}
		list = append(list, update.FileArtifact{
			Path: p, SHA256: f.sum, Size: int64(len(f.data)), Mode: f.mode,
			GzURL: "/downloads/files/" + gzSum + ".gz", GzSHA256: gzSum, GzSize: gzSize,
		})
	}
	return list, nil
}

func build(o options, stdout io.Writer) error {
	if !update.IsSemVer(o.version) {
		return fmt.Errorf("-version 必须为 SemVer，例如 1.3.0（当前 %q）", o.version)
	}
	if o.build <= 0 {
		return errors.New("-build 必须为正整数")
	}
	if o.minVersion != "" && (!update.IsSemVer(o.minVersion) || update.CompareVersions(o.minVersion, o.version) > 0) {
		return fmt.Errorf("-min-version 必须为不高于 %s 的 SemVer", o.version)
	}
	published := time.Now().UTC().Format(time.RFC3339)
	if o.publishedAt != "" {
		ts, err := time.Parse(time.RFC3339, o.publishedAt)
		if err != nil {
			return fmt.Errorf("-published-at 不是 RFC3339: %w", err)
		}
		published = ts.UTC().Format(time.RFC3339)
	}
	var files map[string]bundleFile
	var err error
	if !o.windowsOnly {
		files, err = readBundle(filepath.Clean(o.app))
		if err != nil {
			return err
		}
		if err := verifyBundle(files, o.version, o.build); err != nil {
			return err
		}
	}
	out, err := filepath.Abs(o.out)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(out), 0755); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(filepath.Dir(out), ".accts-stage-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if o.selfUpdate {
		if err := verifyKeys(o, files); err != nil {
			return err
		}
	}
	if !o.windowsOnly {
		if err := verifySignature(stage, files); err != nil {
			return err
		}
	}
	o.out = stage

	m := update.ReleaseManifest{
		Version:     o.version,
		Build:       o.build,
		PublishedAt: published,
		Notes:       strings.TrimSpace(o.notes),
		MinVersion:  o.minVersion,
	}
	if !o.windowsOnly {
		m.MacOS = &update.BundleRelease{}
	}

	var gzTotal int64
	if m.MacOS != nil {
		if m.MacOS.Files, err = storeFiles(o.out, files); err != nil {
			return err
		}
		for _, f := range m.MacOS.Files {
			gzTotal += f.GzSize
		}
	}

	if o.dmg != "" {
		a, err := stageInstaller(stage, m, "", o.dmg, files)
		if err != nil {
			return err
		}
		m.DMG = (*update.DMGArtifact)(a)
	}

	if o.winAMD64 != "" || o.winARM64 != "" {
		m.Windows = &update.WindowsRelease{}
		m.Windows.AMD64, err = stageInstaller(stage, m, "amd64", o.winAMD64, nil)
		if err != nil {
			return err
		}
		m.Windows.ARM64, err = stageInstaller(stage, m, "arm64", o.winARM64, nil)
		if err != nil {
			return err
		}
	}

	deltaBytes := int64(0)
	if o.prevDir != "" && m.MacOS != nil {
		deltas, total, err := buildDeltas(o, m.Version, "OliverACCTS.app", files, m.MacOS.Files, stdout)
		if err != nil {
			return err
		}
		m.MacOS.Deltas, deltaBytes = deltas, total
	}

	var self *update.Release
	if o.selfUpdate {
		if self, err = describeSelfUpdate(o, m, stdout); err != nil {
			return err
		}
	}
	if err := promote(stage, out, m, self, o.publishedAt == ""); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Oliver ACCTS %s (build %d)\n", m.Version, m.Build)
	fmt.Fprintf(stdout, "  bundle files: %d (%.1f MB gzipped)\n", len(files), float64(gzTotal)/(1<<20))
	if m.DMG != nil {
		fmt.Fprintf(stdout, "  dmg:          %s (%.1f MB)\n", m.DMG.Filename, float64(m.DMG.Size)/(1<<20))
	}
	if m.Windows != nil {
		for _, a := range []*update.WindowsArtifact{m.Windows.AMD64, m.Windows.ARM64} {
			if a != nil {
				fmt.Fprintf(stdout, "  windows:      %s (%.1f MB)\n", a.Filename, float64(a.Size)/(1<<20))
			}
		}
	}
	if m.MacOS != nil {
		fmt.Fprintf(stdout, "  deltas:       %d (%.1f KB)\n", len(m.MacOS.Deltas), float64(deltaBytes)/1024)
	}
	fmt.Fprintf(stdout, "  manifest:     %s\n", filepath.Join(out, update.ManifestFile))
	if self != nil {
		fmt.Fprintf(stdout, "  to be signed: %s\n", filepath.Join(out, selfUpdateFile(self.Build)))
	}
	return nil
}

// buildDeltas diffs every changed file against each <prev-dir>/<ver>/<name>, an
// application for macOS or the program for Windows, and keeps a patch only when
// it is < 85% of the full gzipped file.
func buildDeltas(o options, toVersion, name string, files map[string]bundleFile, stored []update.FileArtifact, stdout io.Writer) ([]update.DeltaArtifact, int64, error) {
	gzSizes := map[string]int64{}
	for _, f := range stored {
		gzSizes[f.Path] = f.GzSize
	}
	entries, err := os.ReadDir(o.prevDir)
	if err != nil {
		return nil, 0, fmt.Errorf("读取 -prev-dir 失败: %w", err)
	}
	var out []update.DeltaArtifact
	var total int64
	seen := map[string]bool{} // path + source sha: one delta per distinct source
	for _, e := range entries {
		from := e.Name()
		if !e.IsDir() || !update.IsSafeArtifactName(strings.ReplaceAll(from, "+", "_")) {
			continue
		}
		if _, ok := parseVersion(from); !ok || update.CompareVersions(from, toVersion) >= 0 {
			continue
		}
		oldApp := filepath.Join(o.prevDir, from, name)
		if _, err := os.Stat(oldApp); err != nil {
			continue
		}
		read := readBundle
		if strings.HasSuffix(name, ".exe") {
			read = readProgram
		}
		old, err := read(oldApp)
		if err != nil {
			return nil, 0, fmt.Errorf("读取旧版本 %s 失败: %w", from, err)
		}
		made := 0
		for p, nf := range files {
			of, ok := old[p]
			if !ok || of.sum == nf.sum || seen[p+"\x00"+of.sum] {
				continue
			}
			patch, err := update.CreateDelta(of.data, nf.data)
			if err != nil {
				return nil, 0, fmt.Errorf("生成 %s 增量失败: %w", p, err)
			}
			if int64(len(patch)) >= gzSizes[p]*85/100 {
				continue
			}
			// Self-check before publishing.
			if got, err := update.ApplyDelta(of.data, patch); err != nil || sha256Hex(got) != nf.sum {
				return nil, 0, fmt.Errorf("增量自检失败 %s: %v", p, err)
			}
			patchSum := sha256Hex(patch)
			name := fmt.Sprintf("%s-%s-%s.oad", strings.ReplaceAll(from, "+", "_"), strings.ReplaceAll(toVersion, "+", "_"), patchSum[:12])
			if err := writeAtomic(filepath.Join(o.out, "deltas", name), patch, 0o644); err != nil {
				return nil, 0, err
			}
			seen[p+"\x00"+of.sum] = true
			out = append(out, update.DeltaArtifact{
				FromVersion: from, Path: p, SourceSHA256: of.sum, TargetSHA256: nf.sum,
				PatchURL: "/downloads/deltas/" + name, PatchSHA256: patchSum, PatchSize: int64(len(patch)),
			})
			total += int64(len(patch))
			made++
		}
		fmt.Fprintf(stdout, "  delta from %s: %d file(s)\n", from, made)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].FromVersion < out[j].FromVersion
	})
	return out, total, nil
}

func parseVersion(v string) (string, bool) {
	probe := update.ReleaseManifest{Version: v}
	if err := probe.Validate(); err != nil {
		return "", false
	}
	return v, true
}
