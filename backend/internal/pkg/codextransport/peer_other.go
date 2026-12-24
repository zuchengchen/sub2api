//go:build !linux

package codextransport

import "net"

// The gateway sidecar is deployed on Linux. Unsupported hosts fail closed.
func sameUser(_ *net.UnixConn) bool { return false }
