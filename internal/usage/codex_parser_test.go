package usage

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"
)

const (
	fileName = "rollout-2026-12-20T03-04-05-01900ca1-2edf-7001-a5b6-1143feac3431.jsonl"
	stamp    = "2026-01-01T00:00:00.125Z"
	stampMs  = 1767225600125
)

func envelope(kind, payload string) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":%q,"payload":%s}`+"\n", stamp, kind, payload)
}
func metadata(extra string) string {
	return envelope("session_meta", `{"id":"t","creator_account_id":"acct","creator_user_id":"user","originator":"codex_cli_rs","cli_version":"0.179.0"`+extra+"}")
}
func vector(n int) string {
	return fmt.Sprintf(`{"input_tokens":%d,"cached_input_tokens":%d,"cache_write_input_tokens":%d,"output_tokens":%d,"reasoning_output_tokens":%d,"total_tokens":%d}`, 10*n, 2*n, n, 5*n, 3*n, 15*n)
}
func record(id string, n int) string {
	return envelope("token_usage_record", fmt.Sprintf(`{"response_id":%q,"thread_id":"t","usage":%s}`, id, vector(n)))
}
func legacy(total, last int) string {
	return envelope("event_msg", fmt.Sprintf(`{"type":"token_count","info":{"total_token_usage":%s,"last_token_usage":%s}}`, vector(total), vector(last)))
}
func parse(t *testing.T, s *CodexParserState, lines string) []ParsedEvent {
	t.Helper()
	r, err := ParseChunk(strings.NewReader(lines), s, 1<<30, 1000, fileName)
	if err != nil || !r.EOFReached || r.BudgetExhausted || r.BytesConsumed != int64(len(lines)) {
		t.Fatalf("parse result %+v error %v", r, err)
	}
	return r.Events
}

func TestRequestLedger(t *testing.T) {
	var s CodexParserState
	ctx := envelope("turn_context", `{"model":"OpenAI/GPT-5.1-2026-01-01","service_tier":"FAST"}`)
	replay := strings.Replace(legacy(1, 1), `"info":`, `"rate_limits":{},"info":`, 1)
	events := parse(t, &s, metadata("")+ctx+record("a", 1)+legacy(1, 1)+replay+ctx+legacy(2, 1))
	if len(events) != 1 || s.LedgerMode != LedgerRequest || s.PendingLegacy != nil {
		t.Fatal(events, s)
	}
	e := events[0]
	if e.ResponseID != "a" || e.ThreadID != "t" || e.CreatorAccountID != "acct" || e.CreatorUserID != "user" || e.Originator != "codex_cli_rs" || e.Model != "gpt-5.1" || e.ServiceTier != "fast" || e.Source != SourceResponseRecord || e.LoggedMs != stampMs || e.TotalTokens != nil {
		t.Fatal(e)
	}
	wrapped := envelope("event_msg", `{"type":"token_usage_record","record":{"thread_id":"t","response_id":"b","model":"GPT-5","usage":`+vector(1)+"}}")
	next := parse(t, &s, wrapped)
	if len(next) != 1 || next[0].ResponseID != "b" || next[0].Model != "gpt-5" || !e.Tokens.Equal(next[0].Tokens) {
		t.Fatal(next)
	}
}

func TestLegacyCheckpointAndIdle(t *testing.T) {
	var s CodexParserState
	first := strings.Replace(legacy(1, 1), `"event_msg"`, `"token_count"`, 1)
	if ev := parse(t, &s, metadata("")+first+legacy(1, 1)); len(ev) != 0 || s.LedgerMode != LedgerLegacy {
		t.Fatal(ev, s)
	}
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var resumed CodexParserState
	if err = json.Unmarshal(b, &resumed); err != nil {
		t.Fatal(err)
	}
	events := parse(t, &resumed, legacy(2, 1)+legacy(2, 1))
	if len(events) != 1 || events[0].Source != SourceLegacyTokenCount || events[0].TotalTokens.ObservedTotal() != 15 {
		t.Fatal(events)
	}
	if e := FlushPending(&resumed, 30999, false); e != nil {
		t.Fatal(e)
	}
	second := FlushPending(&resumed, 31000, false)
	if second == nil || second.TotalTokens.ObservedTotal() != 30 || !second.Tokens.Equal(events[0].Tokens) || second.CreatorUserID != "user" || FlushPending(&resumed, 31000, true) != nil {
		t.Fatal(second)
	}
}

