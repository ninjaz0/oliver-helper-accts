//go:build !darwin && !linux

package agent

import (
	"errors"
	"net"
)

func verifyPeerUID(*net.UnixConn) error {
	return errors.New("local Unix domain socket peer verification is unsupported on this OS")
}
