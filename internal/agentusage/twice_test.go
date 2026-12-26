package agentusage

import (
	"fmt"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

// Codex repeats its last count whenever OpenAI tells new limits, also for a
// request that fails. A conversation with a single response has the same
// numbers for the response and in total then, which looks like a new response of
// an old Codex. Another account in between must not make it one.
func TestRepeatedCountIsNoNewResponse(t *testing.T) {
	const counts = `{"input_tokens":10,"output_tokens":2}`
	for _, between := range []string{"nothing", "restart", "another account", "another account, restart"} {
		t.Run(between, func(t *testing.T) {
			f := newFixture(t)
			count := func() string {
				return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":%s,"total_token_usage":%s},"rate_limits":{"primary":{"used_percent":100}}}}`+"\n",
					f.now.Add(time.Second).Format(time.RFC3339Nano), counts, counts)
			}
			f.step(0)
			f.write("a", meta+f.event("once", 1)+count())
			f.step(2)
			first := f.evidence
			if between == "another account" || between == "another account, restart" {
				b := first
				b.Revision++
				b.GrantID, b.AccountID, b.ChatGPTAccountID, b.ChatGPTUserID = "second", "acct2", "cg2", "user2"
				f.PublishEvidence(b)
				f.step(1)
				f.write("a", `{"type":"turn_context","payload":{"model":"gpt-5"}}`+"\n") // a request that fails
				f.step(2)
			}
			if between == "restart" || between == "another account, restart" {
				f.close()
				f.session = &session{Runtime: f.Runtime, status: f.initial()}
				check(t, f.open())
			}
			first.Revision += 2
			f.PublishEvidence(first)
			f.step(2)
			f.write("a", count())
			for range 4 {
				f.step(15)
			}
			f.write("a", f.event("next", 1)+count())
			for range 4 {
				f.step(15)
			}
			seen := map[string]int{}
			for _, b := range f.batches {
				for _, e := range b.Events {
					if seen[e.EID]++; e.Source != usage.SourceResponseRecord {
						t.Errorf("counted again: %+v", e)
					}
				}
			}
			if len(seen) != 2 {
				t.Error("two responses, not", len(seen))
			}
		})
	}
}
