package main

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/appinstall"
)

const installLook = 3 * time.Second

// installJob is an *appinstall.Job, or a fake in tests.
type installJob interface {
	State() appinstall.State
	Start() error
	Cancel() error
	Elsewhere() error
	OpenApp() error
	Settle(context.Context) error
	MakeWay(force bool) bool
	GoOn()
	Close()
}

// installCall serves the buttons that install ChatGPT and the Codex command line,
// and what follows from them. Nothing is downloaded or installed without them.
func (b *Bridge) installCall(job installJob, params json.RawMessage) (any, error) {
	var p struct {
		Action string `json:"action"`
	}
	if decodeParams(params, &p) != nil || job == nil {
		return nil, errors.New("参数格式无效")
	}
	var err error
	switch p.Action {
	case "start":
		if b.updates.busyUpdating() {
			return nil, errors.New("更新正在进行中")
		}
		err = job.Start()
	case "cancel":
		err = job.Cancel()
	case "elsewhere":
		err = job.Elsewhere()
	case "open":
		err = job.OpenApp()
	default:
		err = errors.New("未知操作")
	}
	if err != nil {
		return nil, err
	}
	return job.State(), nil
}

// installsMakeWay reports whether an update may replace this program, see
// appinstall.Job.
func (b *Bridge) installsMakeWay(force bool) bool {
	if force { // Both have to know, whatever the other one says.
		first, second := b.install.MakeWay(true), b.codex.MakeWay(true)
		return first && second
	}
	if !b.install.MakeWay(false) {
		return false
	}
	if !b.codex.MakeWay(false) {
		b.install.GoOn()
		return false
	}
	return true
}

func (b *Bridge) installsGoOn() {
	b.install.GoOn()
	b.codex.GoOn()
}

// settle waits before a login changes if ChatGPT is about to open for the first
// time.
func (b *Bridge) settle(ctx context.Context, method string, params json.RawMessage) error {
	if b.install == nil || method != "restore_personal" && method != "ip_continue" && !startsHosting(method, params) {
		return nil
	}
	return b.install.Settle(ctx)
}

// settledCore does the same for a sign-in, which ends by using the card.
type settledCore struct {
	coreCaller
	b *Bridge
}

func (c settledCore) Call(ctx context.Context, method string, params json.RawMessage) (any, error) {
	if err := c.b.settle(ctx, method, params); err != nil {
		return nil, err
	}
	if err := stillWanted(ctx, method, params); err != nil {
		return nil, err
	}
	if startsHosting(method, params) || method == "exclusive_login_start" || method == "exclusive_login_cancel" {
		params = numbered(ctx, params)
	}
	return c.coreCaller.Call(ctx, method, params)
}

// followInstall keeps an eye on whether a program is there while somebody can see it.
func followInstall(ctx context.Context, job *appinstall.Job, visible func() bool) {
	job.Prepare()
	job.Look()
	tick := time.NewTicker(installLook)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if visible() || job.Busy() {
			job.Look()
		}
	}
}
