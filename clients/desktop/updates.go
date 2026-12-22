package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

// Update phases broadcast as "update_state".
const (
	updIdle        = "idle"        // never checked successfully
	updLatest      = "latest"      // last check: already up to date
	updAvailable   = "available"   // a newer release exists
	updPreparing   = "preparing"   // apply_update started
	updDownloading = "downloading" // fetching files
	updVerifying   = "verifying"
	updInstalling  = "installing"
	updRelaunching = "relaunching" // swapper launched; the app is about to exit
	updFailed      = "failed"      // apply_update failed; offer retry
)

// Background update cadence (P3: 5 s after the Core is ready, then every 4 hours).
const (
	updateFirstCheckDelay = 5 * time.Second
	updateCheckInterval   = 4 * time.Hour
)

// updateState is the shell-level update model. All user-visible strings are built
// here in Go so the frontend only maps fields to components (docs §0.1).
type updateState struct {
	Phase    string `json:"phase"`
	Checking bool   `json:"checking"`
	// Manual is true when the last finished check was user-initiated (settings shows
	// "已是最新版本" only then).
	Manual    bool   `json:"manual"`
	CheckedAt string `json:"checkedAt,omitempty"`

	CurrentVersion string `json:"currentVersion"`
	CurrentBuild   int    `json:"currentBuild"`
	CurrentLabel   string `json:"currentLabel"` // "v0.2.0（构建 200）"

	Available     bool   `json:"available"`
	CanSelfUpdate bool   `json:"canSelfUpdate"`
	LatestVersion string `json:"latestVersion,omitempty"`
	Title         string `json:"title,omitempty"`    // "新版本 v0.2.1"
	SizeText      string `json:"sizeText,omitempty"` // "1.2 MB · 增量"
	BlockReason   string `json:"blockReason,omitempty"`
	DownloadURL   string `json:"downloadUrl,omitempty"`
	Notes         string `json:"notes,omitempty"`

	Updating    bool    `json:"updating"`
	Percent     float64 `json:"percent"`     // 0..100 overall progress
	Determinate bool    `json:"determinate"` // false: show the indeterminate sweep
	StageText   string  `json:"stageText,omitempty"`

	Error      string `json:"error,omitempty"`      // apply failure ("更新失败" detail)
	CheckError string `json:"checkError,omitempty"` // last check failure
}

// applyUpdateResult mirrors the Core's apply_update response.
type applyUpdateResult struct {
	OK          bool   `json:"ok"`
	Relaunching bool   `json:"relaunching"`
	Version     string `json:"version"`
}

// updateController owns updateState, serializes checks and applies, and reacts to the
// Core's "update_progress" events.
type updateController struct {
	core       coreCaller
	runtime    runtimeInfo
	broadcast  func(updateState) // pushes "update_state" to every window
	onRelaunch func()            // quits the app without a second prepare_shutdown
	now        func() time.Time

	mu       sync.Mutex
	st       updateState
	applying bool
	checkMu  operationGate // one check at a time
}

func newUpdateController(core coreCaller, rt runtimeInfo, broadcast func(updateState), onRelaunch func()) *updateController {
	u := &updateController{
		core:       core,
		runtime:    rt,
		broadcast:  broadcast,
		onRelaunch: onRelaunch,
		now:        time.Now,
	}
	u.st = updateState{
		Phase:          updIdle,
		CurrentVersion: rt.Version,
		CurrentBuild:   rt.Build,
		CurrentLabel:   fmt.Sprintf("v%s（构建 %d）", rt.Version, rt.Build),
	}
	return u
}

func (u *updateController) state() updateState {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.st
}

// mutate applies fn under the lock and broadcasts the result.
func (u *updateController) mutate(fn func(*updateState)) updateState {
	u.mu.Lock()
	fn(&u.st)
	st := u.st
	u.mu.Unlock()
	if u.broadcast != nil {
		u.broadcast(st)
	}
	return st
}

func (u *updateController) busyUpdating() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.applying || u.st.Phase == updRelaunching
}

