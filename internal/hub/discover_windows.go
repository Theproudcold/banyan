//go:build windows

package hub

import (
	"net"

	"golang.org/x/sys/windows"
)

const sioUDPConnReset = 0x9800000C

func disableUDPConnReset(conn *net.UDPConn) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return
	}
	_ = raw.Control(func(fd uintptr) {
		// Pass a 4-byte zero buffer (FALSE) to suppress ICMP port-unreachable errors.
		var inBuf [4]byte
		var out uint32
		_ = windows.WSAIoctl(windows.Handle(fd), sioUDPConnReset, &inBuf[0], uint32(len(inBuf)), nil, 0, &out, nil, 0)
	})
}
