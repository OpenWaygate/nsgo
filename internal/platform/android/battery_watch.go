//go:build android

package android

import (
	"bytes"
	"sync"
	"syscall"
	"time"

	"github.com/nsgo-dev/nsgo/internal/driver"
)

const batteryPollInterval = 30 * time.Second

// watchBattery calls changed when the device's power supply changes, until stop runs. It listens for kernel power_supply uevents over NETLINK_KOBJECT_UEVENT with epoll and a wakeup pipe, and falls back to periodic polling when SELinux denies netlink and sysfs reports a battery.
func watchBattery(changed func()) func() {
	if stop := watchBatteryNetlink(changed); stop != nil {
		return stop
	}
	if readBattery().State == driver.BatteryUnknown {
		return func() {}
	}
	return watchBatteryPoll(batteryPollInterval, changed)
}

func watchBatteryNetlink(changed func()) func() {
	const netlinkKobjectEvent = 15 // NETLINK_KOBJECT_UEVENT
	fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_DGRAM|syscall.SOCK_NONBLOCK|syscall.SOCK_CLOEXEC, netlinkKobjectEvent)
	if err != nil {
		return nil
	}
	if err := syscall.Bind(fd, &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK, Groups: 1}); err != nil {
		syscall.Close(fd)
		return nil
	}
	var pipeFds [2]int
	if err := syscall.Pipe2(pipeFds[:], syscall.O_CLOEXEC|syscall.O_NONBLOCK); err != nil {
		syscall.Close(fd)
		return nil
	}
	epfd, err := syscall.EpollCreate1(syscall.EPOLL_CLOEXEC)
	if err != nil {
		syscall.Close(pipeFds[0])
		syscall.Close(pipeFds[1])
		syscall.Close(fd)
		return nil
	}
	addEvent := func(target int) error {
		ev := syscall.EpollEvent{Events: syscall.EPOLLIN, Fd: int32(target)}
		return syscall.EpollCtl(epfd, syscall.EPOLL_CTL_ADD, target, &ev)
	}
	if err := addEvent(fd); err != nil {
		syscall.Close(epfd)
		syscall.Close(pipeFds[0])
		syscall.Close(pipeFds[1])
		syscall.Close(fd)
		return nil
	}
	if err := addEvent(pipeFds[0]); err != nil {
		syscall.Close(epfd)
		syscall.Close(pipeFds[0])
		syscall.Close(pipeFds[1])
		syscall.Close(fd)
		return nil
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		var events [4]syscall.EpollEvent
		buf := make([]byte, 4096)
		powerSupply := []byte("power_supply")
		for {
			n, err := syscall.EpollWait(epfd, events[:], -1)
			if err != nil {
				if err == syscall.EINTR {
					continue
				}
				return
			}
			notify := false
			for i := range n {
				if int(events[i].Fd) == pipeFds[0] {
					return
				}
				if int(events[i].Fd) == fd {
					for {
						nr, rerr := syscall.Read(fd, buf)
						if nr > 0 && bytes.Contains(buf[:nr], powerSupply) {
							notify = true
						}
						if rerr != nil {
							if rerr == syscall.EINTR {
								continue
							}
							if rerr == syscall.EAGAIN || rerr == syscall.EWOULDBLOCK {
								break
							}
							return
						}
						if nr == 0 {
							break
						}
					}
				}
			}
			if notify {
				changed()
			}
		}
	}()

	var once sync.Once
	return func() {
		once.Do(func() {
			var b [1]byte
			_, _ = syscall.Write(pipeFds[1], b[:])
			<-done
			syscall.Close(epfd)
			syscall.Close(pipeFds[0])
			syscall.Close(pipeFds[1])
			syscall.Close(fd)
		})
	}
}