// check runs check_update and returns the new state. Background checks (manual =
// false) never surface errors to the caller.
func (u *updateController) check(ctx context.Context, manual bool) (updateState, error) {
	_, err := u.checkRaw(ctx, nil, manual)
	return u.state(), err
}

// checkRaw is check_update with runtime parameters injected; it records the result.
func (u *updateController) checkRaw(ctx context.Context, params json.RawMessage, manual bool) (agent.UpdateCheckResult, error) {
	if u.busyUpdating() {
		return agent.UpdateCheckResult{}, errors.New("更新正在进行中")
	}
	if err := u.checkMu.lock(ctx); err != nil {
		return agent.UpdateCheckResult{}, err
	}
	defer u.checkMu.Unlock()
	raw, err := withRuntimeParams(params, u.runtime)
	if err != nil {
		return agent.UpdateCheckResult{}, err
	}
	u.mutate(func(s *updateState) { s.Checking = true; s.Manual = false; s.CheckError = "" })
	res, err := u.core.Call(ctx, "check_update", raw)
	if err != nil {
		u.mutate(func(s *updateState) {
			s.Checking = false
			s.CheckError = err.Error()
			s.Manual = false
		})
		return agent.UpdateCheckResult{}, err
	}
	r, ok := res.(agent.UpdateCheckResult)
	if !ok {
		// Defensive: tolerate a JSON-shaped result (e.g. a future transport).
		b, _ := json.Marshal(res)
		if json.Unmarshal(b, &r) != nil {
			u.mutate(func(s *updateState) { s.Checking = false; s.Manual = false; s.CheckError = "检查更新失败" })
			return agent.UpdateCheckResult{}, errors.New("检查更新失败")
		}
	}
	u.mutate(func(s *updateState) {
		s.Checking = false
		s.CheckError = ""
		s.Manual = manual
		s.CheckedAt = u.now().UTC().Format(time.RFC3339)
		applyCheckResult(s, r)
	})
	return r, nil
}

// applyCheckResult copies a check result into s (unless an update is running).
func applyCheckResult(s *updateState, r agent.UpdateCheckResult) {
	if s.Updating {
		return
	}
	s.Available = r.Available
	s.CanSelfUpdate = r.Available && r.CanSelfUpdate
	s.LatestVersion = r.LatestVersion
	s.BlockReason = r.BlockReason
	s.DownloadURL = r.DownloadURL
	if r.Available && !r.CanSelfUpdate && r.DownloadURL == "" {
		if s.BlockReason == "" {
			s.BlockReason = "无法自动安装更新"
		}
		s.BlockReason += "。未提供下载链接，请联系管理员获取安装包。"
	}
	s.Notes = r.Notes
	s.Error = ""
	if r.Available {
		s.Phase = updAvailable
		s.Title = "新版本 v" + r.LatestVersion
		s.SizeText = updateSizeText(r)
	} else {
		s.Phase = updLatest
		s.Title = ""
		s.SizeText = ""
	}
}

// updateSizeText renders "1.2 MB · 增量" (or just the size for full downloads).
func updateSizeText(r agent.UpdateCheckResult) string {
	if r.DownloadBytes <= 0 {
		return ""
	}
	text := agent.FormatBytes(r.DownloadBytes)
	if r.IsIncremental {
		text += " · 增量"
	}
	return text
}

