package usage

import (
	"errors"
	"strings"
)

type UsageConfigResponse struct {
	Enabled             bool   `json:"enabled"`
	KeyVersion          int    `json:"keyVersion"`
	DedupKey            string `json:"dedupKey"`
	AcceptWindowSeconds int64  `json:"acceptWindowSeconds"`
	MaxBatchEvents      int    `json:"maxBatchEvents"`
	MinIntervalSeconds  int    `json:"minIntervalSeconds"`
}

type UsageBatchRequest struct {
	KeyVersion int              `json:"keyVersion"`
	Events     []WireUsageEvent `json:"events"`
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

type UsageStatusRequest struct {
	State             string `json:"state"`
	CollectorVersion  string `json:"collector_version,omitempty"`
	CoveredSeconds24h int64  `json:"covered_seconds_24h"`
	GapNotManagedMin  int64  `json:"gap_not_managed_min"`
	GapAgentDownMin   int64  `json:"gap_agent_down_min"`
	OversizeLines     int64  `json:"oversize_lines"`
	UnknownFormat     int64  `json:"unknown_format"`
	DroppedOutbox     int64  `json:"dropped_outbox"`
}

func (s UsageStatusRequest) Validate() error {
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
