package store

import (
	"errors"
	"testing"
	"time"
)

func TestReports(t *testing.T) {
	s := openTestStore(t)
	now := s.Now()
	s.now = func() time.Time { return now }
	r := ClientReport{Kind: "manual", Payload: []byte(`{"logs":"ok"}`)}
	id, dup, err := s.CreateReport("one", r)
	if err != nil || dup {
		t.Fatal(err)
	}
	if x, d, e := s.CreateReport("one", r); x != id || !d || e != nil {
		t.Fatal(x, d, e)
	}
	st, note := "resolved", "已处理"
	if err = s.ChangeReportVersioned("platform", "client_report.update", id, &st, &note, 1); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Reports(ReportFilter{ID: id})
	if err != nil || len(rows) != 1 || rows[0].AdminNote != note || string(rows[0].Payload) != string(r.Payload) {
		t.Fatal(rows, err)
	}
	if err = s.ChangeReportVersioned("platform", "client_report.delete", id, nil, nil, rows[0].Version); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		if _, _, err = s.CreateReport(NewID("key"), r); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err = s.CreateReport("last", r); !errors.Is(err, ErrReportLimit) {
		t.Fatal(err)
	}
	e := ServerError{Fingerprint: "fp", Level: "error", FirstSeen: now.Unix(), LastSeen: now.Unix(), Count: 2}
	if err = s.UpsertServerErrors([]ServerError{e}); err != nil {
		t.Fatal(err)
	}
	if err = s.ChangeError("platform", "server_error.resolve", "fp", ""); err != nil {
		t.Fatal(err)
	}
	if err = s.UpsertServerErrors([]ServerError{e}); err != nil {
		t.Fatal(err)
	}
	es, err := s.ServerErrors(ReportFilter{Status: "open"})
	if err != nil || len(es) != 1 || es[0].Count != 4 || !es[0].Reopened {
		t.Fatal(es, err)
	}
	now = now.Add(91 * 24 * time.Hour)
	if err = s.PruneErrors(); err != nil {
		t.Fatal(err)
	}
	if c, err := s.ErrorSummary(); err != nil || c != (ErrorCounts{}) {
		t.Fatal(c, err)
	}
}

