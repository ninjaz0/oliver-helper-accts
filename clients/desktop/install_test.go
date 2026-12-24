package main

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/appinstall"
)

type fakeJob struct {
	calls  []string
	settle error
}

func (j *fakeJob) did(name string) error { j.calls = append(j.calls, name); return nil }
func (j *fakeJob) State() appinstall.State {
	return appinstall.State{Wanted: true, Phase: appinstall.Downloading}
}
func (j *fakeJob) Start() error                 { return j.did("start") }
func (j *fakeJob) Cancel() error                { return j.did("cancel") }
func (j *fakeJob) Elsewhere() error             { return j.did("elsewhere") }
func (j *fakeJob) OpenApp() error               { return j.did("open") }
func (j *fakeJob) Settle(context.Context) error { _ = j.did("settle"); return j.settle }
func (j *fakeJob) MakeWay(bool) bool            { return true }
func (j *fakeJob) GoOn()                        {}
func (j *fakeJob) Close()                       {}

func TestInstallChatGPT(t *testing.T) {
	b, _, host := newTestBridge(t)
	job := &fakeJob{}
	b.install = job
	for _, action := range []string{"start", "cancel", "elsewhere", "open"} {
		res, err := bcall(t, b, "install_chatgpt", `{"action":"`+action+`"}`)
		if st, ok := res.(appinstall.State); err != nil || !ok || st.Phase != appinstall.Downloading {
			t.Fatal(action, res, err)
		}
		if job.calls[len(job.calls)-1] != action {
			t.Fatal(job.calls)
		}
	}
	if s := b.desktopState(); !s.Install.Wanted {
		t.Fatal("the pages do not hear about it")
	}
	n := len(job.calls)
	if _, err := bcall(t, b, "install_chatgpt", `{"action":"other"}`); err == nil {
		t.Fatal("unknown action")
	}
	host.untrusted = true
	if _, err := bcall(t, b, "install_chatgpt", `{"action":"start"}`); err == nil || len(job.calls) != n {
		t.Fatal("installs without a click in the window")
	}
}

func times(core *fakeCore, method string) (n int) {
	for _, m := range core.methods() {
		if m == method {
			n++
		}
	}
	return n
}

// A login does not change while ChatGPT is about to open for the first time.
func TestLoginWaitsForChatGPT(t *testing.T) {
	b, core, _ := newTestBridge(t)
	job := &fakeJob{settle: errors.New("not yet")}
	b.install = job
	calls := map[string]string{"set_exclusive_current": `{"id":"a"}`, "restore_personal": `{}`, "ip_continue": `{}`}
	for method, params := range calls {
		before := times(core, method)
		if _, err := b.callCore(t.Context(), method, json.RawMessage(params)); err == nil || times(core, method) != before {
			t.Fatal(method, "did not wait")
		}
		if _, err := b.signin.core.Call(t.Context(), method, json.RawMessage(params)); err == nil || times(core, method) != before {
			t.Fatal(method, "a sign-in did not wait")
		}
	}
	job.settle, job.calls = nil, nil
	for method, params := range calls {
		if _, err := b.callCore(t.Context(), method, json.RawMessage(params)); err != nil || times(core, method) != 1 {
			t.Fatal(method, err)
		}
	}
	if _, err := b.callCore(t.Context(), "pull_now", json.RawMessage(`{}`)); err != nil || len(job.calls) != len(calls) {
		t.Fatal("others wait as well", job.calls, err)
	}
}
