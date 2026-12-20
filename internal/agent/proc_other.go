//go:build !windows

package agent

import (
	"context"
	"os/exec"
)

func newHiddenCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, name, args...)
}
