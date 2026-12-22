package agent

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

// UpdateCheckResult is returned by the check_update IPC method.
type UpdateCheckResult struct {
	CheckedAt      string `json:"checkedAt,omitempty"`
	CheckStatus    string `json:"checkStatus,omitempty"`
	Available      bool   `json:"available"`
	CurrentVersion string `json:"currentVersion"`
	CurrentBuild   int    `json:"currentBuild"`
	LatestVersion  string `json:"latestVersion"`
	LatestBuild    int    `json:"latestBuild"`
	PublishedAt    string `json:"publishedAt"`
	Notes          string `json:"notes"`
	IsIncremental  bool   `json:"isIncremental"`
	DownloadBytes  int64  `json:"downloadBytes"`
	FullDMGBytes   int64  `json:"fullDmgBytes"`
	UnchangedFiles int    `json:"unchangedFiles"`
	DeltaFiles     int    `json:"deltaFiles"`
	FullFiles      int    `json:"fullFiles"`
	CanSelfUpdate  bool   `json:"canSelfUpdate"`
	BlockReason    string `json:"blockReason,omitempty"`
	DownloadURL    string `json:"downloadUrl,omitempty"` // manual installer or archive
}

// UpdateProgress is pushed as the "update_progress" IPC event.
type UpdateProgress struct {
	Stage   string  `json:"stage"` // checking | downloading | verifying | installing | relaunching | failed
	Percent float64 `json:"percent"`
	Detail  string  `json:"detail"`
}

type updateParams struct {
	AppPath        string `json:"appPath"`
	CurrentVersion string `json:"currentVersion"`
	CurrentBuild   int    `json:"currentBuild"`
	HostPID        int    `json:"hostPid"`
}

const (
	windowsUpdateReason = "Windows 版本请点击下载安装包更新"
	maxUpdateFileBytes  = update.MaxDeltaTarget
	updateFetchTimeout  = 10 * time.Minute
)

// selfUpdateBlockReason explains, in user-facing Chinese, why an installed
// bundle cannot be replaced in place ("" when it can).
func selfUpdateBlockReason(appPath string) string {
	p := strings.TrimSpace(appPath)
	if p == "" {
		return "未检测到应用安装位置，请下载安装包更新"
	}
	if !filepath.IsAbs(p) || !strings.HasSuffix(p, ".app") {
		return "当前运行方式不支持应用内更新，请下载安装包更新"
	}
	p = filepath.Clean(p)
	if strings.HasPrefix(p, "/Volumes/") || strings.Contains(p, "/AppTranslocation/") {
		return "请先将应用拖入「应用程序」文件夹后再更新"
	}
	fi, err := os.Lstat(p)
	if err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return "应用安装位置无效，请下载安装包更新"
	}
	probe, err := os.CreateTemp(filepath.Dir(p), ".oliver-accts-write-test-*")
	if err != nil {
		return "没有权限写入应用所在文件夹，请下载安装包手动更新"
	}
	probe.Close()
	_ = os.Remove(probe.Name())
	return ""
}

func (c *Core) updateClient() (*http.Client, *url.URL, error) {
	c.mu.Lock()
	if c.unconfirmedServer {
		c.mu.Unlock()
		return nil, nil, errors.New("请先确认更新服务器")
	}
	srvURL := strings.TrimRight(strings.TrimSpace(c.cfg.ServerURL), "/")
	caPath, insecure := c.cfg.CAPath, c.cfg.InsecureLocal
	c.mu.Unlock()

	base, err := ValidateServerURL(srvURL, insecure)
	if err != nil {
		return nil, nil, err
	}
	if c.UpdateHTTPClient != nil {
		return c.UpdateHTTPClient, base, nil
	}
	hc, err := NewBearerClient("", caPath)
	if err != nil {
		return nil, nil, err
	}
	return hc, base, nil
}

