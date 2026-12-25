package agentusage

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

func TestCursorAndOutboxRollbackTogether(t *testing.T) {
	f := newFixture(t)
	f.step(0)
	f.write("a", meta+f.event("a", 1))
	_, err := f.db.Exec(`CREATE TRIGGER lost_write BEFORE INSERT ON rollout_cursors BEGIN SELECT RAISE(ABORT,'cursor failure'); END`)
	check(t, err)
	f.now = f.now.Add(2 * time.Second)
	if err = f.tick(context.Background()); err == nil {
		t.Fatal("expected cursor failure")
	}
	var count int
	check(t, f.db.QueryRow("SELECT count(*) FROM usage_outbox").Scan(&count))
	if count != 0 {
		t.Fatal("outbox escaped rollback")
	}
	_, err = f.db.Exec("DROP TRIGGER lost_write")
	check(t, err)
	f.step(2)
	if len(f.batches) != 1 {
		t.Fatal(f.batches)
	}
}

func TestBudgetsAndGiantLine(t *testing.T) {
	f := newFixture(t)
	for i := range MaxRoundFiles + 1 {
		f.write(fmt.Sprintf("%03d", i), "old\n")
	}
	f.step(0)
	var n int
	check(t, f.db.QueryRow("SELECT count(*) FROM rollout_cursors").Scan(&n))
	if n != MaxRoundFiles {
		t.Fatal(n)
	}
	f.step(2)
	check(t, f.db.QueryRow("SELECT count(*) FROM rollout_cursors").Scan(&n))
	if n != MaxRoundFiles+1 {
		t.Fatal(n)
	}
	f.write("large", meta+f.event("first", 1))
	f.write("large", `{"type":"response_item","body":"`+strings.Repeat("x", MaxRoundBytes+1024)+`"}`+"\n"+f.event("second", 1))
	f.step(2)
	var more bool
	var off int64
	check(t, f.db.QueryRow("SELECT needs_continue,committed_offset FROM rollout_cursors WHERE observed_size>?", MaxRoundBytes).Scan(&more, &off))
	if !more || off > MaxRoundBytes {
		t.Fatal(off, more)
	}
	f.step(2)
	f.step(2)
	if len(f.batches) != 2 || len(f.batches[0].Events) != 1 || len(f.batches[1].Events) != 1 {
		t.Fatal(f.batches)
	}
}

func TestSizeOnlyAndReplacement(t *testing.T) {
	f := newFixture(t)
	f.step(0)
	p := f.write("a", meta+f.event("first", 1))
	info, err := os.Stat(p)
	check(t, err)
	f.step(2)
	f.write("a", f.event("second", 1))
	check(t, os.Chtimes(p, info.ModTime(), info.ModTime()))
	f.step(2)
	check(t, os.WriteFile(p, []byte(meta+f.event("third", 1)), 0600))
	f.step(2)
	check(t, os.WriteFile(p, []byte(strings.Replace(meta, "private", "different", 1)+f.event("fourth", 1)), 0600))
	f.step(2)
	if len(f.batches) != 4 {
		t.Fatal(f.batches)
	}
}

func TestPrivateState(t *testing.T) {
	f := newFixture(t)
	f.step(0)
	f.write("a", strings.Replace(meta, `"user"`, `"private@email.invalid"`, 1)+f.event("raw-private-response", 1))
	f.step(2)
	if len(f.batches) > 0 {
		t.Fatal(f.batches)
	}
	p := filepath.Join(f.cfg.StateDir, "usage", "usage.db")
	data, err := os.ReadFile(p)
	check(t, err)
	for _, s := range []string{f.root, "private", f.config.DedupKey} {
		if bytes.Contains(data, []byte(s)) {
			t.Fatal("private data in database")
		}
	}
}

func TestPersonalHasNoTraffic(t *testing.T) {
	f := newFixture(t)
	f.PublishEvidence(Evidence{Homes: []string{f.root}})
	f.cfg.Probe = func(string, Evidence) ProbeResult { t.Fatal("probed inactive home"); return ProbeResult{} }
	f.write("a", meta+f.event("personal", 1))
	f.step(0)
	f.step(2)
	var count int
	check(t, f.db.QueryRow("SELECT count(*) FROM rollout_cursors").Scan(&count))
	if count != 0 || len(f.batches) > 0 || len(f.reports) > 0 || f.configCalls > 0 {
		t.Fatal("personal collection")
	}
}