func TestLegacyRebase(t *testing.T) {
	var s CodexParserState
	zero := envelope("token_count", `{"info":{"last_token_usage":{"input_tokens":0,"output_tokens":0,"total_tokens":40000}}}`)
	lines := legacy(7, 1) + legacy(1, 1) + legacy(5, 1) + zero + envelope("token_count", `{"info":null}`) + envelope("token_count", `{"info":{}}`)
	if ev := parse(t, &s, lines); len(ev) != 0 || s.PendingLegacy != nil || s.PrevTotal.Input != 50 || s.AnomalyCount != 2 {
		t.Fatal(ev, s)
	}
	parse(t, &s, legacy(6, 1))
	if e := FlushPending(&s, 0, true); e == nil || e.Tokens.ObservedTotal() != 15 {
		t.Fatal(e)
	}
	for _, field := range []string{"cached_input_tokens", "cache_write_input_tokens", "reasoning_output_tokens"} {
		var x CodexParserState
		mismatch := strings.Replace(legacy(3, 1), `"`+field+`":`, `"`+field+`":0,"unused":`, 1)
		parse(t, &x, legacy(2, 1)+mismatch)
		if x.AnomalyCount != 1 || x.PendingLegacy != nil {
			t.Fatal(field, x)
		}
	}
}

func TestUpgrade(t *testing.T) {
	for _, n := range []int{1, 2} {
		var s CodexParserState
		parse(t, &s, metadata("")+legacy(1, 1))
		settings := envelope("event_msg", `{"type":"thread_settings_applied","model":"o3","service_tier":"Flex"}`)
		ev := parse(t, &s, settings+record("a", n)+envelope("turn_context", `{"model":"test"}`)+legacy(2, 1))
		if len(ev) != n || ev[n-1].Source != SourceResponseRecord || ev[n-1].Model != "o3" || ev[n-1].ServiceTier != "flex" || s.LedgerMode != LedgerRequest || s.PendingLegacy != nil {
			t.Fatal(ev, s)
		}
		if n == 2 && ev[0].Source != SourceLegacyTokenCount {
			t.Fatal(ev)
		}
	}
}

func TestDerivedFiles(t *testing.T) {
	id := "01900ca1-2edf-7001-a5b6-1143feac3431"
	split := strings.TrimSuffix(fileName, ".jsonl") + "_" + id + ".jsonl"
	if th, ro, revert := ParseFilenameIDs("C:\\sessions\\" + fileName); th != id || ro != id || revert {
		t.Fatal(th, ro, revert)
	}
	if th, ro, revert := ParseFilenameIDs("/tmp/" + split); th != id || ro != id || !revert {
		t.Fatal(th, ro, revert)
	}
	if th, ro, revert := ParseFilenameIDs("t_r.jsonl"); th != "t" || ro != "r" || !revert {
		t.Fatal(th, ro, revert)
	}
	for _, tc := range []struct{ file, extra string }{
		{fileName, `,"forked_from_id":"parent"`},
		{fileName, `,"source":{"subagent":{"thread_spawn":{"parent_thread_id":"parent"}}}`},
		{fileName, `,"history_base":{"foo":[]}`},
		{"t_r.jsonl", ""},
	} {
		var s CodexParserState
		foreign := strings.Replace(record("other", 1), `"t"`, `"parent"`, 1)
		missing := strings.Replace(record("copied", 1), `"thread_id":"t"`, `"thread_id":""`, 1)
		lines := metadata(tc.extra) + metadata("") + legacy(1, 1) + missing + foreign + record("local", 1)
		r, err := ParseChunk(strings.NewReader(lines), &s, 1<<20, 0, tc.file)
		if err != nil || len(r.Events) != 1 || r.Events[0].ResponseID != "local" || !r.Events[0].IsDerived || s.PendingLegacy != nil || s.PrevTotal != nil {
			t.Fatal(tc, r, err, s)
		}
		if tc.file == "t_r.jsonl" && s.Meta.RolloutID != "r" {
			t.Fatal(s.Meta)
		}
	}
}

