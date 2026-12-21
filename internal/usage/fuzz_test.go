package usage

import (
	"bytes"
	"testing"
)

func FuzzParseChunk(f *testing.F) {
	for _, s := range []string{"", "{", "\n", metadata("") + legacy(1, 1) + record("a", 1), record("b", 2), legacy(2, 1), envelope("compacted", `{}`), metadata(`,"history_base":[{},null]`)} {
		f.Add([]byte(s), false)
		f.Add([]byte(s), true)
	}
	f.Fuzz(func(t *testing.T, data []byte, discard bool) {
		s := CodexParserState{DiscardUntilLF: discard}
		r, err := ParseChunk(bytes.NewReader(data), &s, int64(len(data))+1, 1, fileName)
		if err != nil || !r.EOFReached || r.BudgetExhausted {
			t.Fatal("unexpected read result", err)
		}
		want := bytes.LastIndexByte(data, '\n') + 1
		if discard && want == 0 {
			want = len(data)
		}
		if r.BytesConsumed != int64(want) {
			t.Fatalf("committed %d, want %d", r.BytesConsumed, want)
		}
		if e := FlushPending(&s, 1, true); e != nil {
			r.Events = append(r.Events, *e)
		}
		for _, e := range r.Events {
			if e.Tokens.Validate() != nil || e.LoggedMs <= 0 || e.Model == "" || s.MetaStatus == MetaUnreadable {
				t.Fatal("invalid parsed event")
			}
			switch e.Source {
			case SourceResponseRecord:
				if e.ResponseID == "" {
					t.Fatal("missing response ID")
				}
			case SourceLegacyTokenCount:
				if e.IsDerived || e.TotalTokens == nil || e.TotalTokens.Validate() != nil {
					t.Fatal("invalid legacy event")
				}
			default:
				t.Fatal("unknown source")
			}
		}
	})
}
