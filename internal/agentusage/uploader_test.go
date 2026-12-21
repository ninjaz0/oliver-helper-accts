package agentusage

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

func (f *fixture) prepare(n int) {
	f.step(0)
	data := meta
	for i := range n {
		data += f.event(fmt.Sprint(i), 1)
	}
	f.write("a", data)
	f.step(2)
}

func TestTerminalACKs(t *testing.T) {
	f := newFixture(t)
	f.reply = func(b usage.UsageBatchRequest) (int, string, usage.UsageBatchResponse) {
		return 200, "", usage.UsageBatchResponse{Accepted: []string{b.Events[0].EID}, Duplicate: []string{b.Events[1].EID}, Rejected: []usage.RejectedEvent{{EID: b.Events[2].EID, Reason: "permanent"}}}
	}
	f.prepare(3)
	f.step(2)
	if len(f.batches) != 1 || f.Snapshot().PendingOutbox != 0 || f.Snapshot().DroppedOutbox != 1 {
		t.Fatal(f.Snapshot())
	}
}

func TestDeferredFastClockKeepsOriginalEID(t *testing.T) {
	f := newFixture(t)
	f.reply = func(b usage.UsageBatchRequest) (int, string, usage.UsageBatchResponse) {
		return 200, "", usage.UsageBatchResponse{Deferred: []string{b.Events[0].EID}}
	}
	f.prepare(1)
	if len(f.batches) != 1 || f.Snapshot().PendingOutbox != 1 || f.Snapshot().LastError != "" {
		t.Fatal(f.Snapshot())
	}
	f.reply = nil
	f.step(2)
	if len(f.batches) != 2 || f.batches[1].Events[0].EID != f.batches[0].Events[0].EID || f.Snapshot().PendingOutbox != 0 || f.Snapshot().DroppedOutbox != 0 {
		t.Fatal(f.Snapshot())
	}
}

func TestStaleKey(t *testing.T) {
	f := newFixture(t)
	f.reply = func(b usage.UsageBatchRequest) (int, string, usage.UsageBatchResponse) {
		f.config.KeyVersion = 2
		f.config.DedupKey = strings.Repeat("cd", 32)
		return 200, "", usage.UsageBatchResponse{StaleKey: true}
	}
	f.prepare(2)
	if f.configCalls != 2 || f.Snapshot().PendingOutbox != 0 || f.version != 2 || f.Snapshot().DroppedOutbox != 2 {
		t.Fatal(f.Snapshot())
	}
	f.reply = nil
	f.write("a", f.event("new", 1))
	f.step(2)
	if len(f.batches) != 2 || f.batches[1].KeyVersion != 2 {
		t.Fatal(f.batches)
	}
}

func TestSplitAndPoison(t *testing.T) {
	f := newFixture(t)
	f.reply = func(b usage.UsageBatchRequest) (int, string, usage.UsageBatchResponse) {
		return 413, "", usage.UsageBatchResponse{}
	}
	f.prepare(4)
	if len(f.batches) != 3 || len(f.batches[1].Events) != 2 || len(f.batches[2].Events) != 1 || f.Snapshot().PendingOutbox != 3 {
		t.Fatal(f.batches)
	}
	f.reply = nil
	for range 3 {
		f.step(2)
	}
	if f.Snapshot().PendingOutbox != 0 || f.Snapshot().DroppedOutbox != 1 {
		t.Fatal(f.Snapshot())
	}
}

func TestRetryAfterAndAuth(t *testing.T) {
	for _, code := range []int{429, 503, 401, 403} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			f := newFixture(t)
			f.reply = func(b usage.UsageBatchRequest) (int, string, usage.UsageBatchResponse) {
				return code, "50", usage.UsageBatchResponse{}
			}
			f.prepare(1)
			f.reply = nil
			f.step(25)
			f.step(24)
			if len(f.batches) != 1 || f.Snapshot().PendingOutbox != 1 || !f.Snapshot().EnabledByServer || !f.ev.Load().Active {
				t.Fatal(f.Snapshot())
			}
			f.step(1)
			if len(f.batches) != 2 || f.Snapshot().PendingOutbox != 0 {
				t.Fatal(f.Snapshot())
			}
		})
	}
}