func TestMetadataLimits(t *testing.T) {
	makeMeta := func(n int) string {
		return envelope("session_meta", `{"base_instructions":{"text":"`+strings.Repeat("x", n)+`"},"tools":[{"id":"spoof"}],"id":"t","source":"cli","history_base":null,"creator_user_id":"real","timestamp":"2026-01-01T00:00:01Z"}`)
	}
	var s CodexParserState
	exact := makeMeta(MaxSessionMetaBytes - len(makeMeta(0)))
	ev := parse(t, &s, exact+metadata("")+record("a", 1))
	if s.MetaStatus != MetaOK || s.Meta.TimestampMs != stampMs+875 || len(ev) != 1 || ev[0].CreatorUserID != "real" || ev[0].IsDerived {
		t.Fatal(ev, s)
	}
	for _, bad := range []string{makeMeta(MaxSessionMetaBytes), envelope("session_meta", `{"id":`)} {
		var x CodexParserState
		ev := parse(t, &x, bad+metadata("")+record("b", 1))
		if x.MetaStatus != MetaUnreadable || len(ev) != 0 || len(parse(t, &x, record("c", 1))) != 0 {
			t.Fatal(x, ev)
		}
	}
}

func TestPartialAndDiscard(t *testing.T) {
	var s CodexParserState
	for _, line := range []string{metadata(`,"tools":["` + strings.Repeat("x", BufSize) + `"]`), record("a", 1)} {
		r, err := ParseChunk(strings.NewReader(strings.TrimSuffix(line, "\n")), &s, 1<<20, 0, fileName)
		if err != nil || !r.EOFReached || r.BytesConsumed != 0 || len(r.Events) != 0 || s.MetaStatus == MetaUnreadable || s.LedgerMode != LedgerUnknown {
			t.Fatal(r, err, s)
		}
		parse(t, &s, line)
	}
	s.DiscardUntilLF = true
	parse(t, &s, strings.Repeat("x", BufSize+5))
	if !s.DiscardUntilLF {
		t.Fatal(s)
	}
	if ev := parse(t, &s, record("skip", 1)+record("keep", 1)); s.DiscardUntilLF || len(ev) != 1 || ev[0].ResponseID != "keep" {
		t.Fatal(ev, s)
	}
}

func TestBudgetAndReadError(t *testing.T) {
	var s CodexParserState
	a, b := record("a", 1), record("b", 1)
	for _, limit := range []int64{1, int64(len(a)), int64(len(a) + len(b) - 1)} {
		r, err := ParseChunk(strings.NewReader(a+b), &s, limit, 0, "")
		if err != nil || r.BytesConsumed != int64(len(a)) || len(r.Events) != 1 || !r.BudgetExhausted || r.EOFReached {
			t.Fatal(r, err)
		}
	}
	bad := io.MultiReader(strings.NewReader(a+"partial"), iotest.ErrReader(io.ErrUnexpectedEOF))
	r, err := ParseChunk(bad, &s, 1<<20, 0, "")
	if !errors.Is(err, io.ErrUnexpectedEOF) || r.BytesConsumed != int64(len(a)) {
		t.Fatal(r, err)
	}
}

type repeatedX struct{}

func (repeatedX) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'x'
	}
	return len(p), nil
}

