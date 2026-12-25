package agentusage

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type fixture struct {
	*session
	t           *testing.T
	now         time.Time
	evidence    Evidence
	root        string
	client      HTTPClientSnapshot
	config      usage.UsageConfigResponse
	batches     []usage.UsageBatchRequest
	reports     []usage.UsageStatusRequest
	reply       func(usage.UsageBatchRequest) (int, string, usage.UsageBatchResponse)
	nonManaged  bool
	configCalls int
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC), root: t.TempDir()}
	check(t, os.MkdirAll(filepath.Join(f.root, "sessions"), 0700))
	f.evidence = Evidence{Active: true, GrantID: "grant", AccountID: "acct", ChatGPTAccountID: "cg", ChatGPTUserID: "user", Mode: "lease", RunID: "run", Revision: 1,
		ServerURL: "https://unit.invalid", TenantID: "tenant", DeviceID: "device", StartedAt: f.now, DeadlineWall: f.now.Add(24 * time.Hour), DeadlineMono: f.now.Add(24 * time.Hour), Homes: []string{f.root}}
	f.client = HTTPClientSnapshot{OK: true, Client: &http.Client{Transport: transport(f.request)}, ServerURL: f.evidence.ServerURL, TenantID: "tenant", DeviceID: "device"}
	f.config = usage.UsageConfigResponse{Enabled: true, KeyVersion: 1, DedupKey: strings.Repeat("ab", 32), MaxBatchEvents: 100}
	clock := func() time.Time { return f.now }
	r := New(Config{StateDir: t.TempDir(), CollectorVersion: "1.0", Now: clock, NowMono: clock, ScanInterval: time.Second, UploadInterval: time.Second,
		Probe: func(path string, e Evidence) ProbeResult {
			return ProbeResult{Owned: true, NonManagedIdentity: f.nonManaged, GrantID: e.GrantID, AccountID: e.AccountID, ChatGPTAccountID: e.ChatGPTAccountID, ChatGPTUserID: e.ChatGPTUserID, Mode: e.Mode}
		}, HTTPProvider: func() HTTPClientSnapshot { return f.client }, HasStaleProcess: func(time.Time) (bool, bool) { return false, true }})
	r.PublishEvidence(f.evidence)
	f.session = &session{Runtime: r, status: r.initial()}
	check(t, f.open())
	t.Cleanup(func() { f.close(); r.Stop() })
	return f
}

