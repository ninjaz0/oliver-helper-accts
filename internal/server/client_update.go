package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

// The administrator pushes a signed release, and the desktop clients install it
// without asking. A client that stays behind may not host any more. Which files
// make up a release is only decided by its signature, not by this server.

const (
	buildHeader    = "X-ACCTS-Build"
	platformHeader = "X-ACCTS-Platform"
	signedDir      = "signed"

	// Computers start to download at a random moment within this time.
	updateSpread = 10 * time.Minute
	// How long a computer that is hosting may go on with the version before. It
	// covers the time after which the client itself stops, see usualUpdateTiming.
	updateDeadline = 2*time.Hour + 10*time.Minute

	// Before that a lost connection may come back, but nobody begins with an old
	// version: the client itself updates first.
	updateConnect = 30 * time.Minute

	updateRequired = "需要更新 Oliver ACCTS 才能继续使用"
	legacyRefused  = "当前版本过旧，请到用户门户下载新版 Oliver ACCTS 安装后再使用"
)

func hasFeature(r *http.Request, want string) bool {
	for f := range strings.SplitSeq(r.Header.Get(featuresHeader), ",") {
		if strings.TrimSpace(f) == want {
			return true
		}
	}
	return false
}

// clientBuild returns the build that a client claims, 0 if it says nothing.
func clientBuild(r *http.Request) int {
	n, err := strconv.Atoi(r.Header.Get(buildHeader))
	if err != nil || n <= 0 || n > 65535 {
		return 0
	}
	return n
}

func clientPlatform(r *http.Request) string {
	p := r.Header.Get(platformHeader)
	if slices.Contains([]string{"darwin-arm64", "darwin-amd64", "windows-amd64", "windows-arm64"}, p) {
		return p
	}
	return ""
}

func (s *Server) sawClient(r *http.Request, device string) {
	if err := s.store.SawClient(device, clientBuild(r), clientPlatform(r)); err != nil {
		s.errors.Record(r.Context(), "error", "client_update", "客户端版本未写入", map[string]string{"deviceId": device})
	}
}

// signedReleases reads and checks what accts-sign has made. A checked release is
// remembered until its file changes.
type signedReleases struct {
	mu    sync.Mutex
	known map[int]checkedRelease
}

type checkedRelease struct {
	info    os.FileInfo
	raw     []byte
	release *update.Release
	files   time.Time              // when all of its files were last read and found complete
	seen    map[string]os.FileInfo // what they looked like then
	err     error
}

