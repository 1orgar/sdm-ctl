//go:build !linux

package config

import (
	"errors"
	"os"
)

func syncDirAndBuffers(dir string) {
	if f, err := os.Open(dir); err == nil {
		_ = f.Sync()
		_ = f.Close()
	}
}

func remountFilesystem(_ string, _ bool) error {
	return errors.New("filesystem remount is only supported on Linux")
}
