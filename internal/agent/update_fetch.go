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
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

// UpdateStageText and the shell share these stages of an update.
const (
	StageChecking    = "checking"
	StageDownloading = "downloading"
	StageVerifying   = "verifying"
	StageInstalling  = "installing"
)

// UpdateProgress reports how far an update has come.
type UpdateProgress struct {
	Stage string `json:"stage"`
	Done  int64  `json:"done"`
	Total int64  `json:"total"`
}

// UpdateSource fetches signed releases from the server that this computer uses.
type UpdateSource struct {
	dir    string
	base   *url.URL
	client *http.Client
	keys   []update.ReleaseKey
	device *http.Client // what the server knows this computer by, nil if it is not signed in
	GOOS   string
	GOARCH string
}

// ErrUpdateServer means that the server cannot deliver the update at the moment.
// That is not the fault of this computer, so it never locks anybody out.
var ErrUpdateServer = errors.New("更新服务器暂时无法提供文件")

// UpdateHereError is a failure whose cause is certainly on this computer, such
// as a full disk. Only these lock anybody out in the end. A wrong signature, a
// broken file or no connection may as well be the fault of somebody else.
type UpdateHereError struct{ Err error }

func (e UpdateHereError) Error() string { return e.Err.Error() }
func (e UpdateHereError) Unwrap() error { return e.Err }

// UpdateFailsHere marks an error as one of this computer.
func UpdateFailsHere(err error) error {
	if err == nil {
		return nil
	}
	return UpdateHereError{err}
}

const (
	// A connection that delivers nothing for this long is dead. There is no limit
	// for the whole download: a slow one goes on where it stopped.
	updateStall = 45 * time.Second
	updateTries = 4
)

// NewUpdateSource reads the address of the server from the settings on disk. It
// needs no login and does not touch anything else. Without readable settings it
// asks the usual server: the next release may be what can read them, and only a
// signature decides what is installed.
func NewUpdateSource(dir string) (*UpdateSource, error) {
	c := loadCore(dir, nil)
	if c.unconfirmedServer {
		return newUpdateSource(dir, c.configDefaults.ServerURL, c.configDefaults.CAPath, c.configDefaults.InsecureLocal, update.BuiltinKeys())
	}
	s, err := newUpdateSource(dir, c.cfg.ServerURL, c.cfg.CAPath, c.cfg.InsecureLocal, update.BuiltinKeys())
	if err == nil && c.isEnrolledLocked() {
		s.device, _, _ = c.buildClientLocked()
	}
	return s, err
}

func newUpdateSource(dir, server, ca string, insecure bool, keys []update.ReleaseKey) (*UpdateSource, error) {
	base, err := ValidateServerURL(strings.TrimRight(strings.TrimSpace(server), "/"), insecure)
	if err != nil {
		return nil, err
	}
	hc, err := NewBearerClient("", ca)
	if err != nil {
		return nil, err
	}
	hc.Timeout = 0
	return &UpdateSource{dir: dir, base: base, client: hc, keys: keys, GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}, nil
}

func (s *UpdateSource) Close() {
	s.client.CloseIdleConnections()
	if s.device != nil {
		s.device.CloseIdleConnections()
	}
}

// resolve pins every address to the origin of the configured server.
func (s *UpdateSource) resolve(ref string) (string, error) {
	u, err := s.base.Parse(strings.TrimSpace(ref))
	if err != nil || u.User != nil || u.Scheme != s.base.Scheme || !strings.EqualFold(u.Host, s.base.Host) {
		return "", fmt.Errorf("更新文件地址无效: %q", ref)
	}
	return u.String(), nil
}

// UpdatePolicy is what the server wants a computer to run. It decides whether
// and when, but only a signed release decides what.
type UpdatePolicy struct {
	// Build is the one to install, 0 for none.
	Build int `json:"build"`
	// Required means that an older program may not host any more.
	Required bool `json:"required,omitempty"`
	// Spread asks clients to wait a random part of these seconds first.
	Spread int `json:"spread,omitempty"`
	// Beta says that this program is a release for insiders only so far.
	Beta bool `json:"beta,omitempty"`
}

