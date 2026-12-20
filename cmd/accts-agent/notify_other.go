//go:build !darwin

package main

import (
	"context"
	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

func watchIntervention(context.Context, *agent.LocalIPCServer) {}
