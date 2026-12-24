//go:build !windows

package hub

import "net"

func disableUDPConnReset(*net.UDPConn) {}