// same reports that a file is the one that was looked at before.
func same(a, b os.FileInfo) bool {
	return a != nil && b != nil && os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// complete reads all files of a release again every ten minutes, and at once
// when one of them has changed or is gone: nobody may be sent away for a release
// that cannot be downloaded.
func (c *checkedRelease) complete(root *os.Root) error {
	fresh := c.seen != nil && time.Since(c.files) <= 10*time.Minute
	objects := c.release.Objects()
	for _, o := range objects {
		if !fresh {
			break
		}
		fi, err := root.Lstat(o.Name)
		fresh = err == nil && same(c.seen[o.Name], fi)
	}
	if fresh {
		return nil
	}
	c.files, c.seen = time.Now(), map[string]os.FileInfo{}
	for _, o := range objects {
		err := checkObject(root, o)
		if err == nil {
			c.seen[o.Name], err = root.Lstat(o.Name)
		}
		if err != nil {
			c.seen = nil
			return fmt.Errorf("发布文件 %s: %w", o.Name, err)
		}
	}
	return nil
}

var errNoSigned = errors.New("没有这个版本的签名文件")

// signedRelease returns a release that can be offered: signed with a known key,
// and all of its files are here and complete.
func (s *Server) signedRelease(build int) ([]byte, *update.Release, error) {
	if s.releasesDir == "" || build <= 0 {
		return nil, nil, errNoSigned
	}
	root, err := os.OpenRoot(s.releasesDir)
	if err != nil {
		return nil, nil, errNoSigned
	}
	defer root.Close()
	name := signedDir + "/" + strconv.Itoa(build) + ".json"
	f, err := openRegular(root, name)
	if err != nil {
		return nil, nil, errNoSigned
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	s.signed.mu.Lock()
	defer s.signed.mu.Unlock()
	if s.signed.known == nil {
		s.signed.known = map[int]checkedRelease{}
	}
	c, ok := s.signed.known[build]
	if !ok || !same(c.info, info) {
		c = checkedRelease{info: info}
		c.raw, c.err = io.ReadAll(io.LimitReader(f, update.MaxReleaseBytes+1))
		if c.err == nil {
			c.release, c.err = update.OpenRelease(c.raw, s.releaseKeys)
		}
		if c.err == nil && c.release.Build != build {
			c.err = fmt.Errorf("文件名与构建号 %d 不符", c.release.Build)
		}
	}
	if c.err == nil {
		if err := c.complete(root); err != nil {
			s.signed.known[build] = c
			return nil, nil, err
		}
	}
	s.signed.known[build] = c
	return c.raw, c.release, c.err
}

func checkObject(root *os.Root, o update.ReleaseObject) error {
	if _, ok := allowedReleasePath(o.Name); !ok {
		return update.ErrInvalidManifest
	}
	f, err := openRegular(root, o.Name)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if fi.Size() != o.Size {
		return errors.New("大小不符")
	}
	sum, err := hashReader(f)
	if err != nil {
		return err
	}
	if sum != o.SHA256 {
		return errors.New("内容不符")
	}
	return nil
}

func hashReader(r io.Reader) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (s *Server) registerClientUpdateRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/releases/policy", s.handleReleasePolicy)
	mux.HandleFunc("GET /api/releases/signed/{build}", s.handleSignedRelease)
	mux.HandleFunc("GET /api/admin/client-updates", s.requireAuth(true, s.handleClientUpdates))
	mux.HandleFunc("POST /api/admin/client-updates/push", s.requireFresh(s.handleClientPush))
	mux.HandleFunc("POST /api/admin/client-updates/hold", s.requireFresh(s.handleClientHold))
}

func (s *Server) handleSignedRelease(w http.ResponseWriter, r *http.Request) {
	build, err := strconv.Atoi(r.PathValue("build"))
	if err != nil {
		writeErr(w, http.StatusNotFound, noReleaseMsg)
		return
	}
	raw, _, err := s.signedRelease(build)
	if err != nil {
		releaseError(w, fs.ErrNotExist)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(raw)
}

type clientPolicy struct {
	Build    int  `json:"build"`
	Required bool `json:"required,omitempty"`
	Spread   int  `json:"spread,omitempty"`
	// Beta says that the program that asks is a release for insiders only.
	Beta bool `json:"beta,omitempty"`
}

// policyFor returns what the computers of a user have to run, and since when.
// runs is the build that asks. A release that this server cannot deliver, or
// that has nothing for the system of that computer, is never asked for.
func (s *Server) policyFor(tenant string, runs int, platform string) (clientPolicy, int64) {
	c, err := s.store.ClientUpdates()
	if err != nil {
		return clientPolicy{}, 0
	}
	none := clientPolicy{Beta: c.Beta(runs)}
	insider, err := s.store.IsInsider(tenant)
	if err != nil {
		return none, 0
	}
	build, since := c.Target(insider)
	if build == 0 {
		return none, 0
	}
	_, release, err := s.signedRelease(build)
	if err == nil && !offers(release, platform) {
		return none, 0
	}
	if err != nil {
		s.errors.Record(context.Background(), "error", "client_update", "正在推送的客户端版本不可用", map[string]string{"build": strconv.Itoa(build)})
		return none, 0
	}
	return clientPolicy{build, true, int(updateSpread / time.Second), none.Beta}, since
}

// offers reports whether a computer can take a release. One that does not say
// what it is gets the answer for everybody and finds out by itself.
func offers(r *update.Release, platform string) bool {
	goos, arch, ok := strings.Cut(platform, "-")
	return !ok || r.Files(goos, arch) != nil
}

func (s *Server) handleReleasePolicy(w http.ResponseWriter, r *http.Request) {
	p, _ := s.policyFor("", clientBuild(r), clientPlatform(r))
	w.Header().Set("Cache-Control", "no-cache")
	writeJSON(w, http.StatusOK, p)
}

// handleUpdatePolicy is the same for a computer that is signed in. It asks right
// before it installs something.
func (s *Server) handleUpdatePolicy(w http.ResponseWriter, r *http.Request) {
	dev, ok := s.requireDevice(w, r)
	if !ok {
		return
	}
	p, _ := s.policyFor(dev.TenantID, clientBuild(r), clientPlatform(r))
	writeJSON(w, http.StatusOK, p)
}

// refuseOutdated answers a client that wants to begin hosting with a program
// that is too old. The status must not be 401 or 403: older clients take those
// for the end of their login.
func (s *Server) refuseOutdated(w http.ResponseWriter, r *http.Request, tenant, device string) bool {
	build := clientBuild(r)
	if build == 0 {
		writeErr(w, http.StatusUpgradeRequired, legacyRefused)
		return true
	}
	if device == "" || !s.outdated(tenant, device, build, clientPlatform(r), updateConnect) {
		return false
	}
	writeErr(w, http.StatusUpgradeRequired, updateRequired)
	return true
}

// outdated reports that a computer may not host with a build, once the release
// has been required for a time. Where the release did not work, it may.
func (s *Server) outdated(tenant, device string, build int, platform string, grace time.Duration) bool {
	if platform == "" {
		return false // Nobody knows whether there is anything for it.
	}
	p, since := s.policyFor(tenant, build, platform)
	if !p.Required || build >= p.Build || s.store.Now().Unix() < since+int64(grace/time.Second) {
		return false
	}
	refuses, err := s.store.ClientRefuses(device, p.Build)
	return err == nil && !refuses
}

// updateLeft returns how many seconds a computer may still host with its build,
// if there is a limit.
func (s *Server) updateLeft(dev store.Device) (int64, bool) {
	d, err := s.store.ClientDevice(dev.ID)
	if err != nil || d.Build == 0 || d.Platform == "" {
		return 0, err != nil
	}
	p, since := s.policyFor(dev.TenantID, d.Build, d.Platform)
	if !p.Required || d.Build >= p.Build {
		return 0, false
	}
	if refuses, err := s.store.ClientRefuses(dev.ID, p.Build); err != nil || refuses {
		return 0, err != nil
	}
	return since + int64(updateDeadline/time.Second) - s.store.Now().Unix(), true
}

// RunClientUpdates ends the hosting of computers that have not updated in time.
func (s *Server) RunClientUpdates(ctx context.Context) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			s.EndOutdatedClients()
		}
	}
}