// Policy asks what this computer has to run at this moment. The answer that
// comes along with the list of accounts may be an old one.
func (s *UpdateSource) Policy(ctx context.Context) (UpdatePolicy, error) {
	var p UpdatePolicy
	raw, err := []byte(nil), errNotSignedIn
	if s.device != nil {
		raw, err = s.getWith(ctx, s.device, "/agent/v1/update-policy", 64<<10)
	}
	if errors.Is(err, errNotSignedIn) {
		raw, err = s.getWith(ctx, s.client, "/api/releases/policy", 64<<10)
	}
	if err != nil {
		return p, err
	}
	p.Build = -1 // Only an explicit zero means there is no push.
	if json.Unmarshal(raw, &p) != nil || p.Build < 0 {
		return UpdatePolicy{}, errors.New("更新信息格式无效")
	}
	return p, nil
}

var errNotSignedIn = errors.New("登录已失效")

// StillWanted asks the server whether it wants a build at this moment. An error
// means that nobody knows.
func StillWanted(ctx context.Context, dir string, build int) (bool, error) {
	src, err := NewUpdateSource(dir)
	if err != nil {
		return false, err
	}
	defer src.Close()
	p, err := src.Policy(ctx)
	return p.Build == build, err
}

func (s *UpdateSource) getWith(ctx context.Context, hc *http.Client, path string, limit int64) ([]byte, error) {
	target, err := s.resolve(path)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	announceBuild(req)
	res, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("检查更新失败: %w", err)
	}
	defer res.Body.Close()
	if hc == s.device && (res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden) {
		return nil, errNotSignedIn
	}
	if res.StatusCode != http.StatusOK {
		if res.StatusCode == http.StatusNotFound || res.StatusCode >= 500 {
			return nil, fmt.Errorf("%w (HTTP %d)", ErrUpdateServer, res.StatusCode)
		}
		return nil, fmt.Errorf("检查更新失败 (HTTP %d)", res.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("检查更新失败: %w", err)
	}
	if int64(len(raw)) > limit {
		return nil, errors.New("更新信息过大")
	}
	return raw, nil
}

// InstallerURL resolves a manual download for the browser. Automatic installation
// uses the signed release only.
func (s *UpdateSource) InstallerURL(ctx context.Context) (string, error) {
	raw, err := s.getWith(ctx, s.client, "/api/releases/latest", update.MaxManifestBytes)
	if err != nil {
		return "", err
	}
	var m update.ReleaseManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", err
	}
	if err := m.Validate(); err != nil {
		return "", err
	}
	switch s.GOOS {
	case "darwin":
		if m.DMG != nil {
			return s.resolve(m.DMG.URL)
		}
	case "windows":
		if w := m.Windows; w != nil {
			if s.GOARCH == "amd64" && w.AMD64 != nil {
				return s.resolve(w.AMD64.URL)
			}
			if s.GOARCH == "arm64" && w.ARM64 != nil {
				return s.resolve(w.ARM64.URL)
			}
		}
	}
	return "", update.ErrInvalidManifest
}

// Release fetches the signed description of one build.
func (s *UpdateSource) Release(ctx context.Context, build int) (*update.Release, error) {
	if len(s.keys) == 0 {
		return nil, errors.New("这个版本没有内置发布公钥，不能自动更新")
	}
	raw, err := s.getWith(ctx, s.client, "/api/releases/signed/"+strconv.Itoa(build), update.MaxReleaseBytes)
	if err != nil {
		return nil, err
	}
	r, err := update.OpenRelease(raw, s.keys)
	if err != nil {
		return nil, err
	}
	if r.Build != build {
		return nil, errors.New("服务器返回了另一个版本")
	}
	return r, nil
}

// InstallBlock explains why an installed program cannot be replaced where it is,
// "" when it can.
func InstallBlock(app, goos string) string {
	p := filepath.Clean(strings.TrimSpace(app))
	want := ".app"
	if goos == "windows" {
		want = ".exe"
	}
	if app == "" || !filepath.IsAbs(p) || !strings.EqualFold(filepath.Ext(p), want) {
		return "当前运行方式不支持自动更新"
	}
	if goos == "darwin" && (strings.HasPrefix(p, "/Volumes/") || strings.Contains(p, "/AppTranslocation/")) {
		return "请先把应用移到「应用程序」文件夹"
	}
	fi, err := os.Lstat(p)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || fi.IsDir() != (goos == "darwin") {
		return "应用安装位置无效"
	}
	probe, err := os.CreateTemp(filepath.Dir(p), ".oliver-accts-write-test-*")
	if err != nil {
		return "没有权限更新应用所在的文件夹"
	}
	probe.Close()
	_ = os.Remove(probe.Name())
	return ""
}

