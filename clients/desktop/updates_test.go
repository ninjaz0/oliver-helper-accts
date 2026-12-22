package main

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

type stateLog struct {
	mu sync.Mutex
	st []updateState
}

func (l *stateLog) add(s updateState) { l.mu.Lock(); l.st = append(l.st, s); l.mu.Unlock() }

func (l *stateLog) phases() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := []string{}
	for _, s := range l.st {
		if len(out) == 0 || out[len(out)-1] != s.Phase {
			out = append(out, s.Phase)
		}
	}
	return out
}

func newTestUpdater() (*updateController, *fakeCore, *stateLog, *int) {
	core := newFakeCore()
	log := &stateLog{}
	relaunches := new(int)
	u := newUpdateController(core, testRuntime, log.add, func() { *relaunches++ })
	u.now = func() time.Time { return time.Date(2026, 12, 20, 9, 30, 0, 0, time.UTC) }
	return u, core, log, relaunches
}

func TestUpdateInitialState(t *testing.T) {
	u, _, _, _ := newTestUpdater()
	st := u.state()
	if st.Phase != updIdle || st.CurrentLabel != "v0.2.0（构建 200）" || st.CurrentBuild != 200 || st.Available {
		t.Errorf("initial state %+v", st)
	}
}

func TestUpdateCheck(t *testing.T) {
	u, core, log, _ := newTestUpdater()
	core.results["check_update"] = agent.UpdateCheckResult{Available: true, CanSelfUpdate: true, LatestVersion: "0.2.1", DownloadBytes: 3 << 20, Notes: "修复"}
	st, err := u.check(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if st.Phase != updAvailable || st.Title != "新版本 v0.2.1" || st.SizeText != "3.0 MB" || !st.CanSelfUpdate ||
		!st.Manual || st.Checking || st.CheckedAt != "2026-12-20T09:30:00Z" || st.Notes != "修复" {
		t.Errorf("available state %+v", st)
	}
	if len(log.st) < 2 || !log.st[0].Checking {
		t.Errorf("checking=true must be broadcast first: %+v", log.st)
	}
	var params map[string]any
	_ = json.Unmarshal(core.last().params, &params)
	if params["appPath"] != testRuntime.AppPath || params["currentVersion"] != "0.2.0" {
		t.Errorf("check_update params %v", params)
	}

	// Available but blocked (e.g. not installed in /Applications): no self-update.
	core.results["check_update"] = agent.UpdateCheckResult{Available: true, CanSelfUpdate: false, LatestVersion: "0.2.1", BlockReason: "请先移到“应用程序”", DownloadURL: "https://x/y.dmg"}
	st, _ = u.check(context.Background(), false)
	if st.CanSelfUpdate || st.BlockReason == "" || st.DownloadURL == "" || st.Manual || st.SizeText != "" {
		t.Errorf("blocked state %+v", st)
	}

	// Up to date.
	core.results["check_update"] = agent.UpdateCheckResult{Available: false, LatestVersion: "0.2.0"}
	st, _ = u.check(context.Background(), true)
	if st.Phase != updLatest || st.Title != "" || st.Available {
		t.Errorf("latest state %+v", st)
	}

	// A failed check keeps the previous result and records the error.
	core.errs["check_update"] = errors.New("网络不可用")
	st, err = u.check(context.Background(), true)
	if err == nil || st.CheckError != "网络不可用" || st.Phase != updLatest || st.Checking || st.Manual {
		t.Errorf("check failure: %v %+v", err, st)
	}
	delete(core.errs, "check_update")
	core.results["check_update"] = map[string]any{"available": true, "canSelfUpdate": true, "latestVersion": "0.3.0"}
	if st, err = u.check(context.Background(), false); err != nil || st.LatestVersion != "0.3.0" || st.CheckError != "" {
		t.Errorf("JSON-shaped result: %v %+v", err, st)
	}
}

func TestUpdateApplyRequiresAnUpdate(t *testing.T) {
	u, core, _, _ := newTestUpdater()
	if _, err := u.apply(context.Background(), nil); err == nil {
		t.Fatal("apply without an available update must fail")
	}
	if len(core.methods()) != 0 {
		t.Errorf("Core was called: %v", core.methods())
	}
}

func TestUpdateApplyRelaunch(t *testing.T) {
	u, core, log, relaunches := newTestUpdater()
	core.results["check_update"] = agent.UpdateCheckResult{Available: true, CanSelfUpdate: true, LatestVersion: "0.2.1"}
	if _, err := u.check(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	core.results["apply_update"] = map[string]any{"ok": true, "relaunching": true, "version": "0.2.1"}
	core.hook = func(method string) {
		if method != "apply_update" {
			return
		}
		// Progress arrives while apply_update is in flight; a concurrent check is refused.
		u.handleProgress(agent.UpdateProgress{Stage: "downloading", Percent: 45})
		if st := u.state(); st.Phase != updDownloading || st.StageText != "下载中 50%" || !st.Determinate || st.Percent != 45 {
			t.Errorf("downloading state %+v", st)
		}
		if _, err := u.check(context.Background(), true); err == nil {
			t.Error("check during apply must be refused")
		}
		if _, err := u.apply(context.Background(), nil); err == nil {
			t.Error("a second apply must be refused")
		}
		u.handleProgress(agent.UpdateProgress{Stage: "installing", Percent: 95})
	}
	res, err := u.apply(context.Background(), nil)
	if err != nil || !res.Relaunching || res.Version != "0.2.1" {
		t.Fatalf("apply: %+v %v", res, err)
	}
	if *relaunches != 1 {
		t.Errorf("onRelaunch called %d times", *relaunches)
	}
	st := u.state()
	if st.Phase != updRelaunching || !st.Updating || st.StageText != "即将重启…" || st.Percent != 100 {
		t.Errorf("final state %+v", st)
	}
	want := []string{updIdle, updAvailable, updPreparing, updDownloading, updInstalling, updRelaunching}
	if got := log.phases(); !equalStrings(got, want) {
		t.Errorf("phases %v, want %v", got, want)
	}
	if _, err := u.check(context.Background(), false); err == nil {
		t.Error("checks after relaunching must be refused")
	}
}

func TestUpdateApplyFailureAllowsRetry(t *testing.T) {
	u, core, _, relaunches := newTestUpdater()
	core.results["check_update"] = agent.UpdateCheckResult{Available: true, CanSelfUpdate: true, LatestVersion: "0.2.1"}
	_, _ = u.check(context.Background(), true)
	core.errs["apply_update"] = errors.New("签名校验失败")
	if _, err := u.apply(context.Background(), nil); err == nil {
		t.Fatal("apply should fail")
	}
	st := u.state()
	if st.Phase != updFailed || st.Updating || st.Error != "签名校验失败" || *relaunches != 0 {
		t.Errorf("failed state %+v", st)
	}
	// Retry is allowed from the failed phase; a non-relaunching success settles at latest.
	delete(core.errs, "apply_update")
	core.results["apply_update"] = map[string]any{"ok": true, "relaunching": false}
	if _, err := u.apply(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if st := u.state(); st.Phase != updLatest || st.Updating || st.Error != "" {
		t.Errorf("after retry %+v", st)
	}
	// Late progress after apply finished is ignored.
	u.handleProgress(agent.UpdateProgress{Stage: "downloading", Percent: 10})
	if st := u.state(); st.Phase != updLatest || st.Updating {
		t.Errorf("late progress changed state: %+v", st)
	}
}

func TestUpdateProgressFailure(t *testing.T) {
	u, core, _, _ := newTestUpdater()
	core.results["check_update"] = agent.UpdateCheckResult{Available: true, CanSelfUpdate: true, LatestVersion: "0.2.1"}
	_, _ = u.check(context.Background(), true)
	core.hook = func(method string) {
		if method == "apply_update" {
			u.handleProgress(agent.UpdateProgress{Stage: "checking"})
			if st := u.state(); st.Phase != updPreparing || st.Determinate {
				t.Errorf("checking stage %+v", st)
			}
			u.handleProgress(agent.UpdateProgress{Stage: "failed", Detail: "磁盘空间不足", Percent: 140})
		}
	}
	core.results["apply_update"] = map[string]any{"ok": false}
	if _, err := u.apply(context.Background(), nil); err == nil || err.Error() != "磁盘空间不足" {
		t.Errorf("apply error = %v", err)
	}
	if st := u.state(); st.Updating || st.Phase != updFailed || st.Error != "磁盘空间不足" {
		t.Errorf("failed apply state %+v", st)
	}
	// Without a progress detail the failure still never reads as "latest".
	core.hook = nil
	if _, err := u.apply(context.Background(), nil); err == nil {
		t.Error("ok=false must be an error")
	}
	if st := u.state(); st.Phase != updFailed || st.Error != "更新失败" {
		t.Errorf("generic failure state %+v", st)
	}
}

func TestUpdateStageText(t *testing.T) {
	for _, tc := range []struct {
		p    agent.UpdateProgress
		want string
	}{
		{agent.UpdateProgress{Stage: "checking"}, "准备中…"},
		{agent.UpdateProgress{Stage: "downloading", Percent: 0}, "下载中 0%"},
		{agent.UpdateProgress{Stage: "downloading", Percent: 45}, "下载中 50%"},
		{agent.UpdateProgress{Stage: "downloading", Percent: 90}, "下载中 100%"},
		{agent.UpdateProgress{Stage: "downloading", Percent: 120}, "下载中 100%"},
		{agent.UpdateProgress{Stage: "downloading", Percent: -5}, "下载中 0%"},
		{agent.UpdateProgress{Stage: "verifying"}, "校验中…"},
		{agent.UpdateProgress{Stage: "installing"}, "安装中…"},
		{agent.UpdateProgress{Stage: "relaunching"}, "即将重启…"},
		{agent.UpdateProgress{Stage: "failed"}, "更新失败"},
	} {
		if got := updateStageText(tc.p); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc.p, got, tc.want)
		}
	}
	if got := updateSizeText(agent.UpdateCheckResult{DownloadBytes: 0}); got != "" {
		t.Errorf("unknown size: %q", got)
	}
}

func TestUpdateBackgroundSchedule(t *testing.T) {
	u, core, _, _ := newTestUpdater()
	core.results["check_update"] = agent.UpdateCheckResult{Available: false}
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan struct{})
	go func() { u.run(ctx, ready, time.Millisecond, 5*time.Millisecond); close(done) }()
	time.Sleep(20 * time.Millisecond)
	if n := len(core.methods()); n != 0 {
		t.Fatalf("checked %d times before the Core was ready", n)
	}
	close(ready)
	waitFor(t, func() bool { return len(core.methods()) >= 3 })
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("run did not stop on cancel")
	}
	if st := u.state(); st.Manual || st.Phase != updLatest {
		t.Errorf("background checks are not manual: %+v", st)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
