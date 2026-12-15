package rt

import (
	"testing"
	"time"
)

func TestDeterminismScopePercentilesAndBlame(t *testing.T) {
	sc := NewDeterminismScope()
	sc.SetSystemIRQStatus(2, 3, "performance")

	exp := 10 * time.Millisecond
	for i := 1; i <= 100; i++ {
		// Simulated period writes hovering around 10ms with jitter 10..1000us
		sc.RecordPeriod(200*time.Microsecond, exp+time.Duration(i*10)*time.Microsecond, exp)
	}

	snap := sc.Snapshot()
	if !snap.Active || snap.Samples != 100 {
		t.Fatalf("unexpected active=%v samples=%d", snap.Active, snap.Samples)
	}
	if snap.P50Us < 450 || snap.P50Us > 550 {
		t.Fatalf("unexpected P50: %d us", snap.P50Us)
	}
	if snap.P99Us < 950 || snap.P99Us > 1000 {
		t.Fatalf("unexpected P99: %d us", snap.P99Us)
	}
	if snap.RT.PinnedEthIRQs != 2 || snap.RT.PinnedUSBIRQs != 3 {
		t.Fatalf("unexpected IRQ counts: %+v", snap.RT)
	}

	// Simulate a network stall exceeding 2x period -> XRUN blame should be network_stall.
	sc.RecordPeriod(35*time.Millisecond, exp, exp)
	if blame := sc.AttributeXRUN(); blame != "network_stall" {
		t.Fatalf("expected network_stall blame, got %q", blame)
	}

	sc.ResetStats()
	snap2 := sc.Snapshot()
	if snap2.Samples != 0 || snap2.XRUNBlame != "none" {
		t.Fatalf("reset failed: %+v", snap2)
	}
}
