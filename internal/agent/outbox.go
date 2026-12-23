package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const reportLimit = 20

// Nobody waits for the outbox on the thread that draws the windows.
const outboxPatience = 5 * time.Second

var errOutboxFull = errors.New("反馈发件箱已满（20 条），本次未保存，请保留草稿，切回对应身份清理或联网重试")

type ReportSummary struct {
	ClientReportID string    `json:"clientReportId"`
	Status         string    `json:"status"`
	At             time.Time `json:"at"`
	ID             string    `json:"id,omitempty"`
}
type ReportOutbox struct {
	Used                 int             `json:"used"`
	Recoverable          []string        `json:"recoverable,omitempty"`
	Anonymous            bool            `json:"anonymous"`
	DiagnosticsAvailable bool            `json:"diagnosticsAvailable"`
	Queued               []ReportSummary `json:"queued"`
	Recent               []ReportSummary `json:"recent"`
}

func (r *Reporter) queue(q queuedReport) error {
	if !q.Request.Valid() {
		return errRejected
	}
	dir := r.outbox()
	unlock, err := reportLock(dir, outboxPatience)
	if err != nil {
		return err
	}
	defer unlock()
	path := filepath.Join(dir, q.Request.ClientReportID+".json")
	existing, err := readOptionalFile(path)
	if err != nil {
		return err
	}
	if existing != nil {
		var prev queuedReport
		if json.Unmarshal(existing, &prev) != nil || prev.Target != q.Target || prev.Anonymous != q.Anonymous || prev.Request.ClientReportID != q.Request.ClientReportID {
			return errIdentity
		}
		return nil
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	count := 0
	for _, f := range files {
		if strings.HasSuffix(f.Name(), ".json") {
			count++
		}
	}
	if count >= reportLimit {
		return errOutboxFull
	}
	raw, err := json.Marshal(q)
	if err != nil {
		return err
	}
	if q.Request.Crash == nil {
		return atomicWriteFile(path, raw, 0600)
	}
	// Keep the sanitized copy outside the automatic retry set. Do not
	// acknowledge the queue or dismiss the original crash if either write fails.
	backup := filepath.Join(dir, q.Request.ClientReportID+".retry")
	if err := atomicWriteFile(backup, raw, 0600); err != nil {
		return err
	}
	if err := atomicWriteFile(path, raw, 0600); err != nil {
		_ = removeFile(backup)
		return err
	}
	return nil
}

// historyLocked stores only receipt fields, keyed by a digest of the destination.
// Every read or write prunes expired receipts across all identities.
func (r *Reporter) historyLocked(target string, add *ReportSummary) ([]ReportSummary, error) {
	path := filepath.Join(r.Dir, "reports", "receipts.json")
	raw, err := readOptionalFile(path)
	if err != nil {
		return nil, err
	}
	all := map[string][]ReportSummary{}
	if raw != nil && (json.Unmarshal(raw, &all) != nil || all == nil) {
		return nil, errors.New("无法读取反馈回执")
	}
	changed := add != nil
	cutoff := time.Now().Add(-staleIdentityAge)
	for key, items := range all {
		n := len(items)
		items = slices.DeleteFunc(items, func(v ReportSummary) bool {
			return v.At.Before(cutoff) || key == target && add != nil && v.ClientReportID == add.ClientReportID
		})
		if len(items) != n {
			changed = true
		}
		if len(items) == 0 {
			delete(all, key)
		} else {
			all[key] = items
		}
	}
	if add != nil {
		items := append([]ReportSummary{*add}, all[target]...)
		all[target] = items[:min(reportLimit, len(items))]
	}
	if changed {
		b, e := json.Marshal(all)
		if e != nil {
			return nil, e
		}
		if e = atomicWriteFile(path, b, 0600); e != nil {
			return nil, e
		}
	}
	return slices.Clone(all[target]), nil
}

func (r *Reporter) record(q queuedReport, status, id string, remove bool) error {
	unlock, err := reportLock(r.outbox(), outboxPatience)
	if err != nil {
		return err
	}
	defer unlock()
	if !q.Request.Valid() || id != "" && !reportID.MatchString(id) {
		return errRejected
	}
	entry := ReportSummary{q.Request.ClientReportID, status, time.Now().UTC(), id}
	if _, err = r.historyLocked(q.Target, &entry); err != nil {
		return err
	}
	recovery := filepath.Join(r.outbox(), entry.ClientReportID+".retry")
	if status == "sent" {
		if err := removeFile(recovery); err != nil {
			return err
		}
	} else if remove && q.Request.Crash != nil {
		// Publish the sanitized copy before removing the queued body. Only an
		// explicit resend by the same identity can access it for the next week.
		raw, err := json.Marshal(q)
		if err != nil {
			return err
		}
		if err := atomicWriteFile(recovery, raw, 0600); err != nil {
			return err
		}
	}
	if remove {
		return removeFile(filepath.Join(r.outbox(), entry.ClientReportID+".json"))
	}
	return nil
}

func (r *Reporter) manage(m string, p ReportParams) (any, error) {
	cfg, verified, err := r.config()
	if err != nil {
		return nil, err
	}
	target := targetKey(cfg, !verified)
	unlock, err := reportLock(r.outbox(), outboxPatience)
	if err != nil {
		return nil, err
	}
	defer unlock()
	box := ReportOutbox{Anonymous: !verified, DiagnosticsAvailable: verified, Queued: []ReportSummary{}}
	box.Recent, err = r.historyLocked(target, nil)
	if err != nil {
		return nil, err
	}
	if box.Recent == nil {
		box.Recent = []ReportSummary{}
	}
	for id := range r.recoverableLocked(target, !verified) {
		box.Recoverable = append(box.Recoverable, id)
		if !slices.ContainsFunc(box.Recent, func(v ReportSummary) bool { return v.ClientReportID == id }) {
			if info, e := os.Lstat(filepath.Join(r.outbox(), id+".retry")); e == nil {
				box.Recent = append(box.Recent, ReportSummary{id, "recoverable", info.ModTime().UTC(), ""})
			}
		}
	}
	files, err := os.ReadDir(r.outbox())
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if strings.HasSuffix(f.Name(), ".json") {
			box.Used++
		}
		if !f.Type().IsRegular() || !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		path := filepath.Join(r.outbox(), f.Name())
		raw, e := readRegularFile(path)
		var q queuedReport
		if e != nil || json.Unmarshal(raw, &q) != nil || !q.Request.Valid() || q.Target != target || q.Anonymous == verified || q.Request.ClientReportID+".json" != f.Name() {
			continue
		}
		id := q.Request.ClientReportID
		if m == "delete_queued_report" && id == p.ID {
			if err := removeFile(filepath.Join(r.outbox(), id+".retry")); err != nil {
				return nil, err
			}
			return true, removeFile(path)
		}
		info, e := f.Info()
		if e != nil {
			return nil, e
		}
		box.Queued = append(box.Queued, ReportSummary{id, "queued", info.ModTime().UTC(), ""})
	}
	if m == "delete_queued_report" {
		return nil, errors.New("找不到当前身份的待发送反馈")
	}
	return box, nil
}

