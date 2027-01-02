// Package agentusage collects attributable Codex usage independently of the agent.
package agentusage

import (
	"net/http"
	"time"
)

// Evidence is a committed grant snapshot. Publishers must change Revision
// whenever ownership is interrupted, even if the same grant resumes.
type Evidence struct {
	end              *endObservation
	RunID            string
	Revision         uint64
	Epoch            uint64
	DeviceSeq        int64
	ServerURL        string
	TenantID         string
	DeviceID         string
	GrantID          string
	AccountID        string
	ChatGPTAccountID string
	ChatGPTUserID    string
	Mode             string
	Active           bool
	OpInProgress     bool
	StartedAt        time.Time
	DeadlineWall     time.Time
	DeadlineMono     time.Time
	DeadlineSteady   time.Time
	Homes            []string
}

type ProbeResult struct {
	Owned              bool
	NonManagedIdentity bool
	GrantID            string
	AccountID          string
	ChatGPTAccountID   string
	ChatGPTUserID      string
	Mode               string
}

type LocalOptions struct {
	LegacyEstimation bool
	DedicatedHomes   []string
}

// HTTPProvider transfers a dedicated client to the collector for this tick.
type HTTPClientSnapshot struct {
	Client    *http.Client
	ServerURL string
	TenantID  string
	DeviceID  string
	OK        bool
}

// Home lists use opaque local labels. Only usage.UsageStatusRequest goes on the wire.
type StatusSnapshot struct {
	State               string   `json:"state"`
	PartialReason       string   `json:"partialReason,omitempty"`
	LastManagedState    string   `json:"lastManagedState,omitempty"`
	LastManagedReason   string   `json:"lastManagedReason,omitempty"`
	LastManagedReportAt string   `json:"lastManagedReportAt,omitempty"`
	EnabledByServer     bool     `json:"enabledByServer"`
	CollectorVersion    string   `json:"collectorVersion"`
	LastSyncAt          string   `json:"lastSyncAt,omitempty"`
	BacklogFiles        int64    `json:"backlogFiles,omitempty"`
	OldestPendingAt     string   `json:"oldestPendingAt,omitempty"`
	CoverageGapReason   string   `json:"coverageGapReason,omitempty"`
	PendingOutbox       int      `json:"pendingOutbox"`
	CoveredSeconds24h   int64    `json:"coveredSeconds24h"`
	DroppedOutbox       int64    `json:"droppedOutbox"`
	OversizeLines       int64    `json:"oversizeLines"`
	UnknownFormat       int64    `json:"unknownFormat"`
	LegacyEstimation    bool     `json:"legacyEstimation"`
	DedicatedHomes      []string `json:"dedicatedHomes,omitempty"`
	AutoDowngradedHomes []string `json:"autoDowngradedHomes,omitempty"`
	NeedsNewSession     bool     `json:"needsNewSession,omitempty"`
	LastError           string   `json:"lastError,omitempty"`
}

type Config struct {
	StateDir         string
	CollectorVersion string
	Probe            func(home string, ev Evidence) ProbeResult
	HTTPProvider     func() HTTPClientSnapshot
	HasStaleProcess  func(startedAt time.Time) (stale bool, known bool)
	Now              func() time.Time
	NowMono          func() time.Time
	Steady           func() time.Time
	ProbeInterval    time.Duration
	ScanInterval     time.Duration
	UploadInterval   time.Duration
	StatusInterval   time.Duration
	ConfigInterval   time.Duration
	OnPanic          func(summary string)
}
