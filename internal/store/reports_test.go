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
	if err = s.ChangeError("platform", "client_report.update", id, &st, &note); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Reports(ReportFilter{ID: id})
	if err != nil || len(rows) != 1 || rows[0].AdminNote != note || string(rows[0].Payload) != string(r.Payload) {
		t.Fatal(rows, err)
	}
	if err = s.ChangeError("platform", "client_report.delete", id, nil, nil); err != nil {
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
	if err = s.ChangeError("platform", "server_error.resolve", "fp", nil, nil); err != nil {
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
	if a, b, err := s.ErrorSummary(); err != nil || a+b != 0 {
		t.Fatal(a, b, err)
	}
}
