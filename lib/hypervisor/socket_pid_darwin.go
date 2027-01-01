package hypervisor

import (
	"errors"
	"fmt"
	"net"
	"time"

	"golang.org/x/sys/unix"
)

// ResolveProcessPID asks the kernel for the process serving the control socket.
// Unlike command-line matching, this also works with a renamed VMM binary.
func ResolveProcessPID(socketPath string) (int, error) {
	conn, err := net.DialTimeout("unix", socketPath, time.Second)
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ECONNREFUSED) {
		return 0, ErrNoOwningProcess
	}
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	raw, err := conn.(*net.UnixConn).SyscallConn()
	if err != nil {
		return 0, err
	}
	var pid int
	var sockErr error
	err = raw.Control(func(fd uintptr) {
		pid, sockErr = unix.GetsockoptInt(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERPID)
	})
	if err != nil {
		return 0, err
	}
	if sockErr != nil {
		return 0, sockErr
	}
	if pid <= 0 {
		return 0, fmt.Errorf("invalid peer PID %d for %s", pid, socketPath)
	}
	return pid, nil
}

// ResolveProcessPIDForOwner needs no PID hint: the kernel identifies the peer.
func ResolveProcessPIDForOwner(socketPath string, _ int) (int, error) {
	return ResolveProcessPID(socketPath)
}
