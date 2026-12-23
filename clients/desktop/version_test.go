package main

import (
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

func TestSourceBuildMatchesAgent(t *testing.T) {
	if appBuildNumber() <= 0 || agent.Build != AppBuild {
		t.Fatalf("source builds must match: desktop %q, agent %q", AppBuild, agent.Build)
	}
}