func TestReportRollingLimits(t *testing.T) {
	s := openTestStore(t)
	now := s.Now()
	s.now = func() time.Time { return now }
	r := ClientReport{Kind: "manual", Payload: []byte("{}"), DeviceID: "device"}
	for range 5 {
		for range 20 {
			if _, _, err := s.CreateReport(NewID("request"), r); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := s.CreateReport("blocked", r); !errors.Is(err, ErrReportLimit) {
			t.Fatal(err)
		}
		now = now.Add(time.Hour)
	}
	if _, _, err := s.CreateReport("blocked", r); !errors.Is(err, ErrReportLimit) {
		t.Fatal(err)
	}
	now = now.Add(24 * time.Hour)
	if _, _, err := s.CreateReport("next-day", r); err != nil {
		t.Fatal(err)
	}
	r.DeviceID = ""
	for range 60 {
		r.ClientIP = NewID("ip")
		if _, _, err := s.CreateReport(NewID("request"), r); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := s.CreateReport("blocked", r); !errors.Is(err, ErrReportLimit) {
		t.Fatal(err)
	}
}

func TestReportPruneOrder(t *testing.T) {
	s := openTestStore(t)
	now := s.Now().Unix()
	_, err := s.db.Exec(`WITH RECURSIVE ids(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM ids WHERE n<=5000)
 INSERT INTO client_reports(id,request_hash,kind,status,created_at,updated_at) SELECT n,n,'manual',CASE WHEN n=5000 THEN 'resolved' ELSE 'new' END,?+n,? FROM ids`, now, now)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.PruneErrors(); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.Reports(ReportFilter{ID: "5000"}); err != nil || len(rows) != 0 {
		t.Fatal(err, rows)
	}
	if c, err := s.ErrorSummary(); err != nil || c.NewReports != 5000 {
		t.Fatal(c, err)
	}
}

func TestAnonymousRetentionDoesNotEvictDeviceReports(t *testing.T) {
	s := openTestStore(t)
	_, err := s.db.Exec(`WITH RECURSIVE ids(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM ids WHERE n<501)
 INSERT INTO client_reports(id,request_hash,kind,device_id,verified,created_at,updated_at)
 SELECT n,n,'manual',CASE WHEN n=1 THEN 'device' ELSE '' END,n=1,n,n FROM ids`)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.CreateReport("next", ClientReport{Kind: "manual", Payload: []byte("{}")}); err != nil {
		t.Fatal(err)
	}
	var anonymous, device, oldest int
	if err = s.db.QueryRow(`SELECT sum(verified=0),sum(verified=1),sum(id='2') FROM client_reports`).Scan(&anonymous, &device, &oldest); err != nil || anonymous != 500 || device != 1 || oldest != 0 {
		t.Fatal(anonymous, device, oldest, err)
	}
}

func TestInboxVersionsAndAudit(t *testing.T) {
	s := openTestStore(t)
	r := ClientReport{Kind: "manual", Payload: []byte("{}")}
	id, _, err := s.CreateReport("first", r)
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := s.CreateReport("second", r)
	if err != nil {
		t.Fatal(err)
	}
	batch := SeenBatch{Reports: []ReportRevision{{id, 1}, {other, 1}}}
	note := "other admin"
	if err = s.ChangeReportVersioned("platform", "client_report.update", other, nil, &note, 1); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err = s.MarkErrorsSeen(batch); err != nil {
			t.Fatal(err)
		}
	}
	logs, total, err := s.AuditLogsPage(HistoryFilter{TargetType: "client_report"})
	if err != nil || total != 3 {
		t.Fatal(logs, err)
	}
	status := "resolved"
	if err = s.ChangeReportVersioned("platform", "client_report.update", id, &status, nil, 1); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if err = s.ChangeReportVersioned("platform", "client_report.update", id, &status, nil, 2); err != nil {
		t.Fatal(err)
	}
	if _, err = s.MarkErrorsSeen(batch); err != nil {
		t.Fatal(err)
	}
	rows, total, err := s.ReportsPage(ReportFilter{OpenFirst: true}, 0)
	if err != nil || total != 2 || rows[0].ID != other || rows[0].Status != "new" || rows[0].AdminNote != note || rows[1].Status != "resolved" {
		t.Fatal(rows, err)
	}
	rows, total, err = s.ReportsPage(ReportFilter{IDs: []string{id}}, 0)
	if err != nil || total != 1 || rows[0].ID != id || rows[0].Payload != nil {
		t.Fatal(rows, err)
	}
	if _, n, err := s.AuditLogsPage(HistoryFilter{TargetType: "client_report"}); err != nil || n != 4 {
		t.Fatal(n, err)
	}
}

func TestServerInboxLegacyAndPrune(t *testing.T) {
	s := openTestStore(t)
	if _, err := s.db.Exec(`INSERT INTO server_errors(fingerprint,level,component,message,first_seen,last_seen) VALUES('legacy','error','test','m',1,1)`); err != nil {
		t.Fatal(err)
	}
	row := func(status string) ServerError {
		t.Helper()
		es, err := s.ServerErrors(ReportFilter{Status: status})
		if err != nil || len(es) != 1 {
			t.Fatal(es, err)
		}
		return es[0]
	}
	e := row("new")
	batch := SeenBatch{Errors: []ErrorRevision{{e.Fingerprint, e.Version}}}
	if _, err := s.MarkErrorsSeen(batch); err != nil {
		t.Fatal(err)
	}
	if seen := row("triaged"); !seen.Seen || seen.Version != e.Version {
		t.Fatal(seen)
	}
	if err := s.ChangeError("platform", "server_error.resolve", "legacy", e.Version); err != nil {
		t.Fatal(err)
	}
	if err := s.ChangeError("platform", "server_error.reopen", "legacy", row("resolved").Version); err != nil {
		t.Fatal(err)
	}
	if _, n, err := s.AuditLogsPage(HistoryFilter{TargetType: "server_error"}); err != nil || n != 2 {
		t.Fatal(n, err)
	}
	if err := s.PruneErrors(); err != nil {
		t.Fatal(err)
	}
	var markers int
	if err := s.db.QueryRow("SELECT count(*) FROM meta WHERE key GLOB 'error-inbox:*'").Scan(&markers); err != nil || markers != 0 {
		t.Fatal(markers, err)
	}
}
