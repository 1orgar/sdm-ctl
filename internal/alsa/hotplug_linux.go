//go:build linux

package alsa

import (
	"bytes"
	"context"
	"log/slog"
	"syscall"
	"time"
)

// HotplugEvent describes a debounced USB/ALSA sound subsystem hot-plug event.
type HotplugEvent struct {
	Removed bool
	Added   bool
}

// WatchHotplug listens on Linux NETLINK_KOBJECT_UEVENT for `SUBSYSTEM=sound` events,
// debounces bursts (400 ms), and invokes onEvent on each settled change.
func WatchHotplug(ctx context.Context, logger *slog.Logger, onEvent func(HotplugEvent)) {
	fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, syscall.NETLINK_KOBJECT_UEVENT)
	if err != nil {
		logger.Warn("hotplug netlink socket unavailable", "err", err)
		return
	}
	defer syscall.Close(fd)

	sa := &syscall.SockaddrNetlink{
		Family: syscall.AF_NETLINK,
		Groups: 1, // kernel uevents
	}
	if err := syscall.Bind(fd, sa); err != nil {
		logger.Warn("hotplug netlink bind failed", "err", err)
		return
	}

	// Ensure recv wakes up periodically to observe ctx cancellation.
	tv := syscall.Timeval{Sec: 1, Usec: 0}
	_ = syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &tv)

	logger.Info("ALSA USB hot-plug watcher active (NETLINK_KOBJECT_UEVENT)")

	rawCh := make(chan string, 32)
	go func() {
		defer close(rawCh)
		buf := make([]byte, 8192)
		for {
			if ctx.Err() != nil {
				return
			}
			n, _, err := syscall.Recvfrom(fd, buf, 0)
			if err != nil {
				if err == syscall.EAGAIN || err == syscall.EWOULDBLOCK || err == syscall.EINTR {
					continue
				}
				return
			}
			action, ok := parseSoundUevent(buf[:n])
			if !ok {
				continue
			}
			select {
			case rawCh <- action:
			default:
			}
		}
	}()

	var (
		timer   *time.Timer
		timerCh <-chan time.Time
		pending HotplugEvent
	)

	for {
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return
		case action, ok := <-rawCh:
			if !ok {
				return
			}
			if action == "remove" {
				pending.Removed = true
			} else if action == "add" {
				pending.Added = true
			}
			if timer == nil {
				timer = time.NewTimer(400 * time.Millisecond)
				timerCh = timer.C
			} else {
				timer.Reset(400 * time.Millisecond)
			}
		case <-timerCh:
			ev := pending
			pending = HotplugEvent{}
			timer = nil
			timerCh = nil
			if ev.Added || ev.Removed {
				onEvent(ev)
			}
		}
	}
}

func parseSoundUevent(raw []byte) (action string, isSound bool) {
	parts := bytes.Split(raw, []byte{0})
	for _, p := range parts {
		if bytes.Equal(p, []byte("SUBSYSTEM=sound")) {
			isSound = true
		} else if bytes.HasPrefix(p, []byte("ACTION=")) {
			action = string(p[len("ACTION="):])
		}
	}
	if !isSound || (action != "add" && action != "remove") {
		return "", false
	}
	return action, true
}
