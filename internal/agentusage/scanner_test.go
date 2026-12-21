package agentusage

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
