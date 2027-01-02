package agentusage

import (
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

// Both revisions execute this file against their own collector. Each bit is
// the position of a reply in the script, independent of the local outbox.
var (
	sequenceCount  = flag.Int("usage-seeds", 300, "number of repeatable collector sequences")
	sequenceBase   = flag.String("usage-base", "testdata/main-replies.txt", "reference masks")
	sequenceRecord = flag.String("usage-record", "", "write reference masks from the base revision")
)

func TestCollectorSequences(t *testing.T) {
	var reference []string
	var result strings.Builder
	if *sequenceRecord == "" {
		data, err := os.ReadFile(*sequenceBase)
		check(t, err)
		reference = strings.Fields(string(data))
		if len(reference) < *sequenceCount {
			t.Fatal("short reference")
		}
	}
	count := *sequenceCount
	if runtime.GOOS == "windows" && *sequenceRecord == "" {
		// Each one has databases of its own. On the slow disks of the machines for
		// tests, 300 take 20 minutes and keep the other packages from theirs.
		count = min(count, 20)
	}
	for seed := range count {
		t.Run(strconv.Itoa(seed), func(t *testing.T) {
			got := sequence(t, uint64(seed))
			if *sequenceRecord != "" {
				fmt.Fprintf(&result, "%04x\n", got)
				return
			}
			want, err := strconv.ParseUint(reference[seed], 16, 64)
			check(t, err)
			if lost := want &^ got; lost != 0 {
				t.Fatalf("missing replies %016b", lost)
			}
		})
	}
	if *sequenceRecord != "" {
		check(t, os.WriteFile(*sequenceRecord, []byte(result.String()), 0600))
	}
}

func sequence(t *testing.T, seed uint64) uint64 {
	rng := rand.New(rand.NewPCG(73, seed))
	f := newFixture(t)
	f.cfg.ScanInterval = time.Duration(2+rng.IntN(3)) * 15 * time.Second
	f.step(0)
	key := f.key
	type reply struct {
		grant string
		bit   uint64
	}
	expected := map[string]reply{}
	write := func(n, delay int) {
		id := strconv.Itoa(n)
		eid, err := usage.EventIDForResponse(key, id)
		check(t, err)
		expected[usage.EncodeEID(eid)] = reply{f.evidence.GrantID, 1 << n}
		header := strings.Replace(meta, "cg", f.evidence.ChatGPTAccountID, 1)
		f.write("file"+id, header+f.event(id, delay))
	}
	restart := func() {
		f.close()
		f.session = &session{Runtime: f.Runtime, status: f.initial()}
		f.evidence.RunID += "n"
		f.evidence.StartedAt = f.now
		f.PublishEvidence(f.evidence)
		check(t, f.open())
		f.step(0)
	}
	for i := range 6 {
		write(2*i, 1+rng.IntN(13))
		f.step(15)
		write(2*i+1, 1+rng.IntN(6))
		f.now = f.now.Add(time.Duration(7+rng.IntN(6)) * time.Second)
		switch rng.IntN(6) {
		case 0:
			restart()
		case 1:
			f.step(45 + rng.IntN(120))
		case 2, 3:
			f.evidence.Revision++
			f.evidence.StartedAt = f.now
			if rng.IntN(3) == 0 {
				name := fmt.Sprintf("alternate-%d", i)
				f.evidence.GrantID, f.evidence.AccountID, f.evidence.ChatGPTAccountID = name, name, name
			}
			f.PublishEvidence(f.evidence)
			f.step(0)
		case 4:
			f.nonManaged = true
			f.step(15)
			f.write(fmt.Sprint("outside", i), meta+f.event("outside", 2))
			f.nonManaged = false
			f.step(15)
		default:
			f.step(3)
		}
		if rng.IntN(2) == 0 {
			f.now = f.now.Add(3 * time.Second)
			f.finishIdle(t.Context())
			restart()
		}
	}
	for range 6 {
		f.step(15)
	}
	var got uint64
	for _, batch := range f.batches {
		for _, e := range batch.Events {
			r, ok := expected[e.EID]
			if !ok || e.GrantID != r.grant || got&r.bit != 0 {
				t.Fatalf("unexpected, reassigned or repeated reply %v", e)
			}
			got |= r.bit
		}
	}
	if got == 0 {
		t.Fatal("empty sequence")
	}
	return got
}
