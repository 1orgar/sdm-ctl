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
}
