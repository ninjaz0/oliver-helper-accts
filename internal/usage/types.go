// Package usage defines Codex usage events, their stable identities and the agent wire protocol.
package usage

import (
	"errors"
	"regexp"
	"strings"
)

const (
	SemanticsV1                    = 1
	SourceResponseRecord           = 1
	SourceLegacyTokenCount         = 2
	QualityObservedHigh            = 1
	QualityObservedEstimated       = 2
	MaxTokenPerEvent         int64 = 100_000_000
	AcceptWindowSeconds      int64 = 45 * 24 * 3600
	RetentionDays                  = 90
	HourlyRetentionMonths          = 13
	MaxBatchBytes                  = 128 << 10
	MaxBatchEvents                 = 100
	MaxBatchGrants                 = 8
	ConflictDeviceID               = "_conflict"

	StateActive         = "active"
	StatePartial        = "partial"
	StatePausedByServer = "paused_by_server"
	StateDegraded       = "degraded"
	StateUnsupported    = "unsupported"
)

func ValidCollectionState(s string) bool {
	switch s {
	case StateActive, StatePartial, StatePausedByServer, StateDegraded, StateUnsupported:
		return true
	}
	return false
}

type LedgerMode int

const (
	LedgerUnknown LedgerMode = iota
	LedgerLegacy
	LedgerRequest
)

type MetaStatus int

const (
	MetaInit MetaStatus = iota
	MetaOK
	MetaUnreadable
	MetaDerivedSkip
)

// Cached and reasoning tokens are subsets of input and output respectively.
type TokenCounts struct {
	Input           int64 `json:"input"`
	CachedInput     int64 `json:"cachedInput"`
	CacheWriteInput int64 `json:"cacheWriteInput"`
	Output          int64 `json:"output"`
	ReasoningOutput int64 `json:"reasoningOutput"`
	ReportedTotal   int64 `json:"reportedTotal"`
}

func (t TokenCounts) ObservedTotal() int64         { return t.Input + t.Output }
func (t TokenCounts) NonCachedInput() int64        { return t.Input - t.CachedInput - t.CacheWriteInput }
func (t TokenCounts) Equal(other TokenCounts) bool { return t == other }
func (t TokenCounts) Validate() error {
	switch {
	case t.Input < 0 || t.Input > MaxTokenPerEvent || t.Output < 0 || t.Output > MaxTokenPerEvent:
		return errors.New("usage: token count out of range")
	case t.CachedInput < 0 || t.CachedInput > t.Input || t.CacheWriteInput < 0 || t.CacheWriteInput > t.Input-t.CachedInput:
		return errors.New("usage: invalid cache counts")
	case t.ReasoningOutput < 0 || t.ReasoningOutput > t.Output:
		return errors.New("usage: invalid reasoning count")
	case t.ObservedTotal() == 0 || t.ReportedTotal != t.ObservedTotal():
		return errors.New("usage: invalid total")
	}
	return nil
}

type RawTokenCounts struct {
	Input              *int64 `json:"input_tokens"`
	CachedInput        *int64 `json:"cached_input_tokens"`
	CacheReadInput     *int64 `json:"cache_read_input_tokens"`
	CacheWriteInput    *int64 `json:"cache_write_input_tokens"`
	CacheCreationInput *int64 `json:"cache_creation_input_tokens"`
	Output             *int64 `json:"output_tokens"`
	ReasoningOutput    *int64 `json:"reasoning_output_tokens"`
	Total              *int64 `json:"total_tokens"`
}

func firstCount(fields ...*int64) int64 {
	for _, v := range fields {
		if v != nil {
			return *v
		}
	}
	return 0
}

func (r RawTokenCounts) Normalize() (TokenCounts, error) {
	if r.Input == nil || r.Output == nil {
		return TokenCounts{}, errors.New("usage: missing input or output")
	}
	t := TokenCounts{
		Input: *r.Input, Output: *r.Output,
		CachedInput:     firstCount(r.CachedInput, r.CacheReadInput),
		CacheWriteInput: firstCount(r.CacheWriteInput, r.CacheCreationInput),
		ReasoningOutput: firstCount(r.ReasoningOutput),
	}
	if r.Total == nil {
		t.ReportedTotal = t.ObservedTotal()
	} else {
		t.ReportedTotal = *r.Total
	}
	if err := t.Validate(); err != nil {
		return TokenCounts{}, err
	}
	return t, nil
}

var (
	modelName  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/-]*$`)
	dateSuffix = regexp.MustCompile(`-[0-9]{4}-[0-9]{2}-[0-9]{2}$`)
	tierName   = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,32}$`)
)

func NormalizeModel(raw string) string {
	s := strings.TrimSpace(raw)
	if !modelName.MatchString(s) {
		return "unknown"
	}
	if _, name, ok := strings.Cut(s, "/"); ok {
		if strings.Contains(name, "/") || !modelName.MatchString(name) {
			return "unknown"
		}
		s = name
	}
	s = dateSuffix.ReplaceAllString(s, "")
	if len(s) == 0 || len(s) > 64 {
		return "unknown"
	}
	return strings.ToLower(s)
}

func NormalizeServiceTier(raw string) string {
	s := strings.TrimSpace(raw)
	if !tierName.MatchString(s) {
		return ""
	}
	return strings.ToLower(s)
}

func IsFirstPartyOriginator(originator string) bool {
	switch strings.ToLower(originator) {
	case "codex_cli_rs", "codex_exec", "codex_vscode", "codex_app", "codex_desktop", "codex_sdk", "codex_chatgpt_desktop":
		return true
	}
	return false
}
