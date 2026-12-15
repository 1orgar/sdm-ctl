package config

import (
	"path/filepath"
	"testing"
)

func TestStateStoreSaveAndLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sdm-ctl", "state.json")
	store := NewStateStore(path, false)

	// Missing file returns zero state without error.
	st, err := store.Load()
	if err != nil {
		t.Fatalf("Load missing: %v", err)
	}
	if st.DACID != "" || st.DSDMode != "" {
		t.Fatalf("expected empty state, got %+v", st)
	}

	want := PersistedState{
		DACID:        "AUDIO",
		DSDMode:      "dop",
		FriendlyName: "SDM Lab Transport",
	}
	if err := store.Save(want); err != nil {
		t.Fatalf("Save: %v", err)
	}

	got, err := store.Load()
	if err != nil {
		t.Fatalf("Load saved: %v", err)
	}
	if got != want {
		t.Fatalf("Load = %+v, want %+v", got, want)
	}

	// Byte-identical save must skip disk I/O.
	if err := store.Save(want); err != nil {
		t.Fatalf("Save duplicate: %v", err)
	}
	status := store.Status()
	if status.FlashWrites != 1 || status.SkippedWrites != 1 || status.DirtyInRAM {
		t.Fatalf("unexpected dedup status: %+v", status)
	}
}

func TestStateStoreZeroDiskWriteAndCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sdm-ctl", "state.json")
	store := NewStateStore(path, false)
	store.SetZeroDiskWrite(true)

	ramState := PersistedState{
		DACID:   "SMSL",
		DSDMode: "native",
	}
	if err := store.Save(ramState); err != nil {
		t.Fatalf("Save in ZeroDiskWrite mode: %v", err)
	}

	st := store.Status()
	if st.FlashWrites != 0 || !st.DirtyInRAM || st.SkippedWrites != 1 {
		t.Fatalf("expected 0 flash writes and DirtyInRAM=true, got %+v", st)
	}

	// File on disk must still not exist before CommitToFlash.
	diskBefore, err := NewStateStore(path, false).Load()
	if err != nil {
		t.Fatalf("Load before commit: %v", err)
	}
	if diskBefore.DACID != "" {
		t.Fatalf("expected no disk file before commit, got %+v", diskBefore)
	}

	// Explicit CommitToFlash flushes RAM state to disk even while ZeroDiskWrite remains enabled.
	if err := store.CommitToFlash(nil); err != nil {
		t.Fatalf("CommitToFlash: %v", err)
	}
	stAfter := store.Status()
	if stAfter.FlashWrites != 1 || stAfter.DirtyInRAM {
		t.Fatalf("expected FlashWrites=1 and DirtyInRAM=false, got %+v", stAfter)
	}

	diskAfter, err := NewStateStore(path, false).Load()
	if err != nil {
		t.Fatalf("Load after commit: %v", err)
	}
	if diskAfter.DACID != "SMSL" || diskAfter.DSDMode != "native" {
		t.Fatalf("unexpected committed state: %+v", diskAfter)
	}
}

func TestParseProcMountsForPath(t *testing.T) {
	mockMounts := `rootfs / rootfs rw 0 0
/dev/mmcblk0p1 / ext4 ro,noatime,lazytime 0 0
tmpfs /tmp tmpfs rw,nosuid,nodev,noatime 0 0
tmpfs /var/log tmpfs rw,nosuid,nodev 0 0
`
	mRoot := parseProcMountsForPath(mockMounts, "/etc/sdm-ctl/state.json")
	if mRoot.MountPoint != "/" || mRoot.FSType != "ext4" || !mRoot.ReadOnly {
		t.Fatalf("unexpected root mount parse: %+v", mRoot)
	}

	mTmp := parseProcMountsForPath(mockMounts, "/tmp/test.json")
	if mTmp.MountPoint != "/tmp" || mTmp.FSType != "tmpfs" || mTmp.ReadOnly {
		t.Fatalf("unexpected tmp mount parse: %+v", mTmp)
	}
}
