package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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
}

// StateStore reads and atomically writes PersistedState to disk.
type StateStore struct {
	path   string
	dryRun bool
}

// NewStateStore creates a persistent state store backed by path.
func NewStateStore(path string, dryRun bool) *StateStore {
	return &StateStore{
		path:   path,
		dryRun: dryRun,
	}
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
	return st, nil
}

// Save atomically persists st to disk (no-op in dry-run mode).
func (s *StateStore) Save(st PersistedState) error {
	if s.dryRun || s.path == "" {
		return nil
	}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return atomicWriteFile(s.path, raw, 0o644)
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
