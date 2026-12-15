//go:build linux

package config

import (
	"fmt"
	"os"
	"syscall"
)

func syncDirAndBuffers(dir string) {
	if f, err := os.Open(dir); err == nil {
		_ = f.Sync()
		_ = f.Close()
	}
	syscall.Sync()
}

func remountFilesystem(mountPoint string, readOnly bool) error {
	var flags uintptr = syscall.MS_REMOUNT
	if readOnly {
		flags |= syscall.MS_RDONLY
	}
	if err := syscall.Mount("", mountPoint, "", flags, ""); err != nil {
		mode := "rw"
		if readOnly {
			mode = "ro"
		}
		return fmt.Errorf("remount %s (%s): %w", mountPoint, mode, err)
	}
	return nil
}
