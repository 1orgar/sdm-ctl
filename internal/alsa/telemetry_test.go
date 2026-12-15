package alsa

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTelemetryReadDSD512AndXRun(t *testing.T) {
	tmp := t.TempDir()
	sub0 := filepath.Join(tmp, "card2", "pcm0p", "sub0")
	if err := os.MkdirAll(sub0, 0o755); err != nil {
		t.Fatal(err)
	}

	hwParams := `access: RW_INTERLEAVED
format: DSD_U32_BE
subformat: STD
channels: 2
rate: 705600 (705600/1)
period_size: 44100
buffer_size: 176400
`
	statusRunning := `state: RUNNING
owner_pid   : 1234
trigger_time: 1234.5678
tstamp      : 1235.5678
delay       : 132300
avail       : 44100
avail_max   : 44100
`
	if err := os.WriteFile(filepath.Join(sub0, "hw_params"), []byte(hwParams), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub0, "status"), []byte(statusRunning), 0o644); err != nil {
		t.Fatal(err)
	}

	reader := NewTelemetryReader(tmp)
	snap := reader.Read(2)

	if snap.State != "RUNNING" {
		t.Errorf("expected RUNNING, got %s", snap.State)
	}
	if snap.Format != "DSD_U32_BE" {
		t.Errorf("expected DSD_U32_BE, got %s", snap.Format)
	}
	if snap.Rate != 705600 {
		t.Errorf("expected rate 705600, got %d", snap.Rate)
	}
	if snap.EffectiveRate != "22.5792 MHz (DSD512)" {
		t.Errorf("unexpected effective rate: %s", snap.EffectiveRate)
	}
	if snap.BufferFillPct != 75.0 {
		t.Errorf("expected BufferFillPct 75.0, got %.2f", snap.BufferFillPct)
	}
	if snap.XRunCount != 0 {
		t.Errorf("expected XRunCount 0, got %d", snap.XRunCount)
	}

	// Simulate XRUN transition
	if err := os.WriteFile(filepath.Join(sub0, "status"), []byte("state: XRUN\ndelay: 0\navail: 176400\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap = reader.Read(2)
	if snap.XRunCount != 1 {
		t.Errorf("expected XRunCount 1 after XRUN, got %d", snap.XRunCount)
	}

	// Repeated read in same XRUN state should not double-count
	snap = reader.Read(2)
	if snap.XRunCount != 1 {
		t.Errorf("expected XRunCount still 1, got %d", snap.XRunCount)
	}

	reader.ResetXRun()
	snap = reader.Read(2)
	if snap.XRunCount != 0 {
		t.Errorf("expected XRunCount 0 after reset, got %d", snap.XRunCount)
	}
}