func (s *UpdateSource) cacheDir() string { return filepath.Join(s.dir, "updates") }

// Stage downloads what differs from the installed program, puts the new one
// together next to it and verifies the result. Nothing that is installed changes.
// Finished files are kept, so a later attempt goes on where this one stopped.
func (s *UpdateSource) Stage(ctx context.Context, app string, r *update.Release, report func(UpdateProgress)) (string, error) {
	if report == nil {
		report = func(UpdateProgress) {}
	}
	b := r.Files(s.GOOS, s.GOARCH)
	if b == nil {
		return "", errors.New("这个版本没有适用于本机的文件")
	}
	if reason := InstallBlock(app, s.GOOS); reason != "" {
		return "", UpdateFailsHere(errors.New(reason))
	}
	app = filepath.Clean(app)
	stage := StagePath(app, r.Build)
	if err := os.MkdirAll(s.cacheDir(), 0700); err != nil {
		return "", UpdateFailsHere(err)
	}
	report(UpdateProgress{Stage: StageChecking})
	if verifyStaged(stage, s.GOOS, b) == nil {
		return stage, VerifyReplacement(ctx, app, stage, s.GOOS, r, b)
	}
	root := app
	if s.GOOS == "windows" {
		// The person may have renamed the program.
		root = ""
	}
	plan, err := update.PlanFiles(root, b)
	if err != nil {
		return "", err
	}
	if s.GOOS == "windows" {
		planProgram(&plan, app, b)
	}
	if err := removeStage(stage); err != nil {
		return "", UpdateFailsHere(fmt.Errorf("清理旧的暂存文件失败: %w", err))
	}
	complete := false
	defer func() {
		if !complete {
			_ = removeStage(stage)
		}
	}()

	var done int64
	total := max(plan.DownloadBytes, 1)
	on := func(n int64) {
		done = max(0, done+n)
		report(UpdateProgress{StageDownloading, min(done, total), total})
	}
	on(0)
	for _, pf := range plan.Files {
		f := pf.File
		data, err := s.produce(ctx, app, pf, on)
		if err != nil {
			return "", fmt.Errorf("%s: %w", f.Path, err)
		}
		dst, mode := stage, fs.FileMode(0755)
		if s.GOOS != "windows" {
			dst, mode = filepath.Join(stage, filepath.FromSlash(f.Path)), fs.FileMode(update.NormalizeMode(f.Mode))
		}
		if err := writeNewFile(dst, data, mode); err != nil {
			return "", UpdateFailsHere(fmt.Errorf("写入更新文件失败: %w", err))
		}
	}
	report(UpdateProgress{Stage: StageVerifying})
	if err := VerifyReplacement(ctx, app, stage, s.GOOS, r, b); err != nil {
		return "", err
	}
	complete = true
	_ = os.RemoveAll(s.cacheDir())
	return stage, nil
}

// planProgram compares the running program itself, whatever its name is.
func planProgram(plan *update.UpdatePlan, exe string, b *update.BundleRelease) {
	sum, _, err := update.HashFile(exe)
	if err != nil {
		return
	}
	pf := &plan.Files[0]
	plan.DownloadBytes -= pf.DownloadBytes
	pf.LocalSHA256 = sum
	if sum == pf.File.SHA256 {
		pf.Action, pf.DownloadBytes = update.ActionUnchanged, 0
	}
	for i, d := range b.Deltas {
		if d.SourceSHA256 == sum && d.PatchSize < pf.DownloadBytes {
			pf.Action, pf.Delta, pf.DownloadBytes = update.ActionDelta, &b.Deltas[i], d.PatchSize
		}
	}
	plan.DownloadBytes += pf.DownloadBytes
}

func removeStage(stage string) error {
	if !strings.HasPrefix(filepath.Base(stage), ".") || !strings.Contains(filepath.Base(stage), ".update-") {
		return errors.New("暂存位置无效")
	}
	return os.RemoveAll(stage)
}

// RemoveOldStages deletes what earlier updates left next to the application.
func RemoveOldStages(app string) {
	dir, name := filepath.Split(filepath.Clean(app))
	ext := filepath.Ext(name)
	prefix := "." + strings.TrimSuffix(name, ext) + ".update-"
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		n, ok := strings.CutPrefix(e.Name(), prefix)
		if !ok {
			continue
		}
		n = strings.TrimSuffix(strings.TrimSuffix(n, ext), ".old")
		p := filepath.Join(dir, e.Name())
		if build, err := strconv.Atoi(n); err == nil && (p == StagePath(app, build) || p == KeptPath(app, build)) {
			_ = removeStage(p)
		}
	}
}