func TestPausedByServer(t *testing.T) {
	f := newFixture(t)
	f.config.Enabled = false
	f.prepare(1)
	if len(f.batches) > 0 || f.Snapshot().PendingOutbox != 0 || f.Snapshot().State != usage.StatePausedByServer || f.Snapshot().EnabledByServer {
		t.Fatal(f.Snapshot())
	}
	f.close()
	f.session = &session{Runtime: f.Runtime, status: f.initial()}
	check(t, f.open())
	f.client.OK = false
	f.step(2)
	if f.Snapshot().EnabledByServer {
		t.Fatal("lost pause on restart")
	}
	f.client.OK = true
	f.config.Enabled = true
	f.step(2)
	f.step(2)
	f.step(2)
	if len(f.batches) > 0 || f.Snapshot().State != usage.StateActive {
		t.Fatal(f.Snapshot())
	}
}

func TestNamespaceIsolation(t *testing.T) {
	f := newFixture(t)
	f.reply = func(b usage.UsageBatchRequest) (int, string, usage.UsageBatchResponse) {
		return 429, "1", usage.UsageBatchResponse{}
	}
	f.prepare(1)
	f.reply = nil
	f.client.TenantID = "second"
	f.step(2)
	if len(f.batches) != 1 {
		t.Fatal("sent with different credentials")
	}
	f.evidence.TenantID = "second"
	f.PublishEvidence(f.evidence)
	f.step(2)
	f.step(2)
	if len(f.batches) != 1 || f.Snapshot().PendingOutbox != 0 || f.configCalls != 2 {
		t.Fatal(f.Snapshot())
	}
	f.write("a", f.event("second", 1))
	f.step(2)
	if len(f.batches) != 2 || len(f.batches[1].Events) != 1 {
		t.Fatal(f.batches)
	}
}

func TestWaitingForConfig(t *testing.T) {
	f := newFixture(t)
	f.client.OK = false
	f.prepare(1)
	if len(f.batches) != 0 || f.Snapshot().CoveredSeconds24h != 2 {
		t.Fatal(f.Snapshot())
	}
	f.client.OK = true
	f.step(2)
	if len(f.batches) != 1 {
		t.Fatal(f.Snapshot())
	}
}

func TestBatchLimits(t *testing.T) {
	f := newFixture(t)
	f.step(0)
	f.limit = 100
	for i := range 10 {
		grant := fmt.Sprint(i)
		_, err := f.db.Exec("INSERT INTO usage_outbox VALUES(?,?,1,?,?,0)", f.ns, grant, f.now.UnixMilli(), []byte(fmt.Sprintf(`{"grantId":%q,"eid":%q}`, grant, grant)))
		check(t, err)
	}
	b, _, err := f.batch()
	check(t, err)
	if len(b.Events) != usage.MaxBatchGrants {
		t.Fatal(len(b.Events))
	}
	_, err = f.db.Exec("UPDATE usage_outbox SET payload=?", []byte(fmt.Sprintf(`{"grantId":%q}`, strings.Repeat("g", 60000))))
	check(t, err)
	b, data, err := f.batch()
	check(t, err)
	if len(b.Events) != 2 || len(data) > usage.MaxBatchBytes {
		t.Fatal(len(b.Events), len(data))
	}
}

func TestCapacityAndAge(t *testing.T) {
	f := newFixture(t)
	tx, err := f.db.BeginTx(context.Background(), nil)
	check(t, err)
	defer tx.Rollback()
	_, err = tx.Exec(`WITH RECURSIVE seq(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM seq WHERE n<100001)
 INSERT INTO usage_outbox SELECT 'ns',CAST(n AS TEXT),1,?+n,x'00',0 FROM seq`, f.now.UnixMilli())
	check(t, err)
	_, err = tx.Exec("INSERT INTO usage_outbox VALUES('ns','expired',1,?,x'00',0)", f.now.Add(-45*24*time.Hour).UnixMilli())
	check(t, err)
	check(t, f.prune(tx, f.now))
	var n, d int
	check(t, tx.QueryRow("SELECT count(*),(SELECT dropped_outbox FROM ns_stats WHERE target_ns='ns') FROM usage_outbox").Scan(&n, &d))
	if n != 100000 || d != 2 {
		t.Fatal(n, d)
	}
}