func TestColdFilesSkippedAfterInitialization(t *testing.T) {
	f := newFixture(t)
	old := f.now.Add(-25 * time.Hour)
	p := f.write("old", "history\n")
	check(t, os.Chtimes(p, old, old))
	f.step(0)
	f.write("old", meta+f.event("copied", 1))
	check(t, os.Chtimes(p, old, old))
	archived := f.write("restored", meta+f.event("restored", 1))
	check(t, os.Chtimes(archived, old, old))
	f.write("recent", meta+f.event("new", 1))
	f.step(2)
	var n int
	check(t, f.db.QueryRow("SELECT count(*) FROM rollout_cursors").Scan(&n))
	if n != 2 || len(f.batches) != 1 || len(f.batches[0].Events) != 1 {
		t.Fatal(n, f.batches)
	}
}

func TestAppendToPreexistingManagedSession(t *testing.T) {
	f := newFixture(t)
	f.write("a", meta+f.event("pre", -100))
	f.step(0)
	f.write("a", f.event("new", 1))
	f.step(3)
	f.step(3)
	if len(f.batches) != 1 || len(f.batches[0].Events) != 1 {
		t.Fatalf("preexisting managed session with one post-baseline record, got batches=%d, health=%s", len(f.batches), f.Snapshot().State)
	}
}

func TestNewSessionDuringMultiRoundBaseline(t *testing.T) {
	f := newFixture(t)
	for i := 0; i < MaxRoundFiles+1; i++ {
		f.write(fmt.Sprintf("a%03d", i), "old\n")
	}
	f.step(0)
	p := f.write("z", meta+f.event("fresh", 1))
	check(t, os.Chtimes(p, f.now.Add(time.Second), f.now.Add(time.Second)))
	f.step(3)
	f.step(3)
	if len(f.batches) != 1 {
		t.Fatalf("new managed session created during multi-pass baseline: got batches=%d, health=%s", len(f.batches), f.Snapshot().State)
	}
}

func TestUnattributedMetadataNotPersisted(t *testing.T) {
	f := newFixture(t)
	f.step(0)
	f.write("personal", strings.Replace(legacyMeta, "thread", "personal-thread-id", 1)+`{"type":"turn_context","payload":{"model":"private-model"}}`+"\n"+f.event("not-managed", 1))
	f.step(2)
	var state string
	check(t, f.db.QueryRow("SELECT parser_state FROM rollout_cursors").Scan(&state))
	if strings.Contains(state, "personal-thread-id") || strings.Contains(state, "private-model") {
		t.Errorf("private data saved under default policy: %s", state)
	}
}

func TestSessionResumesAfterSwitchBack(t *testing.T) {
	f := newFixture(t)
	f.step(0)
	f.write("managed-A", meta+f.event("first", 1))
	f.step(2)
	e := f.evidence
	e.Revision++
	e.GrantID = "B"
	e.AccountID = "other"
	e.ChatGPTAccountID = "other-cg"
	e.ChatGPTUserID = "other-user"
	e.StartedAt = f.now.Add(time.Second)
	f.PublishEvidence(e)
	f.step(2)
	f.write("managed-A", f.event("other-account", 1))
	f.step(2)
	a := f.evidence
	a.Revision += 2
	a.StartedAt = f.now.Add(time.Second)
	f.PublishEvidence(a)
	f.step(2)
	f.write("managed-A", f.event("again", 1))
	f.step(2)
	if len(f.batches) != 2 || f.batches[1].Events[0].GrantID != a.GrantID {
		t.Errorf("return to A: got batches=%d, health=%s", len(f.batches), f.Snapshot().State)
	}
}

