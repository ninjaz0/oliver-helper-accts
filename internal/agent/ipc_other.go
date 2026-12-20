//go:build !unix

package agent

import (
	"context"
	"errors"
)

var errUnixIPCUnsupported = errors.New("当前操作系统不支持本地 Unix Socket IPC")

// Serve is unsupported on this OS; desktop shells should drive Core in-process.
func (s *LocalIPCServer) Serve(ctx context.Context) error {
	return errUnixIPCUnsupported
}

// ServeUnix is unsupported on this OS; desktop shells should drive Core in-process.
func ServeUnix(ctx context.Context, c *Core, socketPath string) error {
	return errUnixIPCUnsupported
}