// produce returns the content of one file of the new program. A patch that does
// not work out is replaced by the whole file.
func (s *UpdateSource) produce(ctx context.Context, app string, pf update.PlannedFile, on func(int64)) ([]byte, error) {
	f := pf.File
	local := func(want string) ([]byte, error) {
		p := app
		if s.GOOS != "windows" {
			joined, ok, err := update.SafeJoin(app, f.Path)
			if err != nil || !ok {
				return nil, errors.New("本地文件不可用")
			}
			p = joined
		}
		data, err := os.ReadFile(p)
		if err != nil || sha256Hex(data) != want {
			return nil, errors.New("本地文件已变化")
		}
		return data, nil
	}
	switch pf.Action {
	case update.ActionUnchanged:
		if data, err := local(f.SHA256); err == nil {
			return data, nil
		}
	case update.ActionDelta:
		data, err := s.patch(ctx, f, *pf.Delta, local, on)
		if err == nil {
			return data, nil
		}
		if ctx.Err() != nil || errors.Is(err, ErrUpdateServer) {
			return nil, err
		}
		on(-pf.DownloadBytes)
	}
	gz, err := s.download(ctx, f.GzURL, f.GzSize, f.GzSHA256, on)
	if err != nil {
		return nil, err
	}
	return gunzipExact(gz, f.Size, f.SHA256)
}

func (s *UpdateSource) patch(ctx context.Context, f update.FileArtifact, d update.DeltaArtifact, local func(string) ([]byte, error), on func(int64)) ([]byte, error) {
	src, err := local(d.SourceSHA256)
	if err != nil {
		return nil, err
	}
	raw, err := s.download(ctx, d.PatchURL, d.PatchSize, d.PatchSHA256, on)
	if err != nil {
		return nil, err
	}
	out, err := update.ApplyDelta(src, raw)
	if err != nil {
		return nil, err
	}
	if int64(len(out)) != f.Size || sha256Hex(out) != f.SHA256 {
		return nil, errors.New("增量结果校验失败")
	}
	return out, nil
}

// download gets one file into the cache, continuing a part that is already there.
// It goes on as long as each connection gets further than all before. A server or
// proxy that starts over every time and breaks off at the same place does not.
func (s *UpdateSource) download(ctx context.Context, ref string, size int64, want string, on func(int64)) ([]byte, error) {
	if size <= 0 || size > update.MaxDeltaTarget {
		return nil, errors.New("更新文件大小无效")
	}
	target, err := s.resolve(ref)
	if err != nil {
		return nil, err
	}
	part := filepath.Join(s.cacheDir(), want+".part")
	var last error
	var best int64
	for try := 0; try < updateTries; try++ {
		if try > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(try) * time.Second):
			}
		}
		at, err := s.fetchPart(ctx, target, part, size, on)
		if err != nil {
			last = err
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if errors.As(err, new(UpdateHereError)) {
				return nil, err
			}
			if at > best {
				best, try = at, 0 // It moves on, however slowly.
			}
			continue
		}
		data, err := os.ReadFile(part)
		if err == nil && int64(len(data)) == size && sha256Hex(data) == want {
			return data, nil
		}
		on(-size)
		_ = os.Remove(part)
		last = errors.New("下载文件校验失败")
	}
	return nil, last
}

