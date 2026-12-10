//go:build !linux

package handoff

import "net"

// peer is unknown outside Linux: a stale hub is not killed.
func peer(conn *net.UnixConn) (pid, uid int) { return 0, -1 }