func TestFairContinuationAcrossTreesAndHomes(t *testing.T) {
	f := newFixture(t)
	other := t.TempDir()
	e := f.evidence
	e.Homes = append(e.Homes, other)
	f.PublishEvidence(e)
	f.step(0)
	for i := range MaxRoundFiles + 1 {
		f.write(fmt.Sprintf("a/%03d", i), meta+f.event(fmt.Sprint(i), 1))
	}
	last := f.write("z", meta+f.event("last", 1))
	for _, dir := range []string{filepath.Join(f.root, "archived_sessions", "nested"), filepath.Join(other, "sessions")} {
		check(t, os.MkdirAll(dir, 0700))
		check(t, os.WriteFile(filepath.Join(dir, "test.jsonl"), []byte(meta+f.event(filepath.Base(dir), 1)), 0600))
	}
	z := filepath.Join(other, "sessions", "zz.jsonl.zst")
	check(t, os.WriteFile(z, []byte("compressed"), 0600))
	check(t, os.Chtimes(z, f.now, f.now))
	f.step(2)
	st := f.Snapshot()
	if st.BacklogFiles != 4 || st.CoverageGapReason != "scan_budget" || st.OldestPendingAt != f.now.UTC().Format(time.RFC3339) || f.compressed != 1 {
		t.Fatal(st, f.compressed)
	}
	b, err := json.Marshal(st)
	check(t, err)
	for _, k := range []string{"backlogFiles", "oldestPendingAt", "coverageGapReason"} {
		if !bytes.Contains(b, []byte(k)) {
			t.Fatal(string(b))
		}
	}
	for i := range MaxRoundFiles {
		f.write(fmt.Sprintf("a/%03d", i), f.event(fmt.Sprintf("again%d", i), 1))
	}
	f.step(2)
	for _, p := range []string{last, filepath.Join(f.root, "archived_sessions", "nested", "test.jsonl"), filepath.Join(other, "sessions", "test.jsonl")} {
		key, _, info, err := FileIdentity(p)
		check(t, err)
		var offset int64
		check(t, f.db.QueryRow("SELECT committed_offset FROM rollout_cursors WHERE file_key=?", key).Scan(&offset))
		if offset != info.Size() {
			t.Fatal(p, offset)
		}
	}
	f.step(2)
	if st = f.Snapshot(); st.BacklogFiles != 0 || st.OldestPendingAt != "" || st.CoverageGapReason != "" || f.compressed != 1 {
		t.Fatal(st)
	}
}

func TestOversizedFileYieldsToSibling(t *testing.T) {
	f := newFixture(t)
	f.step(0)
	f.write("a", meta+strings.Repeat("x", MaxRoundBytes+500)+"\n"+f.event("big", 1))
	f.write("z", meta+f.event("small", 1))
	f.step(2)
	if got := f.Snapshot(); got.BacklogFiles != 2 || got.CoverageGapReason != "scan_budget" {
		t.Fatal(got)
	}
	f.step(2)
	if len(f.batches) != 1 || len(f.batches[0].Events) != 1 {
		t.Fatal(f.batches)
	}
	id, err := usage.EventIDForResponse(f.key, "small")
	check(t, err)
	if f.batches[0].Events[0].EID != usage.EncodeEID(id) {
		t.Fatal(f.batches)
	}
	f.step(2)
	if len(f.batches) != 2 || f.Snapshot().BacklogFiles != 0 {
		t.Fatal(f.batches, f.Snapshot())
	}
}

func TestScanLocalErrorAndParseRecovery(t *testing.T) {
	f := newFixture(t)
	f.step(0)
	bad := filepath.Join(f.root, "archived_sessions")
	check(t, os.WriteFile(bad, []byte("not a directory"), 0600))
	f.write("ok", meta+f.event("healthy", 1))
	f.step(2)
	if len(f.batches) != 1 || f.Snapshot().CoverageGapReason != "file_unreadable" {
		t.Fatal(f.batches, f.Snapshot())
	}
	check(t, os.Remove(bad))
	f.write("broken", meta+"{\"type\":\"token_usage_record\",bad}\n")
	f.write("ok", f.event("healthy2", 1))
	f.step(2)
	if st := f.Snapshot(); len(f.batches) != 2 || st.CoverageGapReason != "parse_gap" || st.UnknownFormat != 1 || st.State == usage.StateActive {
		t.Fatal(st)
	}
	f.step(2)
	if st := f.Snapshot(); st.State != usage.StateActive || st.CoverageGapReason != "" {
		t.Fatal(st)
	}
}

func TestSameSizeAndTimeReplacedInPlace(t *testing.T) {
	f := newFixture(t)
	f.step(0)
	p := f.write("a", meta+f.event("first", 1))
	info, err := os.Stat(p)
	check(t, err)
	f.step(2)
	check(t, os.WriteFile(p, []byte(meta+f.event("other", 1)), 0600))
	check(t, os.Chtimes(p, info.ModTime(), info.ModTime()))
	f.step(2)
	if len(f.batches) != 2 {
		t.Fatal(f.batches)
	}
}

