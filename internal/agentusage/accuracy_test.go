package agentusage

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

func TestServerClockDuringCollection(t *testing.T) {
	for _, skew := range []time.Duration{-30 * time.Minute, time.Hour} {
		t.Run(skew.String(), func(t *testing.T) {
			f := newFixture(t)
			server := f.now
			f.cfg.NowMono = func() time.Time { return server }
			f.cfg.Steady = f.cfg.NowMono
			f.now = f.now.Add(skew)
			f.evidence.StartedAt = f.now
			f.PublishEvidence(f.evidence)
			f.client.Client.Transport = transport(func(r *http.Request) (*http.Response, error) {
				res, err := f.request(r)
				res.Header.Set("Date", server.Format(http.TimeFormat))
				return res, err
			})
			f.step(0)
			for i, jump := range []time.Duration{0, -2 * time.Hour, 4 * time.Hour} {
				if jump != 0 {
					server = server.Add(15 * time.Second)
					f.now = f.now.Add(jump)
					f.step(15)
				}
				f.write(fmt.Sprint(i), meta+f.event(fmt.Sprint(i), 1))
				server = server.Add(2 * time.Second)
				f.step(2)
				if len(f.batches) != i+1 || f.batches[i].Events[0].LoggedMs != server.Add(-time.Second).UnixMilli() {
					t.Fatalf("pass %d: %+v", i, f.batches)
				}
			}
		})
	}
}

func TestConfirmedReconnectAndEnd(t *testing.T) {
	for _, end := range []string{"reconnect", "quit", "return", "changed", "expired", "uncertain"} {
		t.Run(end, func(t *testing.T) {
			f := newFixture(t)
			f.step(0)
			f.step(15)
			f.write("a", meta+f.event("last", 10))
			f.now = f.now.Add(14 * time.Second)
			e := f.evidence
			e.Revision++
			e.StartedAt = f.now
			if end == "reconnect" || end == "changed" {
				if end == "changed" {
					e.DeviceSeq++
				}
				f.PublishEvidence(e)
			} else {
				if end == "uncertain" {
					f.nonManaged = true
				}
				if end == "expired" {
					f.now = f.now.Add(24 * time.Hour)
				}
				f.PublishEvidence(Evidence{RunID: e.RunID, Revision: e.Revision})
				if end == "quit" {
					f.finishIdle(t.Context())
				}
			}
			f.step(0)
			f.step(15)
			want := 1
			if end == "changed" || end == "uncertain" || end == "expired" {
				want = 0
			}
			if len(f.batches) != want {
				t.Fatalf("got %v batches, want %d", len(f.batches), want)
			}
		})
	}
}

func TestOriginalQueueAfterLogin(t *testing.T) {
	f := newFixture(t)
	f.config.OriginReceipt = "first"
	f.reply = func(usage.UsageBatchRequest) (int, string, usage.UsageBatchResponse) {
		return 503, "5", usage.UsageBatchResponse{}
	}
	f.prepare(1)
	f.reply = nil
	f.PublishEvidence(Evidence{})
	f.client.DeviceID = "new"
	f.client.TenantID = "other"
	f.step(10)
	if len(f.batches) != 1 {
		t.Fatal("crossed login")
	}
	f.client.TenantID = f.evidence.TenantID
	f.config.OriginReceipt = "next"
	f.step(10)
	f.step(30)
	if len(f.batches) != 2 || f.batches[0].Events[0].EID != f.batches[1].Events[0].EID {
		t.Fatal(f.batches)
	}
	if f.batches[1].OriginReceipt != "first" {
		t.Fatal("missing original binding")
	}
}

func TestManagedGapCounts(t *testing.T) {
	f := newFixture(t)
	f.cfg.StatusInterval = time.Second
	f.step(0)
	f.step(3)
	e := f.evidence
	e.Revision++
	e.GrantID, e.AccountID, e.ChatGPTAccountID, e.ChatGPTUserID = "next", "other", "other-cg", "other-user"
	f.PublishEvidence(e)
	f.step(1)
	f.write("old", meta+f.event("1", 1)+f.event("2", 1))
	f.write("private", strings.ReplaceAll(meta, "cg", "private")+f.event("private", 1)+"{\"type\":\"token_usage_record\",bad}\n")
	f.step(2)
	raw, err := json.Marshal(f.reports[len(f.reports)-1])
	check(t, err)
	if !strings.Contains(string(raw), `"previous_account":2`) || strings.Contains(string(raw), "private") || f.reports[len(f.reports)-1].UnknownFormat != 0 || len(f.batches) != 0 {
		t.Fatal(string(raw))
	}
}

