package usage

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func TestEventIDs(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	last := TokenCounts{10, 2, 1, 5, 3, 15}
	total := TokenCounts{20, 4, 2, 10, 6, 30}
	a, err := EventIDForResponse(key, "same")
	if err != nil || EncodeEID(a) != "f2bf77c963a99a21166a0574303cdda97c7bce998db24d0eed9bc412ed25e628" {
		t.Fatal(EncodeEID(a), err)
	}
	b, err := EventIDForLegacy(key, "same", total, last)
	if err != nil || a == b || EncodeEID(b) != "3e7ce2d82c3d6cc8875da6c3bbc3456e3ac870153b9480099c840a7dba7215ac" {
		t.Fatal(EncodeEID(b), err)
	}
	for _, ms := range []int64{1, 123456} {
		e := ParsedEvent{LoggedMs: ms, ThreadID: "same", ResponseID: "same", Tokens: last, TotalTokens: &total}
		replayA, _ := EventIDForResponse(key, e.ResponseID)
		replayB, _ := EventIDForLegacy(key, e.ThreadID, *e.TotalTokens, e.Tokens)
		if replayA != a || replayB != b {
			t.Fatal("unstable ID")
		}
	}
	first, _ := EventIDForLegacy(key, "same", last, last)
	other, _ := EventIDForResponse(key, "other")
	if first == b || other == a {
		t.Fatal("distinct requests collided")
	}
	for _, tc := range []struct {
		k  []byte
		id string
	}{{key[:31], "x"}, {make([]byte, 33), "x"}, {key, " \n"}, {key, ""}} {
		if _, err := EventIDForResponse(tc.k, tc.id); err == nil {
			t.Fatal("invalid response ID input")
		}
		if _, err := EventIDForLegacy(tc.k, tc.id, total, last); err == nil {
			t.Fatal("invalid legacy ID input")
		}
	}
	hex := EncodeEID(a)
	if decoded, err := DecodeEID(hex); decoded != a || err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{hex[1:], hex + "0", strings.ToUpper(hex), hex[1:] + "z"} {
		if _, err := DecodeEID(bad); err == nil {
			t.Fatal("accepted malformed ID")
		}
	}
}

func TestTokenSemantics(t *testing.T) {
	for _, bad := range []TokenCounts{
		{}, {Input: -1, Output: 2, ReportedTotal: 1}, {Output: -1, Input: 2, ReportedTotal: 1},
		{Input: MaxTokenPerEvent + 1, ReportedTotal: MaxTokenPerEvent + 1},
		{Output: MaxTokenPerEvent + 1, ReportedTotal: MaxTokenPerEvent + 1},
		{Input: 1, CachedInput: 2, ReportedTotal: 1}, {Input: 1, CachedInput: -1, ReportedTotal: 1},
		{Input: 1, CacheWriteInput: -1, ReportedTotal: 1}, {Input: 1, CachedInput: 1, CacheWriteInput: math.MaxInt64, ReportedTotal: 1},
		{Output: 1, ReasoningOutput: 2, ReportedTotal: 1}, {Output: 1, ReasoningOutput: -1, ReportedTotal: 1},
		{Input: 1, ReportedTotal: 2},
	} {
		if bad.Validate() == nil {
			t.Fatal("accepted", bad)
		}
	}
	for _, tc := range []struct {
		raw       string
		ok        bool
		nonCached int64
	}{
		{`{"input_tokens":10,"output_tokens":0,"cache_read_input_tokens":4,"cache_creation_input_tokens":1}`, true, 5},
		{`{"input_tokens":10,"output_tokens":0,"cache_read_input_tokens":4,"cached_input_tokens":0,"cache_write_input_tokens":0,"cache_creation_input_tokens":1}`, true, 10},
		{`{"input_tokens":10,"output_tokens":0,"total_tokens":0}`, false, 0},
		{`{"input_tokens":10}`, false, 0},
		{`{"output_tokens":10,"total_tokens":10}`, false, 0},
	} {
		var raw RawTokenCounts
		if err := json.Unmarshal([]byte(tc.raw), &raw); err != nil {
			t.Fatal(err)
		}
		got, err := raw.Normalize()
		if (err == nil) != tc.ok || tc.ok && (got.NonCachedInput() != tc.nonCached || got.ReportedTotal != 10) {
			t.Fatal(tc, got, err)
		}
	}
}

func TestNormalization(t *testing.T) {
	for in, want := range map[string]string{"  ChatGPT/GPT-5.2-2026-01-01 ": "gpt-5.2", "o3-mini": "o3-mini", "": "unknown", "a@b": "unknown", "openai/": "unknown", "a/b/c": "unknown", strings.Repeat("a", 65): "unknown"} {
		if got := NormalizeModel(in); got != want {
			t.Fatal(in, got)
		}
	}
	if NormalizeServiceTier(" FAST ") != "fast" || NormalizeServiceTier("x@y") != "" || NormalizeServiceTier(strings.Repeat("x", 33)) != "" {
		t.Fatal("tier")
	}
	if !IsFirstPartyOriginator("CODEX_CLI_RS") || IsFirstPartyOriginator("codex_cli_rs_evil") || IsFirstPartyOriginator("") {
		t.Fatal("originator")
	}
}

func TestWireValidation(t *testing.T) {
	e := WireUsageEvent{EID: strings.Repeat("a", 64), GrantID: "g", LoggedMs: 1, Semantics: 1, Source: 1, Quality: 1, Model: "unknown", Tokens: TokenCounts{Input: 1, ReportedTotal: 1}}
	if err := e.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*WireUsageEvent){
		func(e *WireUsageEvent) { e.EID = "x" }, func(e *WireUsageEvent) { e.GrantID = " " }, func(e *WireUsageEvent) { e.LoggedMs = 0 },
		func(e *WireUsageEvent) { e.Semantics = 2 }, func(e *WireUsageEvent) { e.Source = 3 }, func(e *WireUsageEvent) { e.Quality = 0 },
		func(e *WireUsageEvent) { e.Model = "" }, func(e *WireUsageEvent) { e.Model = "openai/GPT" }, func(e *WireUsageEvent) { e.ServiceTier = "@" },
		func(e *WireUsageEvent) { e.Tokens.Output = 1 },
	} {
		bad := e
		change(&bad)
		if bad.Validate() == nil {
			t.Fatal("accepted", bad)
		}
	}
	for _, state := range []string{StateActive, StatePartial, StatePausedByServer, StateDegraded, StateUnsupported} {
		if err := (UsageStatusRequest{State: state, CoveredSeconds24h: 86400}).Validate(); err != nil {
			t.Fatal(err)
		}
	}
	for _, bad := range []UsageStatusRequest{{}, {State: StateActive, CoveredSeconds24h: 86401}, {State: StateActive, GapAgentDownMin: -1}, {State: StatePartial, DroppedOutbox: -1}} {
		if bad.Validate() == nil {
			t.Fatal("invalid status")
		}
	}
}