func (f *fixture) request(req *http.Request) (*http.Response, error) {
	t := f.t
	code := 200
	var after string
	var result any
	switch req.URL.Path {
	case "/agent/v1/usage/config":
		if req.Method != "GET" {
			t.Fatal(req.Method)
		}
		f.configCalls++
		result = f.config
	case "/agent/v1/usage/batches":
		if req.Method != "POST" || req.Header.Get("Content-Encoding") != "" {
			t.Fatal("bad batch transport")
		}
		body, err := io.ReadAll(req.Body)
		check(t, err)
		if len(body) > usage.MaxBatchBytes || strings.Contains(string(body), "private") {
			t.Fatalf("invalid batch %d", len(body))
		}
		var b usage.UsageBatchRequest
		check(t, json.Unmarshal(body, &b))
		f.batches = append(f.batches, b)
		var res usage.UsageBatchResponse
		if f.reply != nil {
			code, after, res = f.reply(b)
		} else {
			for _, e := range b.Events {
				check(t, e.Validate())
				res.Accepted = append(res.Accepted, e.EID)
			}
		}
		result = res
	case "/agent/v1/usage/status":
		var st usage.UsageStatusRequest
		dec := json.NewDecoder(req.Body)
		dec.DisallowUnknownFields()
		check(t, dec.Decode(&st))
		check(t, st.Validate())
		f.reports = append(f.reports, st)
		result = struct{}{}
	default:
		t.Fatal(req.URL.Path)
	}
	raw, err := json.Marshal(result)
	check(t, err)
	return &http.Response{StatusCode: code, Header: http.Header{"Retry-After": []string{after}}, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
}

func (f *fixture) step(seconds int) {
	f.t.Helper()
	f.now = f.now.Add(time.Duration(seconds) * time.Second)
	check(f.t, f.tick(context.Background()))
}
func (f *fixture) write(name, data string) string {
	f.t.Helper()
	path := filepath.Join(f.root, "sessions", name+".jsonl")
	check(f.t, os.MkdirAll(filepath.Dir(path), 0700))
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	check(f.t, err)
	_, err = file.WriteString(data)
	check(f.t, err)
	check(f.t, file.Close())
	return path
}

const meta = `{"type":"session_meta","payload":{"id":"thread","creator_account_id":"cg","creator_user_id":"user","originator":"codex_cli_rs","base_instructions":"private"}}` + "\n"
const legacyMeta = `{"type":"session_meta","payload":{"id":"thread","originator":"codex_cli_rs"}}` + "\n"

func (f *fixture) event(id string, sec int) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"token_usage_record","payload":{"response_id":%q,"model":"gpt-5","usage":{"input_tokens":10,"output_tokens":2}}}`+"\n", f.now.Add(time.Duration(sec)*time.Second).Format(time.RFC3339Nano), id)
}

func TestBaselineDiscardAndTail(t *testing.T) {
	f := newFixture(t)
	f.write("a", meta+f.event("pre", 2)+"partial")
	f.step(0)
	var discard bool
	check(t, f.db.QueryRow("SELECT discard_until_lf FROM rollout_cursors").Scan(&discard))
	if !discard {
		t.Fatal("missing partial line flag")
	}
	f.write("a", "rest\n"+meta+f.event("before", -1)+f.event("private-response", 3))
	f.step(2)
	if len(f.batches) != 0 {
		t.Fatal("unconfirmed tail uploaded")
	}
	f.step(2)
	if len(f.batches) != 1 || len(f.batches[0].Events) != 1 {
		t.Fatal(f.batches, f.Snapshot())
	}
	e := f.batches[0].Events[0]
	id, err := usage.EventIDForResponse(f.key, "private-response")
	check(t, err)
	if e.EID != usage.EncodeEID(id) || e.Quality != usage.QualityObservedHigh || f.Snapshot().CoveredSeconds24h != 4 || f.Snapshot().PendingOutbox != 0 {
		t.Fatal(e, f.Snapshot())
	}
	f.step(1)
	if len(f.reports) != 1 || len(f.batches) != 1 {
		t.Fatal("duplicate batch or status")
	}
}

func TestEvidenceGaps(t *testing.T) {
	for _, kind := range []string{"revision", "inactive", "operation", "wall", "mono", "foreign", "account", "grant", "missed"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			f.step(0)
			f.write("a", meta+f.event("gap", 2))
			e := f.evidence
			elapsed := 5
			switch kind {
			case "revision":
				e.Revision += 2
			case "inactive":
				e.Active = false
			case "operation":
				e.OpInProgress = true
			case "wall":
				e.DeadlineWall = f.now.Add(time.Second)
			case "mono":
				e.DeadlineMono = f.now.Add(time.Second)
			case "foreign":
				f.nonManaged = true
			case "account":
				e.AccountID = "other"
			case "grant":
				e.GrantID = "other"
			case "missed":
				elapsed = 31
			}
			f.PublishEvidence(e)
			f.step(elapsed)
			f.nonManaged = false
			f.PublishEvidence(f.evidence)
			f.step(5)
			f.step(5)
			if len(f.batches) > 0 || f.Snapshot().PendingOutbox != 0 {
				t.Fatal(f.batches)
			}
		})
	}
}

func TestCreatorAndLegacy(t *testing.T) {
	for _, kind := range []string{"account", "user", "account-only", "user-only", "mixed", "global", "dedicated", "stale", "unknown", "nil", "fork", "origin", "downgrade"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			header := legacyMeta
			opts := LocalOptions{LegacyEstimation: true}
			switch kind {
			case "account":
				header = strings.Replace(meta, `"cg"`, `"foreign"`, 1)
			case "user":
				header = strings.Replace(meta, `"user"`, `"foreign"`, 1)
			case "account-only":
				header = strings.Replace(meta, `"creator_user_id":"user",`, "", 1)
			case "user-only":
				header = strings.Replace(meta, `"creator_account_id":"cg",`, "", 1)
			case "mixed":
				opts = LocalOptions{}
			case "dedicated":
				opts = LocalOptions{DedicatedHomes: []string{f.root}}
			case "stale":
				f.cfg.HasStaleProcess = func(time.Time) (bool, bool) { return true, true }
			case "unknown":
				f.cfg.HasStaleProcess = func(time.Time) (bool, bool) { return false, false }
			case "nil":
				f.cfg.HasStaleProcess = nil
			case "fork":
				header = strings.Replace(header, `"id":`, `"forked_from_id":"parent","id":`, 1)
			case "origin":
				header = strings.Replace(header, "codex_cli_rs", "other", 1)
			case "downgrade":
				f.nonManaged = true
				f.step(0)
				if len(f.Snapshot().AutoDowngradedHomes) != 1 {
					t.Fatal(f.Snapshot())
				}
				f.close()
				f.session = &session{Runtime: f.Runtime, status: f.initial()}
				check(t, f.open())
				f.nonManaged = false
			}
			f.SetLocalOptions(opts)
			f.step(0)
			f.write("a", header+f.event("r", 1))
			f.step(5)
			data, _ := json.Marshal(f.Snapshot())
			if strings.Contains(string(data), f.root) {
				t.Fatal("path leaked")
			}
			if kind == "global" || kind == "dedicated" {
				if len(f.batches) != 1 || f.batches[0].Events[0].Quality != usage.QualityObservedEstimated {
					t.Fatal(f.batches)
				}
			} else if len(f.batches) != 0 {
				t.Fatal(f.batches)
			}
		})
	}
}

func TestLegacyIdleAndArchive(t *testing.T) {
	f := newFixture(t)
	f.step(0)
	line := fmt.Sprintf(`{"type":"token_count","timestamp":%q,"info":{"last_token_usage":{"input_tokens":1,"output_tokens":2},"total_token_usage":{"input_tokens":1,"output_tokens":2}}}`+"\n", f.now.Add(time.Second).Format(time.RFC3339))
	p := f.write("dir/a", meta+line)
	f.step(2)
	archive := filepath.Join(f.root, "archived_sessions")
	check(t, os.Mkdir(archive, 0700))
	check(t, os.Rename(p, filepath.Join(archive, "a.jsonl")))
	f.step(15)
	if len(f.batches) > 0 {
		t.Fatal("flushed early")
	}
	f.step(15)
	if len(f.batches) != 1 || f.batches[0].Events[0].Source != usage.SourceLegacyTokenCount {
		t.Fatal(f.batches)
	}
}

func TestShareWithCompressedHistoryStillConfirmsLiveUsage(t *testing.T) {
	f := newFixture(t)
	f.cfg.ScanInterval = 30 * time.Second
	f.evidence.Mode = "share"
	f.PublishEvidence(f.evidence)
	for _, dir := range []string{"sessions/2026/12/19", "archived_sessions"} {
		path := filepath.Join(f.root, dir, "history.jsonl.zst")
		check(t, os.MkdirAll(filepath.Dir(path), 0700))
		check(t, os.WriteFile(path, []byte("compressed history"), 0600))
		before := f.now.Add(-time.Hour)
		check(t, os.Chtimes(path, before, before))
	}
	f.step(0)
	f.write("live", meta+f.event("current", 1))
	for range 13 {
		f.step(15)
	}
	if len(f.batches) != 1 || len(f.batches[0].Events) != 1 || f.Snapshot().CoveredSeconds24h != 195 {
		t.Fatalf("expected continuous coverage and one live event: %+v", f.Snapshot())
	}
	if len(f.reports) < 2 || f.reports[1].State != usage.StateActive || f.reports[1].CoveredSeconds24h >= 180 {
		t.Fatalf("live usage was uploaded but not confirmed within the startup window: %+v", f.reports)
	}
}

func TestCompressedChangeInCoverageIsNotSilentlyAccepted(t *testing.T) {
	f := newFixture(t)
	f.evidence.Mode = "share"
	f.PublishEvidence(f.evidence)
	path := filepath.Join(f.root, "sessions", "recent.jsonl.zst")
	check(t, os.WriteFile(path, []byte("unreadable"), 0600))
	before := f.now.Add(-time.Second)
	check(t, os.Chtimes(path, before, before))
	f.step(0)
	for range 4 {
		f.step(15)
	}
	if f.lastState != usage.StateActive {
		t.Fatal(f.reports)
	}
	check(t, os.Chtimes(path, f.now, f.now))
	for range 4 {
		f.step(15)
	}
	s := f.Snapshot()
	if s.State != usage.StatePartial || s.PartialReason != "compressed_in_window" || f.lastState != usage.StatePartial {
		t.Fatal("unverified archive was ignored", s, f.reports)
	}
	f.PublishEvidence(Evidence{Revision: 2})
	f.step(60)
	stopped := f.Snapshot()
	if stopped.PartialReason != "inactive" || stopped.LastManagedState != usage.StatePartial ||
		stopped.LastManagedReason != s.PartialReason || stopped.LastManagedReportAt != s.LastManagedReportAt || s.LastManagedReportAt == "" {
		t.Fatal("lost pre-stop health", stopped)
	}
}

func TestSymlinkAndPhysicalDedup(t *testing.T) {
	f := newFixture(t)
	f.evidence.Homes = append(f.evidence.Homes, f.root+"/.")
	f.PublishEvidence(f.evidence)
	f.step(0)
	p := f.write("a", meta+f.event("same", 1))
	check(t, os.Link(p, filepath.Join(f.root, "sessions", "b.jsonl")))
	check(t, os.WriteFile(p+".zst", []byte("binary"), 0600))
	check(t, os.Chtimes(p+".zst", f.now, f.now))
	f.step(2)
	var n int
	check(t, f.db.QueryRow("SELECT count(*) FROM rollout_cursors").Scan(&n))
	if n != 1 || f.compressed != 1 || f.Snapshot().CoveredSeconds24h != 2 {
		t.Fatal(n, f.compressed)
	}
	sessions := filepath.Join(f.root, "sessions")
	check(t, os.Rename(sessions, sessions+"-real"))
	if err := os.Symlink(sessions+"-real", sessions); err != nil {
		t.Skip(err)
	}
	f.write("c", meta+f.event("shadow", 1))
	f.step(2)
	if len(f.batches) != 1 {
		t.Fatal("shadow home read")
	}
}

func TestCorruptionRecovery(t *testing.T) {
	f := newFixture(t)
	f.close()
	p := filepath.Join(f.cfg.StateDir, "usage", "usage.db")
	check(t, os.WriteFile(p, []byte(strings.Repeat("damage", 100)), 0600))
	f.now = f.now.Add(time.Hour)
	f.write("a", meta+f.event("historical", 1))
	f.session = &session{Runtime: f.Runtime, status: f.initial()}
	check(t, f.open())
	backups, err := filepath.Glob(p + ".corrupt-*")
	check(t, err)
	if len(backups) != 1 || f.horizon != f.now.UnixMilli() {
		t.Fatal(backups, f.horizon)
	}
	f.step(0)
	f.step(2)
	if len(f.batches) != 0 {
		t.Fatal(f.batches)
	}
}

// The clock in a synctest bubble stands still while the worker uses the disk, so
// a slow computer cannot fail these tests. A worker that never ends still can.
func TestPanicIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		var count atomic.Int32
		r := New(Config{StateDir: t.TempDir(), ProbeInterval: time.Millisecond, Probe: func(string, Evidence) ProbeResult { panic("private") }, Now: func() time.Time { return f.now }, NowMono: func() time.Time { return f.now }, OnPanic: func(msg string) {
			if strings.Contains(msg, "private") {
				t.Error("unsanitized panic")
			}
			count.Add(1)
			panic("callback")
		}})
		r.PublishEvidence(f.evidence)
		r.Start(t.Context())
		select {
		case <-r.Done():
		case <-time.After(time.Minute):
			t.Fatal("runtime stuck")
		}
		if count.Load() != 3 || r.Snapshot().State != usage.StateDegraded {
			t.Fatal(count.Load(), r.Snapshot())
		}
	})
}

func TestLockAndAsyncStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		started := make(chan struct{}, 1)
		block := make(chan struct{})
		cfg := f.cfg
		cfg.Probe = func(string, Evidence) ProbeResult {
			started <- struct{}{}
			select {
			case <-block:
			case <-t.Context().Done(): // the test has failed
			}
			return ProbeResult{}
		}
		r := New(cfg)
		r.PublishEvidence(f.evidence)
		begin := time.Now()
		r.Start(t.Context())
		if time.Since(begin) != 0 {
			t.Fatal("Start blocked")
		}
		select {
		case <-started:
			t.Fatal("lock stolen")
		case <-time.After(150 * time.Millisecond):
		}
		f.close()
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("lock not acquired")
		}
		for range 100 {
			r.SetLocalOptions(LocalOptions{})
			r.PublishEvidence(f.evidence)
			_ = r.Snapshot()
		}
		begin = time.Now()
		r.Stop()
		if time.Since(begin) != 0 {
			t.Fatal("Stop blocked")
		}
		synctest.Wait()
		select {
		case <-r.Done():
			t.Fatal("stopped before the probe returned")
		default:
		}
		close(block)
		select {
		case <-r.Done():
		case <-time.After(time.Minute):
			t.Fatal("stop failed")
		}
	})
}

func TestEnrolledAfterGrantStop(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprint("restart=", restart), func(t *testing.T) {
			f := newFixture(t)
			f.reply = func(usage.UsageBatchRequest) (int, string, usage.UsageBatchResponse) {
				return 503, "5", usage.UsageBatchResponse{}
			}
			f.prepare(1)
			if f.Snapshot().PendingOutbox != 1 {
				t.Fatal(f.Snapshot())
			}
			f.reply = nil
			f.PublishEvidence(Evidence{Revision: 2})
			if restart {
				f.close()
				f.session = &session{Runtime: f.Runtime, status: f.initial()}
				check(t, f.open())
			}
			f.step(6)
			if len(f.batches) != 2 || f.batches[0].Events[0].EID != f.batches[1].Events[0].EID ||
				f.Snapshot().PendingOutbox != 0 || f.reports[len(f.reports)-1].State != usage.StatePartial {
				t.Fatal(f.batches, f.Snapshot())
			}
		})
	}
}

func TestFinalScanOnlyConfirmedCoverage(t *testing.T) {
	f := newFixture(t)
	f.cfg.ScanInterval = time.Minute
	f.step(0)
	f.write("tail", meta+f.event("confirmed", 10))
	f.step(15)
	if len(f.batches) != 0 {
		t.Fatal("unexpected early scan")
	}
	f.PublishEvidence(Evidence{Revision: 2})
	f.write("tail", f.event("after", 1))
	f.step(15)
	if len(f.batches) != 1 || len(f.batches[0].Events) != 1 || f.batches[0].Events[0].LoggedMs != f.now.Add(-20*time.Second).UnixMilli() {
		t.Fatal(f.batches)
	}
	f.write("later", meta+f.event("later", -25))
	f.step(60)
	if len(f.batches) != 1 {
		t.Fatal("continued scanning after stop")
	}
}

func TestInactiveDedicatedDowngrade(t *testing.T) {
	f := newFixture(t)
	f.PublishEvidence(Evidence{})
	f.SetLocalOptions(LocalOptions{DedicatedHomes: []string{f.root}})
	f.cfg.Probe = func(path string, e Evidence) ProbeResult {
		if path != f.root || e.Active || e.GrantID != "" {
			t.Fatal(path, e)
		}
		return ProbeResult{NonManagedIdentity: true}
	}
	f.step(0)
	var flag, count int
	check(t, f.db.QueryRow("SELECT downgraded,(SELECT count(*) FROM auth_coverage) FROM home_flags WHERE home_key=?", f.homeKey(f.root)).Scan(&flag, &count))
	if flag != 1 || count != 0 || len(f.Snapshot().AutoDowngradedHomes) != 1 {
		t.Fatal(flag, count, f.Snapshot())
	}
}

func TestEnrolledIdleSkipsHTTPProvider(t *testing.T) {
	f := newFixture(t)
	f.PublishEvidence(Evidence{RunID: "run", Revision: 1})
	f.cfg.HTTPProvider = func() HTTPClientSnapshot { t.Fatal("created idle client"); return HTTPClientSnapshot{} }
	f.cfg.Probe = func(string, Evidence) ProbeResult {
		t.Fatal("probed a mixed home while inactive")
		return ProbeResult{}
	}
	f.write("private", meta+f.event("personal", 1))
	f.step(0)
	f.step(2)
	var n int
	check(t, f.db.QueryRow("SELECT (SELECT count(*) FROM rollout_cursors)+(SELECT count(*) FROM auth_coverage)+(SELECT count(*) FROM usage_outbox)").Scan(&n))
	if n != 0 || len(f.batches) != 0 || len(f.reports) != 0 || f.configCalls != 0 {
		t.Fatal(n, f.Snapshot())
	}
}

func TestStaleWriterCannotDrainSuccessorQueue(t *testing.T) {
	f := newFixture(t)
	check(t, f.guardRun())
	f.reply = func(usage.UsageBatchRequest) (int, string, usage.UsageBatchResponse) {
		return 503, "5", usage.UsageBatchResponse{}
	}
	f.prepare(1)
	f.PublishEvidence(Evidence{RunID: "run", Revision: 2})
	_, err := f.db.Exec("UPDATE meta SET v='next' WHERE k='run_id'")
	check(t, err)
	if err := f.acknowledge(f.batches[0].Events, usage.UsageBatchResponse{Accepted: []string{f.batches[0].Events[0].EID}}); err == nil {
		t.Fatal("old writer deleted a queued row")
	}
	if _, err := f.db.Exec(saveBlockSQL, "h", "f", 0, 1, []byte("x")); err == nil {
		t.Fatal("old writer replaced a file digest")
	}
	var n int
	check(t, f.db.QueryRow("SELECT count(*) FROM usage_outbox").Scan(&n))
	if n != 1 {
		t.Fatal(n)
	}
}

func TestInactiveGlobalEstimationDowngradesLastHome(t *testing.T) {
	f := newFixture(t)
	f.SetLocalOptions(LocalOptions{LegacyEstimation: true})
	f.step(0)
	f.PublishEvidence(Evidence{Revision: 2})
	f.step(1)
	// A personal login can occur well after the grant closed.
	f.nonManaged = true
	f.step(15)
	if len(f.Snapshot().AutoDowngradedHomes) != 1 {
		t.Fatal(f.Snapshot())
	}
	f.close()
	f.session = &session{Runtime: f.Runtime, status: f.initial()}
	check(t, f.open())
	f.nonManaged = false
	f.evidence.Revision = 3
	f.PublishEvidence(f.evidence)
	f.step(1)
	f.write("mixed", legacyMeta+f.event("ambiguous", 1))
	f.write("managed", meta+f.event("verified", 1))
	f.step(2)
	if len(f.batches) != 1 || len(f.batches[0].Events) != 1 || f.batches[0].Events[0].Quality != usage.QualityObservedHigh {
		t.Fatal(f.batches)
	}
}

func TestLegacyProcessCheckOncePerTick(t *testing.T) {
	f := newFixture(t)
	f.SetLocalOptions(LocalOptions{LegacyEstimation: true})
	calls := 0
	f.cfg.HasStaleProcess = func(started time.Time) (bool, bool) {
		if !started.Equal(f.evidence.StartedAt) {
			t.Fatal(started)
		}
		calls++
		return calls > 2, true
	}
	f.step(0)
	for i := range 2 {
		for _, name := range []string{"a", "b"} {
			prefix := fmt.Sprint(name, i)
			f.write(prefix, legacyMeta+f.event(prefix+"1", 1)+f.event(prefix+"2", 1))
		}
		f.step(2)
		if calls != i+2 || len(f.batches) != 1 || len(f.batches[0].Events) != 4 {
			t.Fatal(calls, f.batches)
		}
	}
}

func TestHeartbeatDuringProbeAndScan(t *testing.T) {
	f := newFixture(t)
	probe := f.cfg.Probe
	f.cfg.Probe = func(path string, e Evidence) ProbeResult {
		e.DeadlineWall = e.DeadlineWall.Add(time.Minute)
		e.DeadlineMono = e.DeadlineMono.Add(time.Minute)
		f.PublishEvidence(e)
		return probe(path, e)
	}
	f.prepare(1)
	if len(f.batches) != 1 || f.Snapshot().CoveredSeconds24h != 2 {
		t.Fatal(f.batches, f.Snapshot())
	}
}

func TestIdleForeignQueueNoRequests(t *testing.T) {
	f := newFixture(t)
	f.reply = func(usage.UsageBatchRequest) (int, string, usage.UsageBatchResponse) {
		return 429, "5", usage.UsageBatchResponse{}
	}
	f.prepare(1)
	f.close()
	f.session = &session{Runtime: f.Runtime, status: f.initial()}
	check(t, f.open())
	f.PublishEvidence(Evidence{})
	f.client.TenantID = "other"
	before := len(f.reports)
	f.step(6)
	if f.configCalls != 1 || len(f.reports) != before || len(f.batches) != 1 || f.Snapshot().PendingOutbox != 0 {
		t.Fatal(f.Snapshot())
	}
	f.client.TenantID = f.evidence.TenantID
	f.reply = nil
	f.step(2)
	if len(f.batches) != 2 || f.Snapshot().PendingOutbox != 0 {
		t.Fatal(f.batches, f.Snapshot())
	}
}

func TestFinalStatusAfterStop(t *testing.T) {
	f := newFixture(t)
	f.step(0)
	for i := 0; i < 4; i++ {
		f.step(15)
	}
	if f.reports[len(f.reports)-1].State != usage.StateActive {
		t.Fatal("invalid precondition", f.reports)
	}
	f.PublishEvidence(Evidence{RunID: "run", Revision: 2})
	for i := 0; i < 50; i++ {
		f.step(15)
	}
	if f.reports[len(f.reports)-1].State == usage.StateActive {
		t.Errorf("12min+ after stop, local=%s, reports=%+v", f.Snapshot().State, f.reports)
	}
}

func TestEstimateAfterStaleProcess(t *testing.T) {
	f := newFixture(t)
	f.SetLocalOptions(LocalOptions{LegacyEstimation: true})
	stale := true
	f.cfg.HasStaleProcess = func(time.Time) (bool, bool) { return stale, true }
	f.step(0)
	f.write("a", legacyMeta+f.event("oldproc", 1))
	f.step(2)
	if len(f.batches) != 0 {
		t.Fatal("invalid precondition")
	}
	f.write("a", f.event("same-oldproc-last-response", 1))
	stale = false
	f.step(2)
	if len(f.batches) != 0 {
		t.Errorf("old pre-takeover Codex process exited before next scan, posted %+v", f.batches)
	}
	f.write("a", f.event("after-safe-probe", 1))
	f.step(2)
	if len(f.batches) != 1 || len(f.batches[0].Events) != 1 {
		t.Fatal(f.batches)
	}
}

func TestRejectedBatchDoesNotAdvanceSync(t *testing.T) {
	f := newFixture(t)
	f.reply = func(b usage.UsageBatchRequest) (int, string, usage.UsageBatchResponse) {
		return 200, "", usage.UsageBatchResponse{Rejected: []usage.RejectedEvent{{EID: b.Events[0].EID, Reason: "outside_grant_window"}}}
	}
	f.prepare(1)
	if f.Snapshot().LastSyncAt != "" {
		t.Errorf("all rejected, LastSyncAt=%s", f.Snapshot().LastSyncAt)
	}
}

func TestPendingAfterStop(t *testing.T) {
	for _, followup := range []bool{true, false} {
		t.Run(fmt.Sprint("response=", followup), func(t *testing.T) {
			f := newFixture(t)
			f.step(0)
			line := fmt.Sprintf(`{"type":"token_count","timestamp":%q,"info":{"last_token_usage":{"input_tokens":10,"output_tokens":2},"total_token_usage":{"input_tokens":10,"output_tokens":2}}}`+"\n", f.now.Add(time.Second).Format(time.RFC3339))
			f.write("a", meta+line)
			f.step(2)
			f.PublishEvidence(Evidence{RunID: "run", Revision: 2})
			f.step(2)
			if len(f.batches) != 0 {
				t.Fatal("flushed too early")
			}
			f.write("unrelated", meta+f.event("unrelated", -3))
			want := usage.SourceLegacyTokenCount
			if followup {
				f.write("a", f.event("confirmed-request", -3))
				// Even a matching backdated response is outside the frozen file.
			}
			f.step(30)
			f.step(30)
			if len(f.batches) != 1 || len(f.batches[0].Events) != 1 || f.batches[0].Events[0].Source != want {
				t.Fatal(f.batches)
			}
		})
	}
}

func TestLargeBaselineDefersNewFilesUntilConfig(t *testing.T) {
	f := newFixture(t)
	for i := 0; i < MaxRoundFiles+1; i++ {
		f.write(fmt.Sprintf("a%03d", i), "old\n")
	}
	f.client.Client.Transport = transport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/agent/v1/usage/config" && f.now.Before(f.evidence.StartedAt.Add(30*time.Second)) {
			return &http.Response{StatusCode: 503, Header: http.Header{"Retry-After": []string{"30"}}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		}
		return f.request(req)
	})
	f.step(0)
	p := f.write("z", meta+f.event("fresh", 1))
	check(t, os.Chtimes(p, f.now.Add(time.Second), f.now.Add(time.Second)))
	f.step(3)
	f.step(15)
	f.step(15)
	f.step(3)
	f.step(3)
	if len(f.batches) != 1 {
		t.Fatalf("new managed session created during multi-pass baseline with config unavailable, got batches=%d, health=%s", len(f.batches), f.Snapshot().State)
	}
}

func TestRuntimeWakesOnOwnershipAndOptionChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		probed := make(chan struct{}, 1)
		cfg := f.cfg
		cfg.StateDir = t.TempDir()
		cfg.ScanInterval, cfg.UploadInterval = time.Minute, time.Minute
		cfg.Probe = func(path string, ev Evidence) ProbeResult {
			if ev.Active {
				notify(probed)
			}
			return f.cfg.Probe(path, ev)
		}
		r := New(cfg)
		r.SetLocalOptions(LocalOptions{LegacyEstimation: true})
		r.Start(t.Context())
		defer func() { r.Stop(); <-r.Done() }()
		await := func(ch <-chan struct{}, why string) {
			t.Helper()
			select {
			case <-ch:
			case <-time.After(5 * time.Second):
				t.Fatal(why, r.Snapshot())
			}
		}
		await(r.Changes(), "missing idle state")
		if !r.Snapshot().LegacyEstimation {
			t.Fatal(r.Snapshot())
		}
		r.SetLocalOptions(LocalOptions{})
		await(r.Changes(), "settings did not wake collector")
		if r.Snapshot().LegacyEstimation {
			t.Fatal(r.Snapshot())
		}
		r.PublishEvidence(f.evidence)
		await(probed, "grant did not wake idle worker")
		heartbeat := f.evidence
		heartbeat.DeadlineWall = heartbeat.DeadlineWall.Add(time.Minute)
		r.PublishEvidence(heartbeat)
		select {
		case <-r.wake:
			t.Fatal("heartbeat rescheduled probe")
		default:
		}
	})
}

func TestRuntimeCoalescesVisibleChanges(t *testing.T) {
	r := New(Config{})
	defer r.Stop()
	st := r.Snapshot()
	st.PartialReason = "inactive"
	r.publish(st)
	if len(r.Changes()) != 0 {
		t.Fatal("first idle probe prompted desktop refresh")
	}
	st.CoveredSeconds24h++
	r.publish(st)
	if len(r.Changes()) != 0 {
		t.Fatal("elapsed coverage prompted desktop refresh")
	}
	st.PartialReason = "unconfirmed_coverage"
	r.publish(st)
	if len(r.Changes()) != 1 {
		t.Fatal("reason-only change did not refresh desktop")
	}
	<-r.Changes()
	st.PartialReason = ""
	st.State = usage.StateActive
	r.publish(st)
	st.LastSyncAt = "2026-12-20T10:00:00Z"
	r.publish(st)
	if len(r.Changes()) != 1 || r.Snapshot().LastSyncAt == "" {
		t.Fatal("missing latest status")
	}
	<-r.Changes()
	r.fail(usage.StateDegraded, "worker_panic")
	if len(r.Changes()) != 1 {
		t.Fatal("failed worker did not update desktop")
	}
}

func TestRuntimeReportsLocalCollectorFailures(t *testing.T) {
	r := New(Config{})
	defer r.Stop()
	for _, reason := range []string{"storage_unavailable", "collection_failed", "worker_panic"} {
		r.fail(usage.StatePartial, reason)
		if st := r.Snapshot(); st.PartialReason != "collector_error" || st.LastError != reason {
			t.Fatal(st)
		}
	}
	r.fail(usage.StateDegraded, "worker_panic")
	if st := r.Snapshot(); st.PartialReason != "collector_error" || st.State != usage.StateDegraded {
		t.Fatal(st)
	}
}

func TestPreviousManagedConversationRequiresFreshSession(t *testing.T) {
	f := newFixture(t)
	f.evidence.Mode = "share"
	f.PublishEvidence(f.evidence)
	f.step(0)
	f.write("old", meta+f.event("original", 1))
	f.step(2)
	f.evidence.Revision++
	f.evidence.GrantID, f.evidence.AccountID = "replacement", "new-account"
	f.evidence.ChatGPTAccountID, f.evidence.ChatGPTUserID = "new-cg", "new-user"
	f.PublishEvidence(f.evidence)
	f.step(1)
	f.write("personal", strings.Replace(meta, `"cg"`, `"private"`, 1)+f.event("private-use", 1))
	f.step(2)
	if f.Snapshot().NeedsNewSession || len(f.batches) != 1 {
		t.Fatal("private conversation should be ignored", f.Snapshot(), f.batches)
	}
	f.write("old", f.event("continued", 1))
	f.step(2)
	if got := f.Snapshot(); !got.NeedsNewSession || got.State != usage.StatePartial || len(f.batches) != 1 {
		t.Fatal("old conversation attributed to new grant or gap not signalled", got, f.batches)
	}
	f.write("fresh", strings.NewReplacer(`"cg"`, `"new-cg"`, `"user"`, `"new-user"`).Replace(meta)+f.event("fresh", 1))
	f.step(2)
	if got := f.Snapshot(); got.NeedsNewSession || got.State != usage.StateActive || len(f.batches) != 2 || f.batches[1].Events[0].GrantID != "replacement" {
		t.Fatal("new conversation must resume accounting", got, f.batches)
	}
}
