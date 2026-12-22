package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/report"
)

type feedbackPrefill struct {
	LoginSite *string  `json:"loginSite,omitempty"`
	Kind      string   `json:"kind"`
	Title     string   `json:"title"`
	Category  string   `json:"category"`
	CrashIDs  []string `json:"crashIds"`
}

func (b *Bridge) recoverCall(result *any, err *error) {
	if v := recover(); v != nil {
		agent.RecordCrash(b.fallback.Dir, "desktop", "recovered_panic", 0, fmt.Sprint(v)+"\n"+string(debug.Stack()))
		*result = nil
		*err = errors.New("操作异常，已记录")
	}
}

func (b *Bridge) recordUI(raw json.RawMessage) (any, error) {
	var e report.UIError
	if json.Unmarshal(raw, &e) != nil {
		return nil, errors.New("参数格式无效")
	}
	p := report.Request{Payload: report.Payload{UIErrors: []report.UIError{e}}}
	p.Sanitize()
	e = p.UIErrors[0]
	b.mu.Lock()
	b.uiErrors = append(b.uiErrors, e)
	if len(b.uiErrors) > 30 {
		b.uiErrors = b.uiErrors[1:]
	}
	b.mu.Unlock()
	if b.fallback.Dir != "" {
		_ = agent.ProcessLog(b.fallback.Dir, "desktop").Line("ERROR", "ui", e.Source+" "+e.Message)
	}
	return true, nil
}
func (b *Bridge) feedback(ctx context.Context, m string, raw json.RawMessage) (any, error) {
	var p agent.ReportParams
	if json.Unmarshal(raw, &p) != nil {
		return nil, errors.New("参数格式无效")
	}
	if m == "delete_queued_report" && p.ID == "" {
		var request struct{ ClientReportID string }
		if json.Unmarshal(raw, &request) != nil || request.ClientReportID == "" {
			return nil, errors.New("缺少反馈编号")
		}
		p.ID = request.ClientReportID
		raw, _ = json.Marshal(p)
	}
	if m == "submit_report" || m == "preview_report" {
		p.AppVersion = AppVersion
		if p.LoginSite != nil {
			return b.fallback.Call(ctx, m, p)
		}
		p.ShellLogs = ""
		p.UIErrors = nil
		if p.IncludeLogs {
			p.ShellLogs = agent.ProcessLog(b.fallback.Dir, "desktop").Tail(128 << 10)
			b.mu.Lock()
			p.UIErrors = slices.Clone(b.uiErrors)
			b.mu.Unlock()
		}
		raw, _ = json.Marshal(p)
	}
	if m == "submit_report" && p.IncludeLogs && p.PreviewID == "" {
		// Direct send must validate the same pinned attachment as explicit preview.
		preview, err := b.feedback(ctx, "preview_report", raw)
		if err != nil {
			return nil, err
		}
		data, err := json.Marshal(preview)
		var id struct{ ClientReportID string }
		if err != nil || json.Unmarshal(data, &id) != nil || id.ClientReportID == "" {
			return nil, errors.New("无法确认诊断附件，请重新预览")
		}
		p.PreviewID = id.ClientReportID
		raw, _ = json.Marshal(p)
	}
	res, err := b.core.Call(ctx, m, raw)
	if errors.Is(err, agent.ErrCoreNotReady) || errors.Is(err, agent.ErrCoreLocked) {
		res, err = b.fallback.Call(ctx, m, p)
	}
	if err == nil && m == "preview_report" {
		// The Reporter pins the exact preview bytes. Never mask a path in the
		// displayed copy while leaving it in the eventual submission.
		if err = validateReportPreview(res); err != nil {
			return nil, err
		}
	}
	return res, err
}

// os/exec drains Stderr before Wait returns.
type helperTail struct {
	expected atomic.Bool
	tail     []byte
}

func (h *helperTail) Write(p []byte) (int, error) {
	n := len(p)
	const size = 64 << 10
	if n >= size {
		h.tail = append(h.tail[:0], p[n-size:]...)
	} else {
		if extra := len(h.tail) + n - size; extra > 0 {
			h.tail = append(h.tail[:0], h.tail[extra:]...)
		}
		h.tail = append(h.tail, p...)
	}
	return n, nil
}
func (h *helperTail) exited(dir string, pid, code int) {
	if h.expected.Load() || code == 0 {
		return
	}
	tail := string(h.tail)
	if len(h.tail) == 64<<10 {
		_, tail, _ = strings.Cut(tail, "\n")
	}
	agent.RecordHelperExit(dir, pid, code, fmt.Sprintf("后台服务意外退出（退出码 %d）\n%s", code, tail))
}
