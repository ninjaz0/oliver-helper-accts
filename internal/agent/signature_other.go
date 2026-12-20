//go:build unix && (!darwin || !cgo)

package agent

import "net"

func verifyPeerSignature(*net.UnixConn, bool) error { return nil }