func TestHugeResponseItem(t *testing.T) {
	const n = 100 << 20
	a := record("a", 1) + `{"type":"response_item","payload":{"type":"message","image":"`
	b := "\"}}\n" + record("b", 1)
	input := io.MultiReader(strings.NewReader(a), io.LimitReader(repeatedX{}, n), strings.NewReader(b))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	r, err := ParseChunk(input, &CodexParserState{}, n*2, 0, "")
	runtime.ReadMemStats(&after)
	if err != nil || len(r.Events) != 2 || r.Events[1].ResponseID != "b" || r.BytesConsumed != int64(len(a)+n+len(b)) {
		t.Fatal(r, err)
	}
	alloc := after.TotalAlloc - before.TotalAlloc
	t.Logf("allocated %d bytes for 100 MiB image", alloc)
	if alloc > 4<<20 {
		t.Fatal("unbounded allocations", alloc)
	}
}

func TestCompactedAllocations(t *testing.T) {
	line := envelope("compacted", `{"latest_token_usage_record":{"type":"token_usage_record","response_id":"old","usage":`+vector(1)+"}}")
	allocs := func(data string) float64 {
		return testing.AllocsPerRun(10, func() {
			var s CodexParserState
			if ev := parse(t, &s, data); len(ev) != 0 || s.LedgerMode != LedgerUnknown || s.UnknownFormatLines != 0 {
				t.Fatal(ev, s)
			}
		})
	}
	if one, many := allocs(line), allocs(strings.Repeat(line, 500)); many > one {
		t.Fatalf("allocations grew from %v to %v", one, many)
	}
}

func TestEventSizeAndInvalidRecords(t *testing.T) {
	var s CodexParserState
	padded := func(n int) string {
		return strings.Replace(record("a", 1), `"usage":`, `"pad":"`+strings.Repeat("z", n)+`","usage":`, 1)
	}
	bad := strings.Replace(record("bad", 1), `"total_tokens":15`, `"total_tokens":0`, 1)
	if ev := parse(t, &s, padded(MaxEventLineBytes)+bad+record(" ", 1)); len(ev) != 0 || s.OversizeLines != 1 || s.AnomalyCount != 2 || s.LedgerMode != LedgerUnknown {
		t.Fatal(ev, s)
	}
	if ev := parse(t, &s, padded(BufSize*2)); len(ev) != 1 {
		t.Fatal(ev)
	}
}

func TestLateMetadataDoesNotClaimPending(t *testing.T) {
	var s CodexParserState
	parse(t, &s, legacy(1, 1))
	if s.PendingLegacy == nil {
		t.Fatal("missing initial slot")
	}
	events := parse(t, &s, metadata("")+record("new", 2))
	if len(events) != 1 || events[0].ResponseID != "new" || events[0].CreatorUserID != "user" || s.PendingLegacy != nil || s.PrevTotal != nil {
		t.Fatal(events, s)
	}
}

func TestResumeLargeLineAfterBudget(t *testing.T) {
	var s CodexParserState
	first := record("a", 1)
	huge := envelope("response_item", `{"text":"`+strings.Repeat("x", BufSize*3)+`"}`)
	rest := record("b", 1)
	data := first + huge + rest
	for _, length := range []int{len(first), len(huge), len(rest)} {
		r, err := ParseChunk(strings.NewReader(data), &s, BufSize, 1, fileName)
		if err != nil || r.BytesConsumed != int64(length) || r.BudgetExhausted != (length < len(data)) {
			t.Fatal(r, err)
		}
		data = data[r.BytesConsumed:]
	}
	if data != "" {
		t.Fatal("remaining bytes")
	}
}

func TestFlatEvents(t *testing.T) {
	var s CodexParserState
	data := `{"type":"token_usage_record","timestamp":"` + stamp + `","response_id":"a","usage":` + vector(1) + "}\n"
	wrapped := envelope("event_msg", `{"type":"token_usage_record","response_id":"b","usage":`+vector(1)+"}")
	ev := parse(t, &s, data+wrapped)
	if len(ev) != 2 || ev[0].ResponseID != "a" || ev[1].ResponseID != "b" {
		t.Fatal(ev)
	}
}