// An append must not make a rewrite of the same partial block the new baseline.
func TestRewriteFollowedByAppend(t *testing.T) {
	f := newFixture(t)
	f.step(0)
	// Padding keeps the change away from the fingerprinted head and tail.
	pad := strings.Repeat("x", 9000) + "\n"
	p := f.write("a", meta+pad+f.event("first", 1)+pad)
	f.step(2)
	check(t, os.WriteFile(p, []byte(meta+pad+f.event("other", 1)+pad+f.event("later", 2)), 0600))
	f.step(2)
	f.step(2)
	seen := map[string]bool{}
	for _, b := range f.batches {
		for _, e := range b.Events {
			seen[e.EID] = true
		}
	}
	if len(seen) != 3 {
		t.Fatal("the rewritten event was missed", len(seen))
	}
}

func TestFrozenContinuation(t *testing.T) {
	for _, mode := range []string{"restart", "changed", "other-tenant", "replaced-home"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			f.cfg.ScanInterval = time.Minute
			f.SetLocalOptions(LocalOptions{LegacyEstimation: true})
			f.step(0)
			for i := range MaxRoundFiles + 1 {
				f.write(fmt.Sprintf("%03d", i), meta+f.event(fmt.Sprint(i), 1))
			}
			f.write("legacy", legacyMeta+f.event("unowned", 1))
			f.step(15)
			f.PublishEvidence(Evidence{RunID: "run", Revision: 2})
			f.step(1)
			if st := f.Snapshot(); st.BacklogFiles != 2 || st.CoverageGapReason != "closing_incomplete" || len(f.batches) != 1 || len(f.batches[0].Events) != 64 {
				t.Fatal(st, len(f.batches))
			}
			f.write("064", f.event("backdated", -10))
			f.write("new", meta+f.event("new", -10))
			switch mode {
			case "restart":
				f.close()
				f.session = &session{Runtime: f.Runtime, status: f.initial()}
				f.PublishEvidence(Evidence{RunID: "restart", Revision: 1})
				check(t, f.open())
			case "changed":
				f.PublishEvidence(Evidence{RunID: "run", Revision: 3})
			case "other-tenant":
				f.client.TenantID = "elsewhere"
			case "replaced-home":
				old := filepath.Join(t.TempDir(), "old")
				check(t, os.Rename(f.root, old))
				check(t, os.MkdirAll(f.root, 0700))
				check(t, os.Rename(filepath.Join(old, "sessions"), filepath.Join(f.root, "sessions")))
			}
			f.step(2)
			f.step(60)
			if mode == "restart" {
				if len(f.batches) != 2 || len(f.batches[1].Events) != 1 || f.batches[1].Events[0].GrantID != "grant" {
					t.Fatal(f.batches)
				}
			} else if len(f.batches) != 1 {
				t.Fatal(mode, len(f.batches))
			}
			if f.settle != nil {
				t.Fatal("unexpected continuation")
			}
		})
	}
}

func TestFilePermissionFailureRetainsOffset(t *testing.T) {
	f := newFixture(t)
	f.step(0)
	p := f.write("a", meta+f.event("first", 1))
	f.step(2)
	info, err := os.Stat(p)
	check(t, err)
	f.write("a", f.event("recover", 1))
	f.write("b", meta+f.event("sibling", 1))
	check(t, os.Chmod(p, 0))
	defer os.Chmod(p, 0600)
	if probe, err := OpenReadShared(p); err == nil {
		probe.Close()
		t.Skip("host can read mode 000")
	}
	f.step(2)
	if st := f.Snapshot(); len(f.batches) != 2 || st.CoverageGapReason != "file_unreadable" {
		t.Fatal(st, len(f.batches))
	}
	check(t, os.Chmod(p, 0600))
	key, _, _, err := FileIdentity(p)
	check(t, err)
	var off int64
	check(t, f.db.QueryRow("SELECT committed_offset FROM rollout_cursors WHERE file_key=?", key).Scan(&off))
	if off != info.Size() {
		t.Fatal(off)
	}
	f.step(2)
	f.step(2)
	if len(f.batches) != 3 || len(f.batches[2].Events) != 1 || f.Snapshot().CoverageGapReason != "" {
		t.Fatal(f.batches, f.Snapshot())
	}
}