func (r *Reporter) recoverableLocked(target string, anonymous bool) map[string]queuedReport {
	items := make(map[string]queuedReport)
	files, _ := os.ReadDir(r.outbox())
	for _, f := range files {
		if !f.Type().IsRegular() || !strings.HasSuffix(f.Name(), ".retry") {
			continue
		}
		path := filepath.Join(r.outbox(), f.Name())
		info, err := f.Info()
		if err != nil {
			continue
		}
		if time.Since(info.ModTime()) > staleIdentityAge {
			_ = removeFile(path)
			continue
		}
		if target == "" {
			continue
		}
		if _, err := os.Lstat(strings.TrimSuffix(path, ".retry") + ".json"); !errors.Is(err, os.ErrNotExist) {
			continue
		}
		raw, err := readRegularFile(path)
		var q queuedReport
		if err == nil && json.Unmarshal(raw, &q) == nil && q.Target == target && q.Anonymous == anonymous &&
			q.Request.Valid() && q.Request.Crash != nil && q.Request.ClientReportID+".retry" == f.Name() {
			items[q.Request.ClientReportID] = q
		}
	}
	return items
}

func (r *Reporter) resendCrash(ctx context.Context, clientID string) (any, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cfg, verified, err := r.config()
	if err != nil {
		return nil, err
	}
	unlock, err := reportLock(r.outbox(), outboxPatience)
	if err != nil {
		return nil, err
	}
	q, ok := r.recoverableLocked(targetKey(cfg, !verified), !verified)[clientID]
	unlock()
	if !ok {
		return nil, errors.New("当前身份没有可重发的崩溃副本")
	}
	q.Request.Sanitize()
	id, err := r.post(ctx, q)
	if err != nil {
		return nil, err
	}
	if err := r.record(q, "sent", id, false); err != nil {
		return nil, errors.New("已送达，本机回执保存失败")
	}
	return ReportResult{Status: "sent", ID: id, ClientReportID: clientID, Anonymous: !verified}, nil
}