func TestDroppedOutboxIsNamespaceLocal(t *testing.T) {
	f := newFixture(t)
	_, err := f.db.Exec("INSERT INTO meta VALUES('dropped_outbox_count','99')")
	check(t, err)
	f.close()
	f.session = &session{Runtime: f.Runtime, status: f.initial()}
	check(t, f.open())
	f.cfg.StatusInterval = time.Second
	f.step(0)
	if f.Snapshot().DroppedOutbox != 0 || len(f.reports) != 1 || f.reports[0].DroppedOutbox != 0 {
		t.Fatal("legacy aggregate attributed", f.Snapshot())
	}
	tenantA := f.ns
	_, err = f.db.Exec("INSERT INTO usage_outbox VALUES(?, 'old',1,?,x'00',0)", tenantA, f.now.Add(-45*24*time.Hour).UnixMilli())
	check(t, err)
	f.step(2)
	if f.Snapshot().DroppedOutbox != 1 || len(f.reports) != 2 || f.reports[1].DroppedOutbox != 1 {
		t.Fatal(f.Snapshot(), f.reports)
	}
	f.client.TenantID = "second"
	f.evidence.TenantID = "second"
	f.evidence.Revision++
	f.PublishEvidence(f.evidence)
	// Pruning another tenant's rows while B is bound must charge only A.
	_, err = f.db.Exec("INSERT INTO usage_outbox VALUES(?, 'older',1,?,x'00',0)", tenantA, f.now.Add(-46*24*time.Hour).UnixMilli())
	check(t, err)
	f.step(2)
	if f.ns == tenantA || f.Snapshot().DroppedOutbox != 0 || len(f.reports) != 3 || f.reports[2].DroppedOutbox != 0 {
		t.Fatal(f.Snapshot(), f.reports)
	}
	var count int
	check(t, f.db.QueryRow("SELECT dropped_outbox FROM ns_stats WHERE target_ns=?", tenantA).Scan(&count))
	if count != 2 {
		t.Fatal(count)
	}
}

func TestRetentionByNamespaceAfterRestart(t *testing.T) {
	f := newFixture(t)
	f.config.AcceptWindowSeconds = 7 * 86400
	f.step(0)
	short := f.ns
	f.close()
	f.session = &session{Runtime: f.Runtime, status: f.initial()}
	check(t, f.open())
	tx, err := f.db.Begin()
	check(t, err)
	defer tx.Rollback()
	for ns, days := range map[string]int{short: 6, "default": 44} {
		for _, extra := range []int{0, 1} {
			end := f.now.Add(-time.Duration(days)*24*time.Hour).UnixMilli() - int64(extra)
			_, err = tx.Exec("INSERT INTO usage_outbox VALUES(?,?,1,?,x'00',0)", ns, fmt.Sprint(extra), end)
			check(t, err)
			_, err = tx.Exec("INSERT INTO auth_coverage VALUES(NULL,?,'home','1','g','a','cg','user',?,?,1)", ns, end-1, end)
			check(t, err)
		}
	}
	check(t, f.prune(tx, f.now))
	for _, ns := range []string{short, "default"} {
		var remaining, covered, dropped int
		check(t, tx.QueryRow(`SELECT (SELECT count(*) FROM usage_outbox WHERE target_ns=? AND eid='0'),
 (SELECT count(*) FROM auth_coverage WHERE target_ns=? AND home_key='home' AND closed=1), dropped_outbox FROM ns_stats WHERE target_ns=?`, ns, ns, ns).Scan(&remaining, &covered, &dropped))
		if remaining != 1 || covered != 1 || dropped != 1 {
			t.Fatal(ns, remaining, covered, dropped)
		}
	}
}

func TestBatch503RechecksPause(t *testing.T) {
	f := newFixture(t)
	f.reply = func(usage.UsageBatchRequest) (int, string, usage.UsageBatchResponse) {
		return 503, "5", usage.UsageBatchResponse{}
	}
	f.prepare(1)
	f.config.Enabled = false
	f.step(4)
	if f.configCalls != 1 {
		t.Fatal("early config retry")
	}
	f.step(1)
	if f.configCalls != 2 || f.Snapshot().State != usage.StatePausedByServer || len(f.batches) != 1 || f.Snapshot().PendingOutbox != 1 {
		t.Fatal(f.Snapshot())
	}
}

