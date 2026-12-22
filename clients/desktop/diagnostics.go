package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

// Decode even typed replies into a fresh projection. In particular a previous
// helper may return paths in conflict rows, arbitrary text or unknown fields.
type desktopDiagnostic struct {
	OS                string              `json:"os,omitempty"`
	Arch              string              `json:"arch,omitempty"`
	Connection        string              `json:"connection,omitempty"`
	AuthMode          string              `json:"authMode,omitempty"`
	Lifecycle         agent.LifecycleView `json:"lifecycle"`
	HasError          bool                `json:"hasError"`
	CloudGrantCount   int                 `json:"cloudGrantCount"`
	PersonalSlotCount int                 `json:"personalSlotCount"`
	OfflineWiped      bool                `json:"offlineWiped"`
	UsageCheckPending bool                `json:"usageCheckPending"`
	Background        *struct {
		Kind         string `json:"kind,omitempty"`
		SystemStatus string `json:"systemStatus,omitempty"`
		Enabled      bool   `json:"enabled"`
		Connected    bool   `json:"connected"`
	} `json:"background,omitempty"`
}

func projectDiagnostic(result any) (desktopDiagnostic, error) {
	var d desktopDiagnostic
	raw, err := json.Marshal(result)
	if err != nil || len(raw) == 0 || raw[0] != '{' || json.Unmarshal(raw, &d) != nil {
		return desktopDiagnostic{}, errors.New("无法验证诊断信息")
	}
	d.Lifecycle = agent.SanitizedLifecycleDiagnostic(d.Lifecycle)
	keep := func(field *string, allowed ...string) {
		if !slices.Contains(allowed, *field) {
			*field = ""
		}
	}
	keep(&d.OS, "darwin", "windows", "linux")
	keep(&d.Arch, "arm64", "amd64")
	keep(&d.AuthMode, "password", "mtls")
	keep(&d.Connection, "unenrolled", "disconnected", "connecting", "online", "reconnecting", "cert_expired", "revoked", "login_required")
	if d.Background != nil {
		keep(&d.Background.Kind, "none", "service", "session", "embedded")
		keep(&d.Background.SystemStatus, "unsupported", "notRegistered", "enabled", "requiresApproval", "unconfirmed", "notFound")
	}
	return d, nil
}

func validateReportPreview(result any) error {
	raw, err := json.Marshal(result)
	var preview struct{ Diagnostics map[string]any }
	if err == nil && json.Unmarshal(raw, &preview) == nil {
		if preview.Diagnostics == nil {
			return nil
		}
		// Decode first so escaped separators cannot evade the check.
		data, err := json.Marshal(preview.Diagnostics)
		if err == nil && !bytes.ContainsAny(data, "/\\") {
			_, err = projectDiagnostic(preview.Diagnostics)
			if err == nil {
				return nil
			}
		}
	}
	return errors.New("诊断附件未通过隐私检查，请取消附带日志后重新预览")
}
