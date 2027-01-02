package usage

import (
	"errors"
	"strings"
)

type UsageConfigResponse struct {
	ServerTimeMs        int64  `json:"serverTimeMs,omitempty"`
	OriginReceipt       string `json:"originReceipt,omitempty"`
	Enabled             bool   `json:"enabled"`
	KeyVersion          int    `json:"keyVersion"`
	DedupKey            string `json:"dedupKey"`
	AcceptWindowSeconds int64  `json:"acceptWindowSeconds"`
	MaxBatchEvents      int    `json:"maxBatchEvents"`
	MinIntervalSeconds  int    `json:"minIntervalSeconds"`
}

type UsageBatchRequest struct {
	OriginReceipt string           `json:"originReceipt,omitempty"`
	KeyVersion    int              `json:"keyVersion"`
	Events        []WireUsageEvent `json:"events"`
}

type WireUsageEvent struct {
	EID         string      `json:"eid"`
	GrantID     string      `json:"grantId"`
	LoggedMs    int64       `json:"loggedMs"`
	Semantics   int         `json:"semantics"`
	Source      int         `json:"source"`
	Quality     int         `json:"quality"`
	Model       string      `json:"model"`
	ServiceTier string      `json:"serviceTier,omitempty"`
	Tokens      TokenCounts `json:"tokens"`
}

func (e WireUsageEvent) Validate() error {
	if _, err := DecodeEID(e.EID); err != nil {
		return err
	}
	switch {
	case strings.TrimSpace(e.GrantID) == "" || e.LoggedMs <= 0:
		return errors.New("usage: missing grant or timestamp")
	case e.Semantics != SemanticsV1:
		return errors.New("usage: unsupported semantics")
	case e.Source != SourceResponseRecord && e.Source != SourceLegacyTokenCount:
		return errors.New("usage: invalid source")
	case e.Quality != QualityObservedHigh && e.Quality != QualityObservedEstimated:
		return errors.New("usage: invalid quality")
	case e.Model == "" || e.Model != NormalizeModel(e.Model) || e.ServiceTier != NormalizeServiceTier(e.ServiceTier):
		return errors.New("usage: noncanonical model or tier")
	}
	return e.Tokens.Validate()
}

type UsageBatchResponse struct {
	Accepted   []string        `json:"accepted"`
	Duplicate  []string        `json:"duplicate"`
	Deferred   []string        `json:"deferred,omitempty"` // retry with the original EID
	Rejected   []RejectedEvent `json:"rejected"`
	StaleKey   bool            `json:"staleKey"`
	KeyVersion int             `json:"keyVersion"`
}

type RejectedEvent struct {
	EID    string `json:"eid"`
	Reason string `json:"reason"`
}

// GapCounts contains cumulative managed observations and two live gauges.
// A home without proof is never scanned to estimate a reply count.
type GapCounts struct {
	Reason           string `json:"reason,omitempty"`
	PreviousAccount  int64  `json:"previous_account"`
	UnconfirmedTime  int64  `json:"unconfirmed_time"`
	Clock            int64  `json:"clock"`
	Format           int64  `json:"format"`
	UnconfirmedHomes int64  `json:"unconfirmed_homes"`
	PendingUpload    int64  `json:"pending_upload"`
}

const DayMs = int64(86400000)
const GapDays = 35

func FirstGapDay(nowMs int64) int64 { return nowMs/DayMs - GapDays + 1 }

// StartMs is the first observation in this UTC day. Counts are snapshots.
type UsageDay struct {
	StartMs           int64 `json:"start_ms"`
	Matched           int64 `json:"matched,omitempty"`
	MatchedTokens     int64 `json:"matched_tokens,omitempty"`
	PreviousAccount   int64 `json:"previous_account,omitempty"`
	PreviousTokens    int64 `json:"previous_tokens,omitempty"`
	Other             int64 `json:"other,omitempty"`
	OtherTokens       int64 `json:"other_tokens,omitempty"`
	UnconfirmedTime   int64 `json:"unconfirmed_time,omitempty"`
	UnconfirmedTokens int64 `json:"unconfirmed_tokens,omitempty"`
}

func validPair(n, tokens int64) bool {
	return n >= 0 && n <= 1000000 && tokens >= n && tokens <= n*2*MaxTokenPerEvent
}

type UsageStatusRequest struct {
	Days              []UsageDay `json:"days,omitempty"`
	Gaps              *GapCounts `json:"gaps,omitempty"`
	State             string     `json:"state"`
	CollectorVersion  string     `json:"collector_version,omitempty"`
	CoveredSeconds24h int64      `json:"covered_seconds_24h"`
	GapNotManagedMin  int64      `json:"gap_not_managed_min"`
	GapAgentDownMin   int64      `json:"gap_agent_down_min"`
	OversizeLines     int64      `json:"oversize_lines"`
	UnknownFormat     int64      `json:"unknown_format"`
	DroppedOutbox     int64      `json:"dropped_outbox"`
}

func (s UsageStatusRequest) Validate() error {
	if len(s.Days) > GapDays {
		return errors.New("usage: too many days")
	}
	seen := map[int64]bool{}
	for _, d := range s.Days {
		day := d.StartMs / DayMs
		if d.StartMs <= 0 || seen[day] || !validPair(d.Matched, d.MatchedTokens) || !validPair(d.PreviousAccount, d.PreviousTokens) || !validPair(d.Other, d.OtherTokens) || !validPair(d.UnconfirmedTime, d.UnconfirmedTokens) {
			return errors.New("usage: invalid day")
		}
		seen[day] = true
	}
	if g := s.Gaps; g != nil && min(g.PreviousAccount, g.UnconfirmedTime, g.Clock, g.Format, g.UnconfirmedHomes, g.PendingUpload) < 0 {
		return errors.New("usage: invalid gap counters")
	}
	if s.Gaps != nil {
		switch s.Gaps.Reason {
		case "", "inactive", "sync_error", "awaiting_config", "unconfirmed_coverage", "previous_account",
			"closing_incomplete", "file_unreadable", "scan_budget", "parse_gap", "compressed_in_window":
		default:
			return errors.New("usage: invalid gap reason")
		}
	}
	if !ValidCollectionState(s.State) {
		return errors.New("usage: invalid collection state")
	}
	if len(s.CollectorVersion) > 64 {
		return errors.New("usage: collector version too long")
	}
	if s.CoveredSeconds24h < 0 || s.CoveredSeconds24h > 86400 || s.GapNotManagedMin < 0 || s.GapAgentDownMin < 0 || s.OversizeLines < 0 || s.UnknownFormat < 0 || s.DroppedOutbox < 0 {
		return errors.New("usage: invalid status counters")
	}
	return nil
}
