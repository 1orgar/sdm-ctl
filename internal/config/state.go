package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// PersistedState holds user-selected settings saved across reboots.
type PersistedState struct {
	DACID          string `json:"dac_id,omitempty"`
	InputMode      string `json:"input_mode,omitempty"`
	DSDMode        string `json:"dsd_mode,omitempty"`
	BufferPreset   string `json:"buffer_preset,omitempty"`
	IOMode         string `json:"io_mode,omitempty"`
	BitPerfectLock *bool  `json:"bit_perfect_lock,omitempty"`
	FriendlyName   string `json:"friendly_name,omitempty"`
	LMSServer      string `json:"lms_server,omitempty"`

	// Purist Hardware & Appliance settings (H2, H3, H4, H6, H11, H15).
	DarkGate      *bool `json:"dark_gate,omitempty"`
	ZeroDiskWrite *bool `json:"zero_disk_write,omitempty"`
	GCFreeze      *bool `json:"gc_freeze,omitempty"`
	ClockHoldSec  *int  `json:"clock_hold_sec,omitempty"`
	QuietPHY      *bool `json:"quiet_phy,omitempty"`
	AltsetGuard   *bool `json:"altset_guard,omitempty"`
}

// StorageStatus exposes Zero-Disk-Write & Read-Only RootFS appliance telemetry.
type StorageStatus struct {
	ZeroDiskWrite bool   `json:"zero_disk_write"`
	MountPoint    string `json:"mount_point"`
	RootFSType    string `json:"rootfs_type"`
	RootReadOnly  bool   `json:"root_read_only"`
	DirtyInRAM    bool   `json:"dirty_in_ram"`
	FlashWrites   uint64 `json:"flash_writes"`
	SkippedWrites uint64 `json:"skipped_writes"`
	LastCommitAt  string `json:"last_commit_at,omitempty"`
}

// StateStore reads and atomically writes PersistedState to disk, supporting
// Zero-Disk-Write RAM-only locking, byte-level write deduplication, and
// transactional remount,rw -> fsync -> sync -> remount,ro commits on Read-Only RootFS appliances.
type StateStore struct {
	path   string
	dryRun bool

	mu            sync.Mutex
	zeroDiskWrite bool
	persistedRaw  []byte
	latestState   PersistedState
	hasLatest     bool
	dirtyInRAM    bool
	flashWrites   uint64
	skippedWrites uint64
	lastCommitAt  time.Time
}

// NewStateStore creates a persistent state store backed by path.
func NewStateStore(path string, dryRun bool) *StateStore {
	return &StateStore{
		path:   path,
		dryRun: dryRun,
	}
}

// SetZeroDiskWrite toggles RAM-only runtime mode (when true, Save keeps changes in RAM with 0 flash writes).
func (s *StateStore) SetZeroDiskWrite(enabled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.zeroDiskWrite = enabled
}

// ZeroDiskWrite reports whether RAM-only zero-disk-write mode is active.
func (s *StateStore) ZeroDiskWrite() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.zeroDiskWrite
}

// Load reads persisted state from disk. Missing files return an empty state and nil error.
func (s *StateStore) Load() (PersistedState, error) {
	if s.path == "" {
		return PersistedState{}, nil
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return PersistedState{}, nil
		}
		return PersistedState{}, err
	}
	var st PersistedState
	if err := json.Unmarshal(raw, &st); err != nil {
		return PersistedState{}, err
	}

	norm, normErr := marshalState(st)
	s.mu.Lock()
	if normErr == nil {
		s.persistedRaw = norm
	} else {
		s.persistedRaw = append([]byte(nil), raw...)
	}
	s.latestState = st
	s.hasLatest = true
	s.dirtyInRAM = false
	s.mu.Unlock()
	return st, nil
}