// apply runs apply_update. On success the Core has already prepared shutdown and
// spawned the bundle swapper, so the shell must exit promptly without calling
// prepare_shutdown again.
func (u *updateController) apply(ctx context.Context, params json.RawMessage) (applyUpdateResult, error) {
	u.mu.Lock()
	if u.applying || u.st.Phase == updRelaunching {
		u.mu.Unlock()
		return applyUpdateResult{}, errors.New("更新正在进行中")
	}
	if params == nil && !(u.st.Available && u.st.CanSelfUpdate) && u.st.Phase != updFailed {
		u.mu.Unlock()
		return applyUpdateResult{}, errors.New("当前没有可自动安装的更新")
	}
	u.applying = true
	u.mu.Unlock()
	defer func() {
		u.mu.Lock()
		u.applying = false
		u.mu.Unlock()
	}()

	raw, err := withRuntimeParams(params, u.runtime)
	if err != nil {
		return applyUpdateResult{}, err
	}
	u.mutate(func(s *updateState) {
		s.Phase = updPreparing
		s.Updating = true
		s.Percent = 0
		s.Determinate = false
		s.StageText = "准备中…"
		s.Error = ""
	})
	res, err := u.core.Call(ctx, "apply_update", raw)
	if err != nil {
		u.mutate(func(s *updateState) {
			s.Phase = updFailed
			s.Updating = false
			s.Percent = 0
			s.StageText = ""
			s.Error = err.Error()
		})
		return applyUpdateResult{}, err
	}
	var out applyUpdateResult
	b, _ := json.Marshal(res)
	_ = json.Unmarshal(b, &out)
	if !out.OK && !out.Relaunching {
		// Defensive: the Core reports failures as errors, but never show "latest"
		// for an apply that did not succeed.
		st := u.mutate(func(s *updateState) {
			s.Phase = updFailed
			s.Updating = false
			s.Percent = 0
			s.StageText = ""
			if s.Error == "" {
				s.Error = "更新失败"
			}
		})
		return out, errors.New(st.Error)
	}
	if out.Relaunching {
		u.mutate(func(s *updateState) {
			s.Phase = updRelaunching
			s.Updating = true
			s.Percent = 100
			s.Determinate = true
			s.StageText = "即将重启…"
		})
		if u.onRelaunch != nil {
			u.onRelaunch()
		}
		return out, nil
	}
	u.mutate(func(s *updateState) {
		s.Phase = updLatest
		s.Updating = false
		s.StageText = ""
	})
	return out, nil
}

// handleProgress folds a Core "update_progress" event into the state while an apply
// is in flight (late events after it finished are ignored).
func (u *updateController) handleProgress(p agent.UpdateProgress) {
	u.mu.Lock()
	active := u.applying
	u.mu.Unlock()
	if !active {
		return
	}
	u.mutate(func(s *updateState) {
		s.Updating = true
		s.Percent = math.Max(0, math.Min(100, p.Percent))
		s.Determinate = p.Stage == "downloading" || p.Stage == "verifying" || p.Stage == "installing" || p.Stage == "relaunching"
		s.StageText = updateStageText(p)
		switch p.Stage {
		case "checking":
			s.Phase = updPreparing
			s.Determinate = false
		case "downloading":
			s.Phase = updDownloading
		case "verifying":
			s.Phase = updVerifying
		case "installing":
			s.Phase = updInstalling
		case "relaunching":
			s.Phase = updRelaunching
		case "failed":
			s.Phase = updFailed
			s.Updating = false
			s.Error = p.Detail
			s.StageText = ""
		}
	})
}

// updateStageText renders the update bar's in-progress copy (docs §5.7).
func updateStageText(p agent.UpdateProgress) string {
	switch p.Stage {
	case "checking":
		return "准备中…"
	case "downloading":
		// The Core reports downloads on a 0–90 scale of the whole update.
		pct := int(math.Round(math.Min(100, math.Max(0, p.Percent/0.9))))
		return fmt.Sprintf("下载中 %d%%", pct)
	case "verifying":
		return "校验中…"
	case "installing":
		return "安装中…"
	case "relaunching":
		return "即将重启…"
	case "failed":
		return "更新失败"
	}
	return agent.UpdateStageText(p)
}

// run performs the background checks until ctx ends: once updateFirstCheckDelay after
// ready closes, then every updateCheckInterval.
func (u *updateController) run(ctx context.Context, ready <-chan struct{}, first, every time.Duration) {
	select {
	case <-ctx.Done():
		return
	case <-ready:
	}
	timer := time.NewTimer(first)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if !u.busyUpdating() {
			cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
			_, _ = u.check(cctx, false)
			cancel()
		}
		timer.Reset(every)
	}
}