func TestShutdownFreezesLargeFileAcrossRestart(t *testing.T) {
	f := newFixture(t)
	f.cfg.ScanInterval = time.Minute
	f.step(0)
	f.write("large", meta+strings.Repeat("x", MaxRoundBytes+1000)+"\n"+f.event("inside", 2))
	f.step(15)
	f.PublishEvidence(Evidence{RunID: "run", Revision: 2})
	f.finishIdle(t.Context())
	if f.settle == nil || !f.settle.Frozen || f.Snapshot().CoverageGapReason != "closing_incomplete" {
		t.Fatal(f.Snapshot())
	}
	f.write("large", f.event("outside", -1))
	f.close()
	f.session = &session{Runtime: f.Runtime, status: f.initial()}
	check(t, f.open())
	f.step(2)
	f.step(2)
	f.step(2)
	if f.settle != nil || len(f.batches) != 1 || len(f.batches[0].Events) != 1 || f.batches[0].Events[0].LoggedMs != f.evidence.StartedAt.Add(2*time.Second).UnixMilli() {
		t.Fatal(f.batches, f.Snapshot())
	}
}

// endsAt is a context that expires when it is asked for the nth time.
type endsAt struct {
	context.Context
	cancel context.CancelFunc
	n      int
}

func (c *endsAt) Err() error {
	if c.n--; c.n < 0 {
		c.cancel()
	}
	return c.Context.Err()
}

// The time for the last pass can be over at any moment. What was used until
// then arrives once all the same: right after the next start if the work was
// frozen by then, otherwise as soon as this computer hosts an account again.
func TestShutdownRunsOutOfTime(t *testing.T) {
	for _, next := range []string{"idle", "same account", "other account"} {
		t.Run(next, func(t *testing.T) {
			var frozen, late, done bool
			for n := 0; !done; n++ {
				f := newFixture(t)
				f.cfg.ScanInterval = time.Minute
				f.step(0)
				for _, name := range []string{"a", "b"} {
					f.write(name, meta+f.event(name+" first", 2)+f.event(name+" second", 3))
				}
				f.step(15)
				f.PublishEvidence(Evidence{RunID: "run", Revision: 2})
				inner, cancel := context.WithCancel(t.Context())
				ctx := &endsAt{inner, cancel, n}
				f.finishIdle(ctx)
				done = ctx.n >= 0
				cancel()
				check(t, f.db.QueryRow("SELECT EXISTS(SELECT 1 FROM meta WHERE k='closing')").Scan(&frozen))
				if gap := f.Snapshot().CoverageGapReason; done != (gap == "") {
					t.Fatal(n, "not told", gap)
				}
				f.write("a", f.event("after the end", 1))
				f.close()

				f.session = &session{Runtime: f.Runtime, status: f.initial()}
				ev := Evidence{RunID: "next", Revision: 1}
				if next != "idle" {
					ev = f.evidence
					ev.RunID = "next"
				}
				if next == "other account" {
					ev.GrantID, ev.AccountID, ev.ChatGPTAccountID, ev.ChatGPTUserID = "grant 2", "acct 2", "cg 2", "user 2"
				}
				f.now = f.now.Add(10 * time.Second)
				f.PublishEvidence(ev)
				check(t, f.open())
				for range 10 {
					f.step(15)
				}
				want := 4
				if next == "idle" && !done && !frozen {
					want, late = 0, true // nobody can tell whose it is before that
				}
				seen := map[string]bool{}
				for _, b := range f.batches {
					for _, e := range b.Events {
						if seen[e.EID] || e.GrantID != "grant" || e.LoggedMs > f.evidence.StartedAt.Add(3*time.Second).UnixMilli() {
							t.Fatal(n, "twice, or not from before the end", e)
						}
						seen[e.EID] = true
					}
				}
				if len(seen) != want {
					t.Fatalf("%d (frozen %v): %d of %d", n, frozen, len(seen), want)
				}
				f.close()
			}
			if late != (next == "idle") {
				t.Fatal("never too late to freeze")
			}
		})
	}
}