func TestStatusRetryDoesNotBlockBatch(t *testing.T) {
	f := newFixture(t)
	f.cfg.StatusInterval = time.Second
	f.client.Client.Transport = transport(func(req *http.Request) (*http.Response, error) {
		resp, err := f.request(req)
		if req.URL.Path == "/agent/v1/usage/status" {
			resp.StatusCode = 429
			resp.Header.Set("Retry-After", "120")
		}
		return resp, err
	})
	f.prepare(1)
	f.step(2)
	if len(f.reports) != 1 || len(f.batches) != 1 || f.Snapshot().PendingOutbox != 0 || !f.retry.IsZero() {
		t.Fatal(f.Snapshot(), f.reports)
	}
	f.step(116)
	if len(f.reports) != 2 {
		t.Fatal(f.reports)
	}
}

func TestStatusDebounce(t *testing.T) {
	f := newFixture(t)
	f.step(0)
	for range 3 {
		f.step(15)
	}
	f.step(14)
	if len(f.reports) != 1 || f.Snapshot().State != usage.StateActive {
		t.Fatal(f.reports)
	}
	f.step(1)
	if len(f.reports) != 2 || f.reports[1].State != usage.StateActive {
		t.Fatal(f.reports)
	}
}

func TestRecheckReportsSameGrantBeforeStartupTimeout(t *testing.T) {
	f := newFixture(t)
	f.evidence.Mode = "share"
	f.PublishEvidence(f.evidence)
	f.step(0)
	for range 4 {
		f.step(15)
	}
	if len(f.reports) != 2 || f.lastState != usage.StateActive {
		t.Fatal(f.reports)
	}
	f.RequestStatus()
	f.RequestStatus()
	for range 3 {
		f.step(15)
	}
	if len(f.reports) != 2 {
		t.Fatal("bypassed debounce", f.reports)
	}
	f.step(15)
	if len(f.reports) != 3 || f.lastState != usage.StateActive || f.reports[2].CoveredSeconds24h != 120 {
		t.Fatal("missing fresh report or interrupted ownership", f.reports)
	}
	for range 12 {
		f.step(15)
	}
	if len(f.reports) != 3 {
		t.Fatal("rule change caused recurring rechecks", f.reports)
	}
}

func TestStatusConfirmsReactivatedBudgetWithinGrace(t *testing.T) {
	for _, tc := range []string{"manual_restart", "instant_replacement", "slow_identity", "retry"} {
		t.Run(tc, func(t *testing.T) {
			f := newFixture(t)
			f.cfg.ScanInterval = 30 * time.Second
			f.cfg.UploadInterval = 30 * time.Second
			f.evidence.Mode = "share"
			f.PublishEvidence(f.evidence)
			f.step(0)
			for range 4 {
				f.step(15)
			}
			if f.lastState != usage.StateActive || f.lastGrant != "grant" {
				t.Fatal("initial coverage not delivered", f.reports)
			}
			f.evidence.Revision++
			if tc == "manual_restart" {
				f.PublishEvidence(Evidence{Revision: f.evidence.Revision})
				f.step(1)
				if f.lastState != usage.StatePartial {
					t.Fatal("stopped device should report partial", f.reports)
				}
				f.evidence.Revision++
			}
			retried := false
			if tc == "retry" {
				f.client.Client.Transport = transport(func(req *http.Request) (*http.Response, error) {
					resp, err := f.request(req)
					if !retried && req.URL.Path == "/agent/v1/usage/status" && f.reports[len(f.reports)-1].State == usage.StateActive {
						retried = true
						resp.StatusCode = http.StatusServiceUnavailable
					}
					return resp, err
				})
			}
			f.evidence.GrantID, f.evidence.AccountID = "next", "other"
			f.evidence.ChatGPTAccountID, f.evidence.ChatGPTUserID = "new-cg", "new-user"
			f.PublishEvidence(f.evidence)
			f.nonManaged = tc == "slow_identity"
			f.step(1)
			if f.Snapshot().State != usage.StatePartial {
				t.Fatal("first probe cannot prove continuous coverage")
			}
			started := f.now
			for elapsed := 15; elapsed < 180 && f.lastGrant != "next"; elapsed += 15 {
				f.nonManaged = tc == "slow_identity" && elapsed < 90
				f.step(15)
			}
			if f.lastState != usage.StateActive || f.lastGrant != "next" || tc == "retry" && !retried {
				t.Fatalf("missing healthy report within 180s: %+v", f.reports)
			}
			want := map[string]time.Duration{"manual_restart": 60, "instant_replacement": 60, "slow_identity": 105, "retry": 90}
			if elapsed := f.now.Sub(started); elapsed != want[tc]*time.Second {
				t.Fatalf("unexpected confirmation time %v: %+v", elapsed, f.reports)
			}
		})
	}
}
