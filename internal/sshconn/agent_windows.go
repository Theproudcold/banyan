package sshconn

import (
	"io"
	"os"

	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/sys/windows"
)

func dialSSHAgent() (agent.ExtendedAgent, io.Closer, error) {
	const pipe = `\\.\pipe\openssh-ssh-agent`
	name, err := windows.UTF16PtrFromString(pipe)
	if err != nil {
		return nil, nil, err
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE,
		0, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OVERLAPPED, 0)
	if err != nil {
		return nil, nil, err
	}
	// os.File provides ReadFile/WriteFile and cancels pending overlapped I/O on close.
	conn := os.NewFile(uintptr(handle), pipe)
	return agent.NewClient(conn), conn, nil
}