func TestLegacyAfterInitialScan(t *testing.T) {
	for _, half := range []bool{false, true} {
		t.Run(fmt.Sprint(half), func(t *testing.T) {
			f := newFixture(t)
			line := f.event("first", 0)
			cut := len(line)
			if half {
				cut /= 2
			}
			f.write("a", meta+line[:cut])
			f.step(0)
			f.write("a", line[cut:]+"{\"type\":\"response_item\",\"payload\":{\"type\":\"function_call_output\"}}\n")
			for range 480 {
				f.step(15)
			}
			f.write("a", legacyCount(f.now.Add(time.Second)))
			f.step(2)
			f.step(15)
			f.step(15)
			if len(f.batches) != 1 || len(f.batches[0].Events) != 1 || f.batches[0].Events[0].Source != usage.SourceLegacyTokenCount {
				t.Fatal(f.batches)
			}
		})
	}
}

func legacyCount(at time.Time) string {
	const n = `{"input_tokens":10,"output_tokens":2}`
	return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":%s,"total_token_usage":%s},"rate_limits":{"primary":{"used_percent":10}}}}`+"\n", at.Format(time.RFC3339Nano), n, n)
}

func TestFlushBeforeChangingLogin(t *testing.T) {
	f := newFixture(t)
	f.config.MaxBatchEvents = 1
	f.prepare(4)
	if f.Snapshot().PendingOutbox != 3 {
		t.Fatal(f.Snapshot())
	}
	f.PublishEvidence(Evidence{RunID: "run", Revision: 2})
	f.close()
	f.Start(t.Context())
	defer func() { f.Stop(); <-f.Done() }()
	f.Flush(t.Context())
	if f.Snapshot().PendingOutbox != 0 || len(f.batches) != 4 {
		t.Fatal(f.Snapshot(), len(f.batches))
	}
}

func TestClockStepWithBacklog(t *testing.T) {
	f := newFixture(t)
	f.cfg.ScanInterval = time.Minute
	server := f.now
	f.cfg.Steady = func() time.Time { return server }
	f.cfg.NowMono = f.cfg.Steady
	f.config.ServerTimeMs = server.UnixMilli()
	f.step(0)
	f.write("a", meta+f.event("before", 10))
	server = server.Add(15 * time.Second)
	f.step(15)
	f.now = f.now.Add(-time.Hour)
	f.write("a", f.event("after", 7))
	server = server.Add(15 * time.Second)
	f.config.ServerTimeMs = server.UnixMilli()
	f.step(15)
	server = server.Add(15 * time.Second)
	f.step(15)
	if got := f.Snapshot().CoveredSeconds24h; got != 45 {
		t.Fatalf("covered %d", got)
	}
	var times []int64
	for _, b := range f.batches {
		for _, e := range b.Events {
			times = append(times, e.LoggedMs)
		}
	}
	if len(times) != 2 || times[0] != f.evidence.StartedAt.Add(10*time.Second).UnixMilli() || times[1] != f.evidence.StartedAt.Add(22*time.Second).UnixMilli() {
		t.Fatal(times)
	}
}

func TestSwitchWithoutIdleTick(t *testing.T) {
	f := newFixture(t)
	f.step(0)
	f.step(15)
	f.write("end", meta+f.event("final", 5))
	f.now = f.now.Add(10 * time.Second)
	f.PublishEnd(Evidence{RunID: "run", Revision: 2})
	e := f.evidence
	e.Revision = 3
	e.GrantID, e.AccountID, e.ChatGPTAccountID, e.ChatGPTUserID = "second", "b", "b-cg", "b-user"
	f.PublishEvidence(e)
	f.step(1)
	f.step(15)
	if len(f.batches) != 1 || f.batches[0].Events[0].GrantID != f.evidence.GrantID {
		t.Fatal(f.batches)
	}
}

func TestGapSnapshotsStayScoped(t *testing.T) {
	f := newFixture(t)
	f.cfg.StatusInterval = time.Second
	f.step(0)
	f.write("a", meta+f.event("gap", 5))
	f.step(31)
	f.write("a", f.event("future", 120)+f.event("current", 1)+"{\"type\":\"token_usage_record\",bad}\n")
	f.reply = func(usage.UsageBatchRequest) (int, string, usage.UsageBatchResponse) {
		return 503, "60", usage.UsageBatchResponse{}
	}
	f.step(2)
	g := f.reports[len(f.reports)-1].Gaps
	if g == nil || g.Reason != "sync_error" || g.Format != 1 || g.Clock != 1 || g.PendingUpload != 1 || g.UnconfirmedTime != 1 {
		t.Fatal(g)
	}
	f.nonManaged = true
	f.step(2)
	if got := f.reports[len(f.reports)-1].Gaps; got.UnconfirmedHomes != 1 {
		t.Fatal(got)
	}
	f.nonManaged = false
	f.client.TenantID = "next"
	f.evidence.TenantID = "next"
	f.evidence.Revision++
	f.PublishEvidence(f.evidence)
	f.step(2)
	if got := f.reports[len(f.reports)-1].Gaps; got.PendingUpload != 0 || got.Clock != 0 || got.Format != 0 || got.UnconfirmedTime != 0 {
		t.Fatal(got)
	}
}

