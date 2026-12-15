//go:build linux

package rt

import (
	"io"
	"strings"
	"syscall"
)

type linuxKmsgDrainer struct {
	fd int
}

func openKernelLogDrainer() kmsgDrainer {
	fd, err := syscall.Open("/dev/kmsg", syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil
	}
	// Seek to end of ring buffer so historical boot messages are ignored.
	_, _ = syscall.Seek(fd, 0, io.SeekEnd)
	return &linuxKmsgDrainer{fd: fd}
}

func (d *linuxKmsgDrainer) Drain(fn func(msg string)) {
	if d == nil || d.fd < 0 {
		return
	}
	var buf [8192]byte
	// Cap per-poll drain at 64 records so we never spin if kmsg is noisy.
	for i := 0; i < 64; i++ {
		n, err := syscall.Read(d.fd, buf[:])
		if n > 0 {
			for _, line := range strings.Split(string(buf[:n]), "\n") {
				if strings.TrimSpace(line) != "" {
					fn(line)
				}
			}
		}
		if err != nil {
			// EPIPE occurs on /dev/kmsg if ring wrapped past our cursor; kernel auto-resets cursor on next read.
			if err == syscall.EPIPE {
				continue
			}
			return
		}
		if n == 0 {
			return
		}
	}
}

func (d *linuxKmsgDrainer) Close() {
	if d != nil && d.fd >= 0 {
		_ = syscall.Close(d.fd)
		d.fd = -1
	}
}