// resolveArtifact pins every artifact URL to the configured server origin.
func resolveArtifact(base *url.URL, ref string) (string, error) {
	u, err := base.Parse(strings.TrimSpace(ref))
	if err != nil || u.User != nil || u.Scheme != base.Scheme || !strings.EqualFold(u.Host, base.Host) {
		return "", fmt.Errorf("更新文件地址无效: %q", ref)
	}
	return u.String(), nil
}

var errNoRelease = errors.New("暂无可用更新")

func (c *Core) fetchManifest(ctx context.Context, hc *http.Client, base *url.URL) (update.ReleaseManifest, error) {
	var m update.ReleaseManifest
	target, _ := resolveArtifact(base, "/api/releases/latest")
	rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, target, nil)
	if err != nil {
		return m, err
	}
	req.Header.Set("Accept", "application/json")
	res, err := hc.Do(req)
	if err != nil {
		return m, fmt.Errorf("检查更新失败: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return m, errNoRelease
	}
	if res.StatusCode != http.StatusOK {
		return m, fmt.Errorf("检查更新失败 (HTTP %d)", res.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, update.MaxManifestBytes+1))
	if err != nil {
		return m, err
	}
	if len(raw) > update.MaxManifestBytes {
		return m, errors.New("更新清单过大")
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, errors.New("更新清单格式无效")
	}
	if err := m.Validate(); err != nil {
		return m, err
	}
	return m, nil
}

// Tests select a platform that publishes updates, on whichever host they run.
var updateGOOS, updateGOARCH = runtime.GOOS, runtime.GOARCH

func (c *Core) checkUpdate(ctx context.Context, raw json.RawMessage) (UpdateCheckResult, error) {
	var p updateParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			return UpdateCheckResult{}, errors.New("参数格式无效")
		}
	}
	return c.checkUpdateForPlatform(ctx, p, updateGOOS, updateGOARCH)
}

func (c *Core) checkUpdateForPlatform(ctx context.Context, p updateParams, goos, goarch string) (res UpdateCheckResult, checkErr error) {
	defer func() {
		if checkErr != nil {
			res.CheckStatus = "failed"
		}
	}()
	res = UpdateCheckResult{CurrentVersion: p.CurrentVersion, CurrentBuild: p.CurrentBuild, CheckedAt: time.Now().UTC().Format(time.RFC3339), CheckStatus: "checked"}
	if goos != "darwin" && goos != "windows" || goarch != "arm64" && goarch != "amd64" {
		res.CheckStatus = "unsupported"
		res.BlockReason = "当前平台不支持应用更新"
		return res, nil
	}
	hc, base, err := c.updateClient()
	if err != nil {
		return res, err
	}
	m, err := c.fetchManifest(ctx, hc, base)
	if errors.Is(err, errNoRelease) {
		res.CheckStatus = "no_release"
		return res, nil
	}
	if err != nil {
		return res, err
	}
	res.LatestVersion, res.LatestBuild = m.Version, m.Build
	res.PublishedAt, res.Notes = m.PublishedAt, m.Notes
	if goos == "windows" {
		if m.Windows == nil {
			res.CheckStatus = "no_artifact"
			return res, nil
		}
		a := m.Windows.AMD64
		if goarch == "arm64" && m.Windows.ARM64 != nil {
			a = m.Windows.ARM64
		}
		if a == nil {
			res.CheckStatus = "no_artifact"
			return res, nil
		}
		res.DownloadURL, err = resolveArtifact(base, a.URL)
		if err != nil {
			return res, err
		}
		res.Available = update.IsNewer(p.CurrentVersion, p.CurrentBuild, m)
		res.DownloadBytes, res.FullDMGBytes = a.Size, a.Size
		if res.Available {
			res.BlockReason = windowsUpdateReason
		}
		return res, nil
	}
	if m.DMG == nil && m.MacOS == nil {
		res.CheckStatus = "no_artifact"
		return res, nil
	}
	if m.DMG != nil {
		res.DownloadURL, err = resolveArtifact(base, "/downloads/"+url.PathEscape(m.DMG.Filename))
		if err != nil {
			return res, err
		}
	}
	res.Available = update.IsNewer(p.CurrentVersion, p.CurrentBuild, m)
	if !res.Available {
		return res, nil
	}
	res.BlockReason = selfUpdateBlockReason(p.AppPath)
	if res.BlockReason == "" && c.UpdateLauncher == nil && goos == "darwin" && c.HostMode != "embedded" {
		if _, err := signingTeam(ctx, p.AppPath); err != nil {
			res.BlockReason = err.Error()
		}
	}
	installed := ""
	if res.BlockReason == "" {
		installed = filepath.Clean(p.AppPath)
	}
	plan, err := update.PlanBundleUpdate(installed, m)
	if errors.Is(err, update.ErrNoBundleRelease) {
		res.FullDMGBytes = 0
		if m.DMG != nil {
			res.FullDMGBytes = m.DMG.Size
		}
		res.DownloadBytes = res.FullDMGBytes
		if res.BlockReason == "" {
			res.BlockReason = "该版本仅提供安装包，请下载后手动更新"
		}
		return res, nil
	}
	if err != nil {
		return res, err
	}
	res.IsIncremental = plan.IsIncremental && installed != ""
	res.DownloadBytes, res.FullDMGBytes = plan.DownloadBytes, plan.FullDMGBytes
	res.UnchangedFiles, res.DeltaFiles, res.FullFiles = plan.UnchangedCount, plan.DeltaCount, plan.FullFileCount
	res.CanSelfUpdate = res.BlockReason == ""
	if !res.CanSelfUpdate && res.DownloadURL == "" {
		res.BlockReason = strings.Split(res.BlockReason, "，")[0] + "，此版本未提供安装包，请联系管理员"
	}
	return res, nil
}