// fetchPart returns how far the file goes now, 0 if this attempt added nothing.
func (s *UpdateSource) fetchPart(ctx context.Context, target, part string, size int64, on func(int64)) (reached int64, err error) {
	f, err := os.OpenFile(part, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return 0, UpdateFailsHere(err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	at, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, err
	}
	if at > size {
		at = 0
		if err := f.Truncate(0); err != nil {
			return 0, err
		}
	}
	if at == size {
		return 0, nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stall := time.AfterFunc(updateStall, cancel)
	defer stall.Stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, err
	}
	if at > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", at))
	}
	res, err := s.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("下载更新失败: %w", err)
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == http.StatusOK:
		at = 0 // Nothing to continue, it starts over.
	case at > 0 && res.StatusCode == http.StatusPartialContent && strings.HasPrefix(res.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-", at)):
	case res.StatusCode == http.StatusNotFound || res.StatusCode >= 500:
		return 0, fmt.Errorf("%w (HTTP %d)", ErrUpdateServer, res.StatusCode)
	default:
		_ = f.Truncate(0)
		return 0, fmt.Errorf("下载更新失败 (HTTP %d)", res.StatusCode)
	}
	if err := f.Truncate(at); err != nil {
		return 0, err
	}
	if _, err := f.Seek(at, io.SeekStart); err != nil {
		return 0, err
	}
	buf := make([]byte, 64<<10)
	body := io.LimitReader(res.Body, size-at+1)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			stall.Reset(updateStall)
			if at+int64(n) > size {
				_ = f.Truncate(0)
				return 0, errors.New("下载文件超过预期大小")
			}
			if _, err := f.Write(buf[:n]); err != nil {
				return reached, UpdateFailsHere(err)
			}
			at += int64(n)
			reached = at
			on(int64(n))
		}
		if err == io.EOF {
			if at < size {
				return reached, io.ErrUnexpectedEOF
			}
			return reached, nil
		}
		if err != nil {
			return reached, fmt.Errorf("下载更新中断: %w", err)
		}
	}
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func gunzipExact(gz []byte, size int64, want string) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return nil, errors.New("更新文件解压失败")
	}
	defer zr.Close()
	out, err := io.ReadAll(io.LimitReader(zr, size+1))
	if err != nil || int64(len(out)) != size || sha256Hex(out) != want {
		return nil, errors.New("更新文件解压校验失败")
	}
	return out, nil
}

func writeNewFile(p string, data []byte, mode fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	// The exact mode, whatever the umask is.
	return errors.Join(err, f.Sync(), f.Close(), os.Chmod(p, mode))
}

// ErrUpdateByHand means that no program of this age can take the release.
var ErrUpdateByHand = errors.New("当前版本过旧，需要手动安装新版本")

// AppliesTo says whether a release can follow the build that runs now.
func (s *UpdateSource) AppliesTo(r *update.Release, current int) error {
	if r.Build <= current {
		return errors.New("这不是更新的版本")
	}
	if current < r.MinBuild {
		return UpdateFailsHere(ErrUpdateByHand)
	}
	if r.Files(s.GOOS, s.GOARCH) == nil {
		return errors.New("这个版本没有适用于本机的文件")
	}
	return nil
}

// announceBuild tells the server which program this is. Anybody can claim
// anything here, so the server uses it to help and to plan, not to protect.
func announceBuild(req *http.Request) {
	build, err := strconv.Atoi(Build)
	if err != nil || build <= 0 {
		return
	}
	req.Header.Set("X-ACCTS-Build", strconv.Itoa(build))
	req.Header.Set("X-ACCTS-Platform", runtime.GOOS+"-"+runtime.GOARCH)
}

// postUpdateOutcome tells the server once how the last update went. The shell
// writes the notes, so what was sent is remembered in a file of its own.
func (c *Core) postUpdateOutcome(ctx context.Context) {
	notes := ReadUpdateNotes(c.stateDir)
	last := notes.Last
	if last == nil {
		return
	}
	c.mu.Lock()
	server, device := c.cfg.ServerURL, c.cfg.DeviceID
	c.mu.Unlock()
	// Whoever signs in again is another computer to the server. It has to hear
	// that a release did not work here, or it would refuse this one for ever.
	id := fmt.Sprintf("%s %s %d %s", device, last.Result, last.Build, last.At.UTC().Format(time.RFC3339Nano))
	sent := filepath.Join(c.stateDir, "update-reported")
	if old, err := readOptionalFile(sent); err != nil || string(old) == id {
		return
	}
	c.mu.Lock()
	hc, _, err := c.buildClientLocked()
	c.mu.Unlock()
	if err != nil {
		return
	}
	defer hc.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	raw, _ := json.Marshal(map[string]any{"result": last.Result, "from": last.From, "build": last.Build, "reason": last.Reason, "refused": append([]int{}, notes.Refused...)})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(server, "/")+"/agent/v1/update-result", bytes.NewReader(raw))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	announce(req)
	res, err := hc.Do(req)
	if err != nil {
		return
	}
	_ = res.Body.Close()
	// A server that cannot read this will not learn it from a repetition. Any
	// other refusal, such as too many requests, is not an answer.
	switch res.StatusCode {
	case http.StatusOK, http.StatusBadRequest, http.StatusNotFound:
		_ = atomicWriteFile(sent, []byte(id), 0600)
	}
}