func TestClosingCancelledDuringRead(t *testing.T) {
	f := newFixture(t)
	f.step(0)
	f.step(2)
	f.PublishEvidence(Evidence{RunID: "run", Revision: 2})
	tail := f.closing(f.prev, f.ev.Load(), f.confirmedHomes, f.now)
	r := round{session: f.session, ctx: t.Context(), tail: tail}
	reader := checkedReader{&r, strings.NewReader("abc")}
	var buf [1]byte
	_, err := reader.Read(buf[:])
	check(t, err)
	f.PublishEvidence(f.evidence)
	if n, err := reader.Read(buf[:]); n != 0 || err != errChanged {
		t.Fatal(n, err)
	}
}

func TestUnknownProcessBreaksEstimateWindow(t *testing.T) {
	f := newFixture(t)
	f.SetLocalOptions(LocalOptions{LegacyEstimation: true})
	known := true
	f.cfg.HasStaleProcess = func(time.Time) (bool, bool) { return false, known }
	f.step(0)
	known = false
	f.write("old", legacyMeta+f.event("unknown", 1))
	f.write("high", meta+f.event("verified", 1))
	f.step(2)
	known = true
	f.write("late", legacyMeta+f.event("earlier", -1))
	f.step(2)
	f.write("new", legacyMeta+f.event("later", 1))
	f.step(2)
	if len(f.batches) != 2 || len(f.batches[0].Events) != 1 || f.batches[0].Events[0].Quality != usage.QualityObservedHigh || f.batches[1].Events[0].Quality != usage.QualityObservedEstimated {
		t.Fatal(f.batches)
	}
}

func TestParseWarningDoesNotPoisonLaterReports(t *testing.T) {
	f := newFixture(t)
	f.cfg.StatusInterval = time.Second
	f.step(0)
	f.write("broken", meta+"{\"type\":\"token_count\",bad}\n")
	f.step(2)
	f.step(2)
	if len(f.reports) != 3 || f.reports[1].UnknownFormat != 1 || f.reports[2].UnknownFormat != 0 || f.reports[2].State != usage.StateActive || f.Snapshot().UnknownFormat != 1 {
		t.Fatal(f.reports, f.Snapshot())
	}
}

func TestMiddleBlockVerificationUnderBacklog(t *testing.T) {
	f := newFixture(t)
	f.step(0)
	data := meta + strings.Repeat("x", blockSize+5000) + "\n" + f.event("first", 1) + strings.Repeat(" ", blockSize) + "\n"
	path := f.write("target", data)
	fi, err := os.Stat(path)
	check(t, err)
	f.step(2)
	if len(f.batches) != 1 {
		t.Fatal("initial event missing")
	}
	check(t, os.WriteFile(path, []byte(strings.Replace(data, "first", "other", 1)), 0600))
	check(t, os.Chtimes(path, fi.ModTime(), fi.ModTime()))
	for round := range 3 {
		for i := range MaxRoundFiles {
			f.write(fmt.Sprint(i), meta)
		}
		f.step(2)
		if round == 0 && len(f.batches) != 1 {
			t.Fatal("read past first verification block")
		}
		if f.Snapshot().BacklogFiles == 0 {
			t.Fatal("expected dirty backlog")
		}
	}
	if len(f.batches) != 2 {
		t.Fatal("middle change missed", len(f.batches))
	}
}

func TestUpgradeBuildsOneVerificationBlockPerRound(t *testing.T) {
	f := newFixture(t)
	f.step(0)
	data := meta + strings.Repeat("x", blockSize+5000) + "\n" + f.event("first", 1) + strings.Repeat(" ", blockSize) + "\n"
	path := f.write("target", data)
	fi, err := os.Stat(path)
	check(t, err)
	f.step(2)
	_, err = f.db.Exec("DELETE FROM rollout_checks")
	check(t, err)
	for i := 1; i <= 3; i++ {
		f.step(2)
		var n int
		check(t, f.db.QueryRow("SELECT count(*) FROM rollout_checks").Scan(&n))
		if n != i {
			t.Fatalf("round %d built %d blocks", i, n)
		}
	}
	check(t, os.WriteFile(path, []byte(strings.Replace(data, "first", "other", 1)), 0600))
	check(t, os.Chtimes(path, fi.ModTime(), fi.ModTime()))
	for range 3 {
		f.step(2)
	}
	if len(f.batches) != 2 {
		t.Fatalf("missed replacement after upgrade, got %d batches", len(f.batches))
	}
}