// progressReporter throttles update_progress pushes.
type progressReporter struct {
	c        *Core
	mu       sync.Mutex
	last     time.Time
	lastPct  float64
	lastStep string
}

func (r *progressReporter) report(stage string, pct float64, detail string, force bool) {
	r.mu.Lock()
	if !force && stage == r.lastStep && pct-r.lastPct < 1 && time.Since(r.last) < 200*time.Millisecond {
		r.mu.Unlock()
		return
	}
	r.last, r.lastPct, r.lastStep = time.Now(), pct, stage
	r.mu.Unlock()
	r.c.emit("update_progress", UpdateProgress{Stage: stage, Percent: min(100, max(0, pct)), Detail: oauth.SanitizeText(detail)})
}

// download fetches one artifact with a hard size cap and digest check.
func download(ctx context.Context, hc *http.Client, target string, size int64, wantSHA string, onBytes func(int64)) ([]byte, error) {
	if size <= 0 || size > maxUpdateFileBytes {
		return nil, errors.New("更新文件大小无效")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	res, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("下载更新失败: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("下载更新失败 (HTTP %d)", res.StatusCode)
	}
	buf := bytes.NewBuffer(make([]byte, 0, size))
	chunk := make([]byte, 64<<10)
	r := io.LimitReader(res.Body, size+1)
	for {
		n, err := r.Read(chunk)
		if n > 0 {
			buf.Write(chunk[:n])
			if onBytes != nil {
				onBytes(int64(n))
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("下载更新失败: %w", err)
		}
	}
	if int64(buf.Len()) != size || sha256Hex(buf.Bytes()) != wantSHA {
		return nil, errors.New("下载文件校验失败")
	}
	return buf.Bytes(), nil
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func gunzipExact(gz []byte, size int64, wantSHA string) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return nil, errors.New("更新文件解压失败")
	}
	defer zr.Close()
	out, err := io.ReadAll(io.LimitReader(zr, size+1))
	if err != nil || int64(len(out)) != size || sha256Hex(out) != wantSHA {
		return nil, errors.New("更新文件解压校验失败")
	}
	return out, nil
}

func readVerifiedLocal(appPath, rel, wantSHA string) ([]byte, error) {
	p, ok, err := update.SafeJoin(appPath, rel)
	if err != nil || !ok {
		return nil, errors.New("本地文件不可用")
	}
	data, err := os.ReadFile(p)
	if err != nil || sha256Hex(data) != wantSHA {
		return nil, errors.New("本地文件已变化")
	}
	return data, nil
}

func writeStaged(staging string, f update.FileArtifact, data []byte) error {
	p := filepath.Join(staging, filepath.FromSlash(f.Path))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	mode := fs.FileMode(update.NormalizeMode(f.Mode))
	fh, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := fh.Write(data); err != nil {
		fh.Close()
		return err
	}
	if err := fh.Sync(); err != nil {
		fh.Close()
		return err
	}
	if err := fh.Close(); err != nil {
		return err
	}
	return os.Chmod(p, mode) // exact mode regardless of umask
}

// verifyStaging re-hashes every manifest file inside the staged bundle.
func verifyStaging(staging string, files []update.FileArtifact) error {
	want := make(map[string]update.FileArtifact, len(files))
	for _, f := range files {
		want[f.Path] = f
	}
	seen := 0
	err := filepath.WalkDir(staging, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(staging, p)
		f, ok := want[filepath.ToSlash(rel)]
		if !ok || !d.Type().IsRegular() {
			return fmt.Errorf("暂存目录出现意外文件: %s", rel)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if int64(len(data)) != f.Size || sha256Hex(data) != f.SHA256 {
			return fmt.Errorf("文件校验失败: %s", f.Path)
		}
		info, err := d.Info()
		if err != nil || uint32(info.Mode().Perm()) != update.NormalizeMode(f.Mode) {
			return fmt.Errorf("文件权限不符: %s", f.Path)
		}
		seen++
		return nil
	})
	if err != nil {
		return err
	}
	if seen != len(files) {
		return errors.New("暂存目录文件不完整")
	}
	return nil
}

type applyUpdateResult struct {
	OK          bool   `json:"ok"`
	Relaunching bool   `json:"relaunching"`
	Version     string `json:"version"`
}

func (c *Core) applyUpdate(ctx context.Context, raw json.RawMessage) (applyUpdateResult, error) {
	return c.applyUpdateForPlatform(ctx, raw, runtime.GOOS)
}

func (c *Core) applyUpdateForPlatform(ctx context.Context, raw json.RawMessage, goos string) (applyUpdateResult, error) {
	var p updateParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return applyUpdateResult{}, errors.New("参数格式无效")
	}
	if !c.updating.CompareAndSwap(false, true) {
		return applyUpdateResult{}, errors.New("更新正在进行中")
	}
	defer c.updating.Store(false)
	prog := &progressReporter{c: c}
	fail := func(err error) (applyUpdateResult, error) {
		prog.report("failed", 0, err.Error(), true)
		return applyUpdateResult{}, err
	}

	if goos == "windows" {
		return fail(errors.New(windowsUpdateReason))
	}
	if reason := selfUpdateBlockReason(p.AppPath); reason != "" {
		return fail(errors.New(reason))
	}
	appPath := filepath.Clean(p.AppPath)
	managed := goos == "darwin" && c.UpdateLauncher == nil
	if managed {
		exe, err := os.Executable()
		if err != nil || exe != filepath.Join(appPath, "Contents/Helpers/accts-agent") || p.HostPID <= 0 {
			return fail(errors.New("无法确认更新来源"))
		}
		if _, err := signingTeam(ctx, appPath); err != nil {
			return fail(err)
		}
	}
	prog.report("checking", 0, "正在检查更新…", true)
	hc, base, err := c.updateClient()
	if err != nil {
		return fail(err)
	}
	dctx, cancel := context.WithTimeout(ctx, updateFetchTimeout)
	defer cancel()
	m, err := c.fetchManifest(dctx, hc, base)
	if err != nil {
		return fail(err)
	}
	if !update.IsNewer(p.CurrentVersion, p.CurrentBuild, m) {
		return fail(errors.New("已是最新版本"))
	}
	plan, err := update.PlanBundleUpdate(appPath, m)
	if err != nil {
		return fail(err)
	}

	parent, name := filepath.Dir(appPath), filepath.Base(appPath)
	pid := strconv.Itoa(os.Getpid())
	staging := stagePath(appPath, os.Getpid())
	backup := filepath.Join(parent, "."+name+".prev-"+pid)
	_ = os.RemoveAll(staging)
	if err := os.Mkdir(staging, 0o755); err != nil {
		return fail(fmt.Errorf("创建暂存目录失败: %w", err))
	}
	keepStaging := false
	defer func() {
		if !keepStaging {
			_ = os.RemoveAll(staging)
		}
	}()

	total := max(plan.DownloadBytes, 1)
	var done int64
	onBytes := func(n int64) {
		done += n
		prog.report("downloading", 90*float64(done)/float64(total), "下载更新文件…", false)
	}
	fullFile := func(f update.FileArtifact) ([]byte, error) {
		target, err := resolveArtifact(base, f.GzURL)
		if err != nil {
			return nil, err
		}
		gz, err := download(dctx, hc, target, f.GzSize, f.GzSHA256, onBytes)
		if err != nil {
			return nil, err
		}
		return gunzipExact(gz, f.Size, f.SHA256)
	}

	for _, pf := range plan.Files {
		f := pf.File
		var data []byte
		switch pf.Action {
		case update.ActionUnchanged:
			if data, err = readVerifiedLocal(appPath, f.Path, f.SHA256); err != nil {
				data, err = fullFile(f)
			}
		case update.ActionDelta:
			prog.report("downloading", 90*float64(done)/float64(total), "下载增量包…", false)
			data, err = c.applyDeltaFile(dctx, hc, base, appPath, f, *pf.Delta, onBytes)
			if err != nil {
				data, err = fullFile(f) // automatic fallback to the full file
			}
		default:
			data, err = fullFile(f)
		}
		if err != nil {
			return fail(fmt.Errorf("%s: %w", f.Path, err))
		}
		if err := writeStaged(staging, f, data); err != nil {
			return fail(fmt.Errorf("写入暂存文件失败: %w", err))
		}
	}

	prog.report("verifying", 92, "校验完整性…", true)
	if err := verifyStaging(staging, m.MacOS.Files); err != nil {
		return fail(err)
	}

	if managed {
		if err := VerifyReplacement(dctx, appPath, staging, c.stateDir); err != nil {
			return fail(err)
		}
	}
	prog.report("installing", 96, "正在准备重启…", true)
	c.opMu.Lock()
	defer c.opMu.Unlock()
	// The download can outlive the connection that authorized the operation.
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	if err := c.allowChange("apply_update"); err != nil {
		return fail(err)
	}
	if managed {
		record := UpdateRecord{HostPID: p.HostPID, HelperPID: os.Getpid(), App: appPath, Stage: staging, Phase: "prepared"}
		if err := record.Save(c.stateDir); err != nil {
			return fail(err)
		}
	}
	c.handoff.Store(true)
	if err := c.prepareShutdownLocked(true); err != nil {
		c.handoff.Store(false)
		if managed {
			_ = ClearUpdateRecord(c.stateDir)
		}
		c.resumeAfterAbortLocked()
		return fail(fmt.Errorf("退出前保存登录状态失败: %w", err))
	}
	if managed {
		keepStaging = true
		c.handoff.Store(true)
		return applyUpdateResult{OK: true, Version: m.Version}, nil
	}
	args := []string{strconv.Itoa(max(p.HostPID, 0)), appPath, staging, backup, pid}
	launch := c.UpdateLauncher
	if launch == nil {
		launch = spawnBundleSwapper
	}
	if err := launch(args); err != nil {
		c.handoff.Store(false)
		c.resumeAfterAbortLocked()
		return fail(fmt.Errorf("启动更新程序失败: %w", err))
	}
	keepStaging = true
	c.mu.Lock()
	c.appendLogLocked("update", fmt.Sprintf("正在更新到 v%s", m.Version))
	c.mu.Unlock()
	prog.report("relaunching", 100, "正在重启更新…", true)
	c.emit("snapshot", c.Snapshot())
	return applyUpdateResult{OK: true, Relaunching: true, Version: m.Version}, nil
}