func (s *Server) EndOutdatedClients() {
	for _, id := range s.hub.Hosting() {
		d, err := s.store.ClientDevice(id)
		if err != nil {
			continue
		}
		if d.Build == 0 || s.outdated(d.TenantID, id, d.Build, d.Platform, updateDeadline) {
			s.hub.DisconnectWithCode(id, websocket.StatusTryAgainLater, "client update required", nil)
		}
	}
}

func (s *Server) handleUpdateResult(w http.ResponseWriter, r *http.Request) {
	dev, ok := s.requireDevice(w, r)
	if !ok {
		return
	}
	var body struct {
		Result string `json:"result"`
		From   int    `json:"from"`
		Build  int    `json:"build"`
		Reason string `json:"reason"`
		// Refused are all releases that this computer does not install any more.
		Refused []int `json:"refused"`
	}
	if !decodeJSON(w, r, &body, 8192) {
		return
	}
	held, err := s.store.ReportClientUpdate(dev.ID, body.Result, body.From, body.Build, body.Reason, body.Refused)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if held {
		s.errors.Record(r.Context(), "error", "client_update", "客户端更新多次启动失败，已自动暂停推送", map[string]string{"build": strconv.Itoa(body.Build)})
		s.announceUpdate()
	}
	s.sawClient(r, dev.ID)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// announceUpdate makes connected clients read their state again, which says what
// they have to run. The others ask every few seconds anyway.
func (s *Server) announceUpdate() {
	for _, id := range s.hub.Hosting() {
		s.hub.Send(id, hub.ServerMessage{Type: "grants_updated", DeviceID: id})
	}
}

type clientReleaseView struct {
	Build       int      `json:"build"`
	Version     string   `json:"version"`
	PublishedAt string   `json:"publishedAt"`
	Notes       string   `json:"notes"`
	MinBuild    int      `json:"minBuild,omitempty"`
	Platforms   []string `json:"platforms"`
	Problem     string   `json:"problem,omitempty"`
}

func releasePlatforms(r *update.Release) (out [][2]string) {
	for _, p := range [][2]string{{"darwin", "arm64"}, {"windows", "amd64"}, {"windows", "arm64"}} {
		if r.Files(p[0], p[1]) != nil {
			out = append(out, p)
		}
	}
	return out
}

func (s *Server) clientReleases() []clientReleaseView {
	out := []clientReleaseView{}
	if s.releasesDir == "" {
		return out
	}
	root, err := os.OpenRoot(s.releasesDir)
	if err != nil {
		return out
	}
	defer root.Close()
	entries, _ := fs.ReadDir(root.FS(), signedDir)
	for _, e := range entries {
		build, err := strconv.Atoi(strings.TrimSuffix(e.Name(), ".json"))
		if err != nil || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		v := clientReleaseView{Build: build, Platforms: []string{}}
		_, r, err := s.signedRelease(build)
		if err != nil {
			v.Problem = "签名或文件不正确，不能推送"
			if len(s.releaseKeys) == 0 {
				v.Problem = "服务器程序没有内置发布公钥"
			}
		} else {
			v.Version, v.PublishedAt, v.Notes, v.MinBuild = r.Version, r.PublishedAt, r.Notes, r.MinBuild
			for _, p := range releasePlatforms(r) {
				v.Platforms = append(v.Platforms, p[0]+"-"+p[1])
			}
		}
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b clientReleaseView) int { return b.Build - a.Build })
	return out[:min(len(out), 20)]
}