// Save updates in-memory state and atomically persists st to disk unless dry-run,
// byte-identical to flash, or Zero-Disk-Write RAM-only mode is active.
// If the backing Linux filesystem is mounted read-only (ro) and Zero-Disk-Write is off,
// Save transparently executes a sub-10ms remount,rw -> atomic fsync -> sync -> remount,ro transaction.
func (s *StateStore) Save(st PersistedState) error {
	raw, err := marshalState(st)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.latestState = st
	s.hasLatest = true

	if s.dryRun || s.path == "" {
		return nil
	}

	// Byte-identical deduplication: never wear microSD flash when nothing actually changed.
	if len(s.persistedRaw) > 0 && bytes.Equal(raw, s.persistedRaw) {
		s.dirtyInRAM = false
		s.skippedWrites++
		return nil
	}

	if s.zeroDiskWrite {
		s.dirtyInRAM = true
		s.skippedWrites++
		return nil
	}

	return s.commitLocked(raw)
}

// CommitToFlash explicitly flushes the latest in-memory PersistedState to flash storage,
// performing a brief remount,rw -> atomic fsync -> sync -> remount,ro cycle if the mount is read-only.
func (s *StateStore) CommitToFlash(override *PersistedState) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if override != nil {
		s.latestState = *override
		s.hasLatest = true
	}
	if s.dryRun || s.path == "" || !s.hasLatest {
		return nil
	}
	raw, err := marshalState(s.latestState)
	if err != nil {
		return err
	}
	if len(s.persistedRaw) > 0 && bytes.Equal(raw, s.persistedRaw) {
		s.dirtyInRAM = false
		return nil
	}
	return s.commitLocked(raw)
}

func (s *StateStore) commitLocked(raw []byte) error {
	mnt := InspectMountForPath(s.path)
	needRemountRO := false
	if mnt.ReadOnly && mnt.FSType != "overlay" && mnt.MountPoint != "" {
		if err := remountFilesystem(mnt.MountPoint, false); err != nil {
			return err
		}
		needRemountRO = true
		defer func() {
			_ = remountFilesystem(mnt.MountPoint, true)
		}()
	}

	if err := atomicWriteFile(s.path, raw, 0o644); err != nil {
		return err
	}
	syncDirAndBuffers(filepath.Dir(s.path))
	if needRemountRO {
		if err := remountFilesystem(mnt.MountPoint, true); err != nil {
			return err
		}
		needRemountRO = false
	}

	s.persistedRaw = append([]byte(nil), raw...)
	s.dirtyInRAM = false
	s.flashWrites++
	s.lastCommitAt = time.Now()
	return nil
}

// SetRootReadOnly remounts the filesystem backing s.path (typically "/") as read-only or read-write.
func (s *StateStore) SetRootReadOnly(readOnly bool) error {
	if s.dryRun {
		return nil
	}
	target := s.path
	if target == "" {
		target = "/"
	}
	mnt := InspectMountForPath(target)
	mp := mnt.MountPoint
	if mp == "" {
		mp = "/"
	}
	if readOnly {
		syncDirAndBuffers(filepath.Dir(target))
	}
	return remountFilesystem(mp, readOnly)
}

// Status returns live Zero-Disk-Write and Read-Only RootFS telemetry.
func (s *StateStore) Status() StorageStatus {
	target := s.path
	if target == "" {
		target = "/"
	}
	mnt := InspectMountForPath(target)

	s.mu.Lock()
	defer s.mu.Unlock()
	st := StorageStatus{
		ZeroDiskWrite: s.zeroDiskWrite,
		MountPoint:    mnt.MountPoint,
		RootFSType:    mnt.FSType,
		RootReadOnly:  mnt.ReadOnly,
		DirtyInRAM:    s.dirtyInRAM,
		FlashWrites:   s.flashWrites,
		SkippedWrites: s.skippedWrites,
	}
	if !s.lastCommitAt.IsZero() {
		st.LastCommitAt = s.lastCommitAt.Format("15:04:05")
	}
	return st
}

func marshalState(st PersistedState) ([]byte, error) {
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// atomicWriteFile writes data to a temporary file in the same directory and renames it into place.
func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, ".sdm-ctl-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		if tmpName != "" {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	tmpName = ""
	return nil
}