func (c *Core) applyDeltaFile(ctx context.Context, hc *http.Client, base *url.URL, appPath string, f update.FileArtifact, d update.DeltaArtifact, onBytes func(int64)) ([]byte, error) {
	src, err := readVerifiedLocal(appPath, f.Path, d.SourceSHA256)
	if err != nil {
		return nil, err
	}
	target, err := resolveArtifact(base, d.PatchURL)
	if err != nil {
		return nil, err
	}
	patch, err := download(ctx, hc, target, d.PatchSize, d.PatchSHA256, onBytes)
	if err != nil {
		return nil, err
	}
	out, err := update.ApplyDelta(src, patch)
	if err != nil {
		return nil, err
	}
	if int64(len(out)) != f.Size || sha256Hex(out) != d.TargetSHA256 || d.TargetSHA256 != f.SHA256 {
		return nil, errors.New("增量结果校验失败")
	}
	return out, nil
}

// resumeAfterAbortLocked reconnects the daemon if the update was abandoned
// after shutdown prep. Requires s.opMu.
func (c *Core) resumeAfterAbortLocked() {
	c.mu.Lock()
	enrolled := c.isEnrolledLocked()
	c.mu.Unlock()
	if enrolled {
		_ = c.startDaemonLocked()
	}
	c.emit("snapshot", c.Snapshot())
}