func (s *Server) handleClientUpdates(w http.ResponseWriter, r *http.Request, _ authCtx) {
	c, err := s.store.ClientUpdates()
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	devices, err := s.store.ClientOverview(s.store.Now().Add(-30 * 24 * time.Hour))
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	type row struct {
		store.ClientOverviewRow
		// Status: current, pending, failed, undone or legacy.
		Status string `json:"status"`
		Target int    `json:"target,omitempty"`
	}
	rows, counts := make([]row, 0, len(devices)), map[string]int{}
	releases := map[int]*update.Release{}
	for _, build := range []int{c.All, c.Test} {
		if _, r, err := s.signedRelease(build); err == nil {
			releases[build] = r
		}
	}
	for _, d := range devices {
		target, _ := c.Target(d.Insider)
		if r := releases[target]; r != nil && !offers(r, d.Platform) {
			target = 0
		}
		refuses := false
		if d.Build < target {
			if refuses, err = s.store.ClientRefuses(d.DeviceID, target); err != nil {
				writeStoreErr(w, err)
				return
			}
		}
		v := row{ClientOverviewRow: d, Status: "current", Target: target}
		switch {
		case d.Build == 0: // 0.6.0 or earlier, installed by hand
			v.Status = "legacy"
		case d.Build >= target:
		case refuses:
			v.Status = "undone"
		case d.Result == "failed" && d.ResultBuild == target:
			v.Status = "failed"
		default:
			v.Status = "pending"
		}
		counts[v.Status]++
		rows = append(rows, v)
	}
	out := map[string]any{"policy": c, "releases": s.clientReleases(), "devices": rows, "counts": counts}
	if out["insiders"], err = s.store.CountInsiders(); err == nil {
		out["trials"], err = s.store.ClientTrials(c.Test)
	}
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) clientUpdateDone(w http.ResponseWriter, r *http.Request, a authCtx, err error) {
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	s.announceUpdate()
	s.handleClientUpdates(w, r, a)
}

func (s *Server) handleClientPush(w http.ResponseWriter, r *http.Request, a authCtx) {
	var body struct {
		Build int    `json:"build"`
		To    string `json:"to"`
		// Untested confirms a system that no insider has a computer with.
		Untested bool `json:"untested"`
	}
	if !decodeStrictJSON(w, r, &body, "请选择要推送的版本") {
		return
	}
	_, release, err := s.signedRelease(body.Build)
	if err != nil {
		writeErr(w, http.StatusConflict, "这个版本的签名或文件不正确，不能推送")
		return
	}
	switch body.To {
	case "test":
		err = s.store.PushClientTest(release.Build, release.Version, a.actor())
	case "all":
		var systems []string
		for _, p := range releasePlatforms(release) {
			systems = append(systems, p[0])
		}
		err = s.store.PromoteClient(release.Build, release.Version, systems, body.Untested, a.actor())
	default:
		err = store.ErrInvalid
	}
	s.clientUpdateDone(w, r, a, err)
}

func (s *Server) handleClientHold(w http.ResponseWriter, r *http.Request, a authCtx) {
	s.clientUpdateDone(w, r, a, s.store.HoldClientUpdate("管理员暂停", a.actor()))
}