func TestSessionMetaPrefix(t *testing.T) {
	for prefix, want := range map[string]bool{
		`{"type" : "session_meta","payload":{`:                      true,
		`{"type":"response_item","payload":{"type":"session_meta"}`: false,
		`{"type":"event_msg","payload":{"type":"session_meta"}`:     false,
		`{"message":"session_meta","type":"other"`:                  false,
	} {
		if IsSessionMetaPrefix([]byte(prefix)) != want {
			t.Fatal(prefix)
		}
	}
}

func TestThreadSettingsAndTierReset(t *testing.T) {
	var s CodexParserState
	settings := func(extra string) string {
		return envelope("event_msg", `{"type":"thread_settings_applied","thread_settings":{`+extra+`}}`)
	}
	parse(t, &s, metadata("")+envelope("turn_context", `{"model":"a","service_tier":"default"}`)+
		settings(`"model":"b","service_tier":"PRIORITY"`))
	// The next scan may resume in a different process.
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var resumed CodexParserState
	if err := json.Unmarshal(b, &resumed); err != nil {
		t.Fatal(err)
	}
	for i, tc := range []struct{ input, model, tier string }{
		{"", "b", "priority"},
		{settings(`"model":"c"`), "c", "priority"},
		{settings(`"thread_id":"foreign","service_tier":"flex","model":"wrong"`), "c", "priority"},
		{envelope("turn_context", `{"thread_id":"other","service_tier":"default"}`), "c", "priority"},
		{settings(`"service_tier":null`), "c", ""},
		{settings(`"service_tier":"fast"`), "c", "fast"},
		{settings(`"service_tier":{"unsupported":true}`), "c", ""},
		{settings(`"service_tier":"other-plan"`), "c", "other-plan"},
	} {
		ev := parse(t, &resumed, tc.input+record(fmt.Sprint(i), 1))
		if len(ev) != 1 || ev[0].Model != tc.model || ev[0].ServiceTier != tc.tier || ev[0].Tokens.ObservedTotal() != 15 {
			t.Errorf("case %d: %+v", i, ev)
		}
	}
}

func TestForkedSettingsDoNotInheritParentTier(t *testing.T) {
	var s CodexParserState
	events := parse(t, &s, metadata(`,"forked_from_id":"parent"`)+
		envelope("thread_settings_applied", `{"thread_settings":{"service_tier":"priority"}}`)+record("a", 1)+
		envelope("thread_settings_applied", `{"thread_id":"t","thread_settings":{"service_tier":"default"}}`)+record("b", 1))
	if len(events) != 2 || events[0].ServiceTier != "" || events[1].ServiceTier != "default" {
		t.Fatal(events)
	}
}

func TestLateResponseAfterIdleAndRestart(t *testing.T) {
	var s CodexParserState
	parse(t, &s, metadata("")+legacy(1, 1))
	if e := FlushPending(&s, 1000+LegacyPendingIdleMs, false); e == nil {
		t.Fatal("idle slot not flushed")
	}
	reload := func() {
		b, err := json.Marshal(s)
		if err != nil || strings.Contains(string(b), "private-response") {
			t.Fatal(err)
		}
		s = CodexParserState{}
		if err = json.Unmarshal(b, &s); err != nil {
			t.Fatal(err)
		}
	}
	reload()
	if events := parse(t, &s, record("private-response", 1)); len(events) != 0 || s.LedgerMode != LedgerRequest {
		t.Fatal(events)
	}
	reload()
	if events := parse(t, &s, record("private-response", 1)+legacy(2, 1)+record("distinct", 1)); len(events) != 1 || events[0].ResponseID != "distinct" {
		t.Fatal(events)
	}
}

func TestEqualCountsDifferentRequestTime(t *testing.T) {
	for _, idle := range []bool{true, false} {
		var s CodexParserState
		parse(t, &s, metadata("")+legacy(1, 1))
		if idle {
			FlushPending(&s, 1000+LegacyPendingIdleMs, false)
		}
		later := strings.Replace(record("later", 1), stamp, "2026-01-01T00:05:00.125Z", 1)
		events := parse(t, &s, later)
		if len(events) == 0 || events[len(events)-1].ResponseID != "later" || (!idle && len(events) != 2) {
			t.Fatal(events)
		}
	}
}