// bundleSwapScript runs detached after the app quits. Paths arrive only as
// positional parameters ($1..$5) and are always quoted; nothing is
// interpolated into the script text.
//
//	$1 host app pid  $2 installed .app  $3 staged .app  $4 backup path  $5 helper pid
const bundleSwapScript = `
host_pid="$1"; app="$2"; staging="$3"; backup="$4"; helper_pid="$5"
alive() { [ "$1" -gt 0 ] 2>/dev/null && kill -0 "$1" 2>/dev/null; }
wait_gone() { i=0; while alive "$1" && [ "$i" -lt "$2" ]; do sleep 0.25; i=$((i+1)); done; }
wait_gone "$host_pid" 60
if alive "$host_pid"; then rm -rf "$staging"; exit 1; fi
# Only the legacy two-process app has a separate helper to stop.
if [ "$host_pid" != "$helper_pid" ]; then
  wait_gone "$helper_pid" 20
  if alive "$helper_pid"; then exit 1; fi
fi
rm -rf "$backup"
if ! mv "$app" "$backup"; then rm -rf "$staging"; open -n "$app"; exit 1; fi
if ! mv "$staging" "$app"; then mv "$backup" "$app"; rm -rf "$staging"; open -n "$app"; exit 1; fi
xattr -dr com.apple.quarantine "$app" 2>/dev/null || true
if open -n "$app"; then
  rm -rf "$backup"
else
  rm -rf "$app" && mv "$backup" "$app" && open -n "$app"
fi
`

// CheckLocalUpdate keeps scheduled checks available without starting a session.
func CheckLocalUpdate(ctx context.Context, dir string, params json.RawMessage) (UpdateCheckResult, error) {
	if err := checkUpdateJournal(dir); err != nil {
		return UpdateCheckResult{}, err
	}
	if _, err := CheckCompat(dir, nil, 2, SnapshotSchemaVersion); err != nil {
		return UpdateCheckResult{}, err
	}
	c := loadCore(dir, "", nil)
	c.HostMode = "none"
	return c.checkUpdate(ctx, params)
}
