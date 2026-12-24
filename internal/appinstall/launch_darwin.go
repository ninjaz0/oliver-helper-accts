package appinstall

import (
	"context"
	"os/exec"
	"time"
)

func launchApp(path string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "/usr/bin/open", path).Run()
}
