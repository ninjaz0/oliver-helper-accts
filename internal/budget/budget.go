// Package budget contains the units shared by the usage and authorization
// databases. Neither store needs access to the other store's connection.
package budget

// Window identifies a single personal allocation in [FromMs, ToMs). ToMs
// can be zero for an allocation without an end date. A nil calibration
// selects raw input + output tokens.
type Window struct {
	TenantID, Scope, TargetID string
	FromMs, ToMs              int64
	Calibration               *Calibration
	// Compatibility hints. A tenant revision alone cannot identify a window.
	Previous   *Total
	Generation string
}

// Stable, non-sensitive reasons for incomplete reconciliation.
const (
	ReasonMissingBaseline  = "missing_baseline"
	ReasonMissingPrice     = "missing_price"
	ReasonMissingWeight    = "missing_weight"
	ReasonIncompleteWindow = "incomplete_window"
	ReasonErased           = "erased"
	ReasonOverflow         = "overflow"
)

// Total is an absolute count. Unknown means an incomplete historical window
// or a plan that does not cover part of the observed usage.
type Total struct {
	Used          int64
	Estimated     bool
	Unknown       bool
	UnknownReason string `json:"unknownReason,omitempty"`
	Revision      int64
	// Set only by the serialized reconciler after reading the live ledger.
	LedgerMismatch bool
}

// Calibration describes one immutable Plus reference version. Error is
// relative absolute error measured on held-out account weeks.
type Calibration struct {
	// A local fit has a comparable weekly projection. A radar-backed fit
	// carries one tier's own allowance and the exact price version it used.
	Tariff            string     `json:"tariff,omitempty"`
	WeeklyMicroUSD    int64      `json:"weeklyMicroUsd,omitempty"`
	PriceVersion      int        `json:"priceVersion,omitempty"`
	Radar             *Quote     `json:"radar,omitempty"`
	Prices            *PriceBook `json:"-"`
	Version           string     `json:"version"`
	Capacity          int64      `json:"capacity"`
	Ready             bool       `json:"ready"`
	Samples           int        `json:"samples"`
	Error             float64    `json:"error"`
	Reason            string     `json:"reason"`
	Accounts          int        `json:"accounts"`
	ValidationSamples int        `json:"validationSamples"`
	MinCapacity       int64      `json:"minCapacity,omitempty"`
	MaxCapacity       int64      `json:"maxCapacity,omitempty"`
	FromAt            int64      `json:"fromAt,omitempty"` // first qualifying probe, Unix seconds
	ToAt              int64      `json:"toAt,omitempty"`
	Reference         string     `json:"reference,omitempty"`
	Weights           []Weight   `json:"weights,omitempty"`
}

// Weight reports micro-units per token. Zero means insufficient evidence
// for that component, not free usage.
type Weight struct {
	Model       string `json:"model"`
	ServiceTier string `json:"serviceTier"`
	Input       int64  `json:"input"`
	Cached      int64  `json:"cached"`
	CacheWrite  int64  `json:"cacheWrite"`
	Output      int64  `json:"output"`
}

const Scale int64 = 1_000_000