func TestTrustedSleepClock(t *testing.T) {
	f := newFixture(t)
	awake, steady := f.now, f.now
	f.cfg.Steady = func() time.Time { return steady }
	f.cfg.NowMono = func() time.Time { return awake }
	f.config.ServerTimeMs = steady.UnixMilli()
	f.evidence.DeadlineSteady = steady.Add(2 * time.Hour)
	f.PublishEvidence(f.evidence)
	f.step(0)
	f.now = f.now.Add(4 * time.Hour)
	steady = steady.Add(time.Hour)
	f.config.ServerTimeMs = steady.UnixMilli()
	f.step(0)
	f.write("a", meta+f.event("asleep", -5)+f.event("awake", 1))
	steady = steady.Add(15 * time.Second)
	awake = awake.Add(15 * time.Second)
	f.step(15)
	if len(f.batches) != 1 || len(f.batches[0].Events) != 1 || f.batches[0].Events[0].LoggedMs != steady.Add(-14*time.Second).UnixMilli() {
		t.Fatal(f.batches)
	}
	steady = steady.Add(2 * time.Hour)
	f.write("a", f.event("expired", 1))
	f.step(15)
	if len(f.batches) != 1 || f.prev != nil {
		t.Fatal("expired")
	}
}

func TestRetryAfterClockRejection(t *testing.T) {
	f := newFixture(t)
	f.reply = func(b usage.UsageBatchRequest) (int, string, usage.UsageBatchResponse) {
		return 200, "", usage.UsageBatchResponse{Rejected: []usage.RejectedEvent{{EID: b.Events[0].EID, Reason: "out_of_window"}}}
	}
	f.prepare(1)
	if f.Snapshot().PendingOutbox != 1 || f.Snapshot().DroppedOutbox != 0 {
		t.Fatal(f.Snapshot())
	}
	f.reply = nil
	f.step(2)
	if len(f.batches) != 2 || f.batches[0].Events[0] != f.batches[1].Events[0] || f.Snapshot().PendingOutbox != 0 {
		t.Fatal(f.batches)
	}
}

func TestOfflineRestartBeforeClockSample(t *testing.T) {
	f := newFixture(t)
	f.reply = func(usage.UsageBatchRequest) (int, string, usage.UsageBatchResponse) {
		return 503, "5", usage.UsageBatchResponse{}
	}
	f.prepare(1)
	f.close()
	f.now = f.now.Add(60 * 24 * time.Hour)
	f.session = &session{Runtime: f.Runtime, status: f.initial()}
	check(t, f.open())
	f.client.OK = false
	f.PublishEvidence(Evidence{})
	f.step(0)
	var n int
	check(t, f.db.QueryRow("SELECT count(*) FROM usage_outbox").Scan(&n))
	if n != 1 {
		t.Fatal(n)
	}
}

func TestDuplicateCleanupKeepsPending(t *testing.T) {
	f := newFixture(t)
	f.step(0)
	f.write("file", meta+legacyCount(f.now.Add(time.Second)))
	f.step(2)
	f.PublishEnd(Evidence{RunID: "run", Revision: 2})
	f.step(2)
	if f.settle == nil {
		t.Fatal("missing pending observation")
	}
	f.PublishEnd(Evidence{RunID: "run", Revision: 3})
	f.step(30)
	f.step(30)
	if len(f.batches) != 1 {
		t.Fatal(f.batches)
	}
}

func TestReplayDoesNotDelayNewDevice(t *testing.T) {
	f := newFixture(t)
	f.config.OriginReceipt = "old"
	f.reply = func(usage.UsageBatchRequest) (int, string, usage.UsageBatchResponse) {
		return 403, "60", usage.UsageBatchResponse{}
	}
	f.prepare(1)
	f.client.DeviceID = "new"
	f.evidence.DeviceID = "new"
	f.evidence.Revision += 2
	f.config.OriginReceipt = "current"
	f.PublishEvidence(f.evidence)
	f.step(2)
	f.reply = nil
	f.write("new", meta+f.event("new", 1))
	f.step(2)
	if len(f.batches) != 3 || f.batches[2].OriginReceipt != "" || f.Snapshot().PendingOutbox != 0 {
		t.Fatal(f.batches, f.Snapshot())
	}
}
