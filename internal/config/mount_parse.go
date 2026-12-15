package config

import (
	"os"
	"path/filepath"
	"strings"
)

// MountInfo describes the Linux mount point backing a given file path.
type MountInfo struct {
	MountPoint string
	FSType     string
	ReadOnly   bool
}

// InspectMountForPath parses /proc/mounts (if present) to find the deepest mount point
// containing targetPath and reports its filesystem type and read-only status.
func InspectMountForPath(targetPath string) MountInfo {
	raw, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return MountInfo{MountPoint: "/", FSType: "unknown", ReadOnly: false}
	}
	return parseProcMountsForPath(string(raw), targetPath)
}

func parseProcMountsForPath(procMounts, targetPath string) MountInfo {
	cleanTarget := filepath.Clean(targetPath)
	if cleanTarget == "" || cleanTarget == "." {
		cleanTarget = "/"
	}

	best := MountInfo{
		MountPoint: "/",
		FSType:     "unknown",
		ReadOnly:   false,
	}
	bestLen := -1

	for _, line := range strings.Split(procMounts, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		mp := unescapeMountPath(fields[1])
		fstype := fields[2]
		opts := fields[3]

		// Ignore pseudo rootfs entry when real ext4/overlay root entry follows.
		if fstype == "rootfs" && bestLen >= 0 {
			continue
		}

		if !pathUnderMount(cleanTarget, mp) {
			continue
		}
		if len(mp) >= bestLen {
			bestLen = len(mp)
			best = MountInfo{
				MountPoint: mp,
				FSType:     fstype,
				ReadOnly:   hasMountOption(opts, "ro"),
			}
		}
	}
	return best
}

func pathUnderMount(path, mountPoint string) bool {
	if mountPoint == "/" {
		return strings.HasPrefix(path, "/")
	}
	if path == mountPoint {
		return true
	}
	return strings.HasPrefix(path, mountPoint+"/")
}

func hasMountOption(opts, target string) bool {
	for _, opt := range strings.Split(opts, ",") {
		if opt == target {
			return true
		}
	}
	return false
}

func unescapeMountPath(s string) string {
	s = strings.ReplaceAll(s, `\040`, " ")
	s = strings.ReplaceAll(s, `\011`, "\t")
	return s
}
