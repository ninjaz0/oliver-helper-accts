package main

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/appinstall"
)

const installLook = 3 * time.Second

// chatgptJob is an *appinstall.Job, or a fake in tests.
type chatgptJob interface {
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

// installCall serves the button 安装 ChatGPT and what follows from it. Nothing is
// downloaded or installed without it.
func (b *Bridge) installCall(params json.RawMessage) (any, error) {
	var p struct {
		Action string `json:"action"`
	}
	if decodeParams(params, &p) != nil || b.install == nil {
		return nil, errors.New("参数格式无效")
	}
	var err error
	switch p.Action {
	case "start":
		if b.updates.busyUpdating() {
			return nil, errors.New("更新正在进行中")
		}
		err = b.install.Start()
	case "cancel":
		err = b.install.Cancel()
	case "elsewhere":
		err = b.install.Elsewhere()
	case "open":
		err = b.install.OpenApp()
	default:
		err = errors.New("未知操作")
	}
	if err != nil {
		return nil, err
	}
	return b.install.State(), nil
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
	return c.coreCaller.Call(ctx, method, params)
}

// followInstall keeps an eye on whether ChatGPT is there while somebody can see it.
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
