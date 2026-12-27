//go:build !windows

package agent

import "syscall"

const checkupRefused = syscall.ECONNREFUSED
