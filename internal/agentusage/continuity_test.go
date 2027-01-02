package agentusage

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func (f *fixture) restartCollector() {
	f.close()
	f.session = &session{Runtime: f.Runtime, status: f.initial()}
	f.evidence.RunID += "n"
	f.evidence.StartedAt = f.now
	f.PublishEvidence(f.evidence)
	check(f.t, f.open())
}

func TestConfirmedHistoryAtShutdown(t *testing.T) {
	for _, mode := range []string{"restart", "upgrade", "sleep", "reconnect"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			f.cfg.ScanInterval = 30 * time.Second
			f.step(0)
			f.write("a", meta+f.event("before", 8))
			f.step(15)
			switch mode {
			case "restart", "upgrade":
				if mode == "upgrade" {
					_, err := f.db.Exec("DROP TRIGGER forget_clock; DROP TABLE coverage_clock")
					check(t, err)
				}
				f.now = f.now.Add(time.Minute)
				f.restartCollector()
				f.step(0)
			case "sleep":
				f.step(90)
			case "reconnect":
				f.evidence.Revision += 2
				f.evidence.StartedAt = f.now.Add(2 * time.Second)
				f.PublishEvidence(f.evidence)
				f.step(2)
			}
			f.now = f.now.Add(4 * time.Second)
			f.finishIdle(t.Context())
			f.restartCollector()
			f.step(0)
			f.step(15)
			f.step(15)
			if len(f.batches) != 1 || len(f.batches[0].Events) != 1 {
				t.Fatal(f.batches)
			}
		})
	}
}

func TestSmallTimeCorrections(t *testing.T) {
	for _, jump := range []int{2, 5, 12, -2, -5, -8, -12} {
		t.Run(fmt.Sprint(jump), func(t *testing.T) {
			f := newFixture(t)
			real := f.now
			f.cfg.Steady = func() time.Time { return real }
			f.config.ServerTimeMs = real.UnixMilli()
			f.step(0)
			want := real.Add(time.Second)
			if jump < 0 {
				want = real.Add(14 * time.Second)
			}
			f.write("a", meta+f.event("before", int(want.Sub(real)/time.Second)))
			real = real.Add(15 * time.Second)
			f.config.ServerTimeMs = real.UnixMilli()
			f.step(15 + jump)
			real = real.Add(15 * time.Second)
			f.step(15)
			if len(f.batches) != 1 || len(f.batches[0].Events) != 1 || f.batches[0].Events[0].LoggedMs != want.UnixMilli() {
				t.Fatal(f.batches)
			}
		})
	}
}

func TestSamplingDelay(t *testing.T) {
	f := newFixture(t)
	start := f.now
	f.client.Client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/agent/v1/usage/config" {
			f.config.ServerTimeMs = start.Add(400 * time.Millisecond).UnixMilli()
			f.now = start.Add(800 * time.Millisecond)
		}
		return f.request(r)
	})
	f.step(0)
	f.write("a", meta+f.event("same", 1))
	f.step(2)
	if len(f.batches) != 1 || f.batches[0].Events[0].LoggedMs != start.Add(1800*time.Millisecond).UnixMilli() {
		t.Fatal(f.batches)
	}
}

func TestGapStatisticsStayWithinHosting(t *testing.T) {
	for _, mode := range []string{"restart", "resume", "resume-then-quit"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			f.cfg.StatusInterval = time.Second
			f.step(0)
			f.write("existing", meta)
			f.step(15)
			if mode != "restart" {
				f.PublishEnd(Evidence{RunID: f.evidence.RunID, Revision: 2})
				f.step(1)
				f.nonManaged = true
			}
			f.write("existing", f.event("one", 10)+f.event("two", 20))
			f.write("personal", strings.Replace(meta, "cg", "outside", 1)+f.event("three", 30))
			if mode == "restart" {
				f.now = f.now.Add(time.Minute)
				f.restartCollector()
			} else {
				f.step(60)
				f.nonManaged = false
				f.evidence.Revision = 3
				f.evidence.StartedAt = f.now
				f.PublishEvidence(f.evidence)
			}
			f.step(0)
			if mode == "resume-then-quit" {
				f.now = f.now.Add(5 * time.Second)
				f.finishIdle(t.Context())
			} else {
				f.step(15)
			}
			gaps, err := f.gaps()
			check(t, err)
			days, err := f.dailyObservations(f.now)
			check(t, err)
			if gaps.UnconfirmedTime != 0 || len(days) != 0 || len(f.batches) != 0 || f.Snapshot().PendingOutbox != 0 {
				t.Fatal(gaps, days, f.batches)
			}
			for _, report := range f.reports {
				if len(report.Days) != 0 || report.Gaps != nil && report.Gaps.UnconfirmedTime != 0 {
					t.Fatal(report)
				}
			}
		})
	}
}

func TestDailyObservations(t *testing.T) {
	f := newFixture(t)
	f.cfg.StatusInterval = time.Second
	f.step(0)
	f.step(15)
	f.evidence.Revision += 2
	f.evidence.GrantID = "next"
	f.client.DeviceID = "another"
	f.evidence.DeviceID = f.client.DeviceID
	f.evidence.ChatGPTAccountID = "next"
	f.PublishEvidence(f.evidence)
	f.step(1)
	old := meta + f.event("one", 1) + f.event("two", 2)
	other := strings.Replace(meta, "cg", "private-id", 1) + f.event("three", 1)
	current := strings.Replace(meta, "cg", "next", 1) + f.event("four", 1)
	f.write("a", old)
	f.write("b", other+strings.Replace(f.event("auto", 2), "gpt-5", "codex-auto-review", 1)+f.event("outside", -40))
	f.write("c", current)
	f.step(3)
	f.restartCollector()
	f.step(0)
	f.write("repacked", old)
	f.write("restored", other)
	f.step(3)
	data, err := json.Marshal(f.reports[len(f.reports)-1])
	check(t, err)
	var snap struct {
		Days []struct {
			Start          int64 `json:"start_ms"`
			Previous       int64 `json:"previous_account"`
			Other, Matched int64
			PrevTokens     int64 `json:"previous_tokens"`
			OtherTokens    int64 `json:"other_tokens"`
			MatchedTokens  int64 `json:"matched_tokens"`
		}
	}
	check(t, json.Unmarshal(data, &snap))
	if len(snap.Days) != 1 {
		t.Fatal(string(data))
	}
	d := snap.Days[0]
	if d.Start == 0 || d.Previous != 2 || d.Other != 1 || d.Matched != 1 || d.PrevTokens != 24 || d.OtherTokens != 12 || d.MatchedTokens != 12 || len(f.batches) != 1 {
		t.Fatal(string(data), f.batches)
	}
	for _, v := range []string{"private-id", "gpt-5", "thread", f.root, "codex-auto-review"} {
		if strings.Contains(string(data), v) {
			t.Fatal(v)
		}
	}
}
