package main

import (
	"errors"
	"os"
	"syscall"
)

// waitBrowserExit observes the exit without reaping the group leader. As for
// a PTY, use kqueue: Darwin's waitid can report stopped children too.
func waitBrowserExit(pid int) error {
	fd, err := syscall.Kqueue()
	if err != nil {
		return os.NewSyscallError("kqueue", err)
	}
	defer syscall.Close(fd)
	syscall.CloseOnExec(fd)
	change := syscall.Kevent_t{Ident: uint64(pid), Filter: syscall.EVFILT_PROC,
		Flags: syscall.EV_ADD | syscall.EV_ONESHOT, Fflags: syscall.NOTE_EXIT}
	for {
		_, err = syscall.Kevent(fd, []syscall.Kevent_t{change}, nil, nil)
		if err != syscall.EINTR {
			break
		}
	}
	if errors.Is(err, syscall.ESRCH) {
		return nil // Already exited, but not reaped.
	}
	if err != nil {
		return os.NewSyscallError("kevent", err)
	}
	var events [1]syscall.Kevent_t
	for {
		n, err := syscall.Kevent(fd, nil, events[:], nil)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return os.NewSyscallError("kevent", err)
		}
		if n > 0 {
			if events[0].Flags&syscall.EV_ERROR != 0 {
				return os.NewSyscallError("kevent", syscall.Errno(events[0].Data))
			}
			return nil
		}
	}
}
