package rt

import (
	"os"
	"path/filepath"
	"strings"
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

	// Physical USB cable/EMI error overrides generic blame.
	if blame := sc.AttributeXRUNWithUSB(USBHealthSnapshot{CableErrors: 1}); blame != "usb_cable_emi" {
		t.Fatalf("expected usb_cable_emi blame, got %q", blame)
	}

	sc.ResetStats()
	snap2 := sc.Snapshot()
	if snap2.Samples != 0 || snap2.XRUNBlame != "none" {
		t.Fatalf("reset failed: %+v", snap2)
	}
}

func TestDarkGateEngageAndRestore(t *testing.T) {
	tmp := t.TempDir()
	sysRoot := filepath.Join(tmp, "sys")
	procRoot := filepath.Join(tmp, "proc")

	// Mock LED sysfs: /sys/class/leds/status_led
	ledDir := filepath.Join(sysRoot, "class", "leds", "status_led")
	if err := os.MkdirAll(ledDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(ledDir, "trigger"), []byte("none usb-host [heartbeat] mmc0\n"), 0o644)
	_ = os.WriteFile(filepath.Join(ledDir, "brightness"), []byte("1\n"), 0o644)

	// Mock USB hub & DAC sysfs: /sys/devices/usb2/2-1/2-1:1.0
	hubPower := filepath.Join(sysRoot, "devices", "usb2", "power")
	dacPower := filepath.Join(sysRoot, "devices", "usb2", "2-1", "power")
	dacIface := filepath.Join(sysRoot, "devices", "usb2", "2-1", "2-1:1.0")
	soundCardDir := filepath.Join(sysRoot, "class", "sound", "card1")
	for _, d := range []string{hubPower, dacPower, dacIface, soundCardDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(hubPower, "control"), []byte("auto\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dacPower, "control"), []byte("auto\n"), 0o644)
	_ = os.Symlink(dacIface, filepath.Join(soundCardDir, "device"))

	// Mock VM dirty_writeback_centisecs & stat_interval (H2 + H10)
	vmDir := filepath.Join(procRoot, "sys", "vm")
	_ = os.MkdirAll(vmDir, 0o755)
	wbFile := filepath.Join(vmDir, "dirty_writeback_centisecs")
	_ = os.WriteFile(wbFile, []byte("500\n"), 0o644)
	statIntFile := filepath.Join(vmDir, "stat_interval")
	_ = os.WriteFile(statIntFile, []byte("1\n"), 0o644)

	// Mock /dev/cpu_dma_latency & cpuidle/state1 (H9)
	dmaLatFile := filepath.Join(tmp, "cpu_dma_latency")
	_ = os.WriteFile(dmaLatFile, []byte("9999"), 0o644)
	s0Dir := filepath.Join(sysRoot, "devices", "system", "cpu", "cpu3", "cpuidle", "state0")
	s1Dir := filepath.Join(sysRoot, "devices", "system", "cpu", "cpu3", "cpuidle", "state1")
	_ = os.MkdirAll(s0Dir, 0o755)
	_ = os.MkdirAll(s1Dir, 0o755)
	_ = os.WriteFile(filepath.Join(s0Dir, "disable"), []byte("0\n"), 0o644)
	_ = os.WriteFile(filepath.Join(s1Dir, "disable"), []byte("0\n"), 0o644)

	// Mock workqueue/cpumask & eth0 RPS rps_cpus (H10)
	wqDir := filepath.Join(sysRoot, "devices", "virtual", "workqueue")
	rpsDir := filepath.Join(sysRoot, "class", "net", "eth0", "queues", "rx-0")
	_ = os.MkdirAll(wqDir, 0o755)
	_ = os.MkdirAll(rpsDir, 0o755)
	_ = os.WriteFile(filepath.Join(wqDir, "cpumask"), []byte("f\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rpsDir, "rps_cpus"), []byte("f\n"), 0o644)

	gate := newDarkGateWithRoots(sysRoot, procRoot, dmaLatFile, 4, 3, true, false, nil)
	gate.SetStreaming(true, 1)

	st := gate.Status()
	if !st.Active || st.LEDsBlanked != 1 || st.USBPortsLocked != 2 || !st.WritebackDeferred {
		t.Fatalf("unexpected DarkGate active status: %+v", st)
	}
	if !st.CStateLocked || !st.CoreShielded || st.ShieldedQueues != 1 {
		t.Fatalf("expected CStateLocked & CoreShielded, got %+v", st)
	}
	rawDMA, _ := os.ReadFile(dmaLatFile)
	if len(rawDMA) < 4 || rawDMA[0] != 0 || rawDMA[1] != 0 || rawDMA[2] != 0 || rawDMA[3] != 0 {
		t.Fatalf("expected int32(0) written to cpu_dma_latency, got %v", rawDMA)
	}
	if got := readTrimFile(filepath.Join(s1Dir, "disable")); got != "1" {
		t.Fatalf("expected cpuidle state1 disable=1, got %q", got)
	}
	if got := readTrimFile(filepath.Join(wqDir, "cpumask")); got != "3" {
		t.Fatalf("expected workqueue cpumask=3 (evicted cpu2+cpu3), got %q", got)
	}
	if got := readTrimFile(filepath.Join(rpsDir, "rps_cpus")); got != "3" {
		t.Fatalf("expected rps_cpus=3 (evicted cpu2+cpu3), got %q", got)
	}
	if got := readTrimFile(statIntFile); got != "120" {
		t.Fatalf("expected vm.stat_interval=120, got %q", got)
	}

	if got := readTrimFile(filepath.Join(ledDir, "trigger")); got != "none" {
		t.Fatalf("expected LED trigger=none, got %q", got)
	}
	if got := readTrimFile(filepath.Join(hubPower, "control")); got != "on" {
		t.Fatalf("expected hub power/control=on, got %q", got)
	}
	if got := readTrimFile(filepath.Join(dacPower, "control")); got != "on" {
		t.Fatalf("expected DAC power/control=on, got %q", got)
	}
	if got := readTrimFile(wbFile); got != "60000" {
		t.Fatalf("expected dirty_writeback_centisecs=60000, got %q", got)
	}

	// Disengage when streaming stops -> everything must return to original values.
	gate.SetStreaming(false, 1)
	if gate.Status().Active {
		t.Fatalf("expected DarkGate inactive after stream stop")
	}
	if got := readTrimFile(filepath.Join(ledDir, "trigger")); got != "heartbeat" {
		t.Fatalf("expected restored LED trigger=heartbeat, got %q", got)
	}
	if got := readTrimFile(filepath.Join(hubPower, "control")); got != "auto" {
		t.Fatalf("expected restored hub power/control=auto, got %q", got)
	}
	if got := readTrimFile(wbFile); got != "500" {
		t.Fatalf("expected restored dirty_writeback_centisecs=500, got %q", got)
	}
	if got := readTrimFile(filepath.Join(s1Dir, "disable")); got != "0" {
		t.Fatalf("expected restored cpuidle state1 disable=0, got %q", got)
	}
	if got := readTrimFile(filepath.Join(wqDir, "cpumask")); got != "f" {
		t.Fatalf("expected restored workqueue cpumask=f, got %q", got)
	}
	if got := readTrimFile(filepath.Join(rpsDir, "rps_cpus")); got != "f" {
		t.Fatalf("expected restored rps_cpus=f, got %q", got)
	}
	if got := readTrimFile(statIntFile); got != "1" {
		t.Fatalf("expected restored vm.stat_interval=1, got %q", got)
	}
}

func TestGCFreezeControllerHeadlessAndUIUnfreeze(t *testing.T) {
	gc := NewGCFreezeController(true, nil)
	defer gc.Shutdown()

	// Headless stream (0 UI subscribers) -> must freeze GC.
	gc.Update(true, 0)
	st := gc.Status()
	if !st.Frozen || !st.Streaming || st.StreamGCCycles != 0 {
		t.Fatalf("expected GC frozen during headless stream, got %+v", st)
	}

	// Connecting a Web UI SSE subscriber -> must KEEP GC frozen (96 MiB ceiling guards RAM without mid-track GC!).
	gc.Update(true, 1)
	if !gc.Status().Frozen {
		t.Fatalf("expected GC to stay frozen when UI subscriber connects during active stream")
	}

	// Stopping stream -> unfreezes cleanly.
	gc.Update(false, 0)
	if gc.Status().Frozen {
		t.Fatalf("expected GC unfrozen when stream stops")
	}
}

func TestComputeCoreLayoutPartitions4CoreSBC(t *testing.T) {
	l := ComputeCoreLayout(4)
	if l.HousekeepingCPUs != "0-1" || l.HousekeepingMask != 0x3 || l.HousekeepingCount != 2 {
		t.Fatalf("unexpected 4-core housekeeping layout: %+v", l)
	}
	if l.EthIRQCore != 0 || l.NetThreadCore != 1 || l.USBIRQCore != 2 || l.AudioCore != 3 {
		t.Fatalf("unexpected 4-core IRQ/RT core assignment: %+v", l)
	}
}

func TestUSBHealthMonitorSysfsAndKernelClassification(t *testing.T) {
	tmp := t.TempDir()
	sysRoot := filepath.Join(tmp, "sys")
	procAsound := filepath.Join(tmp, "proc_asound")

	usbHub := filepath.Join(sysRoot, "devices", "usb2")
	usbDev := filepath.Join(usbHub, "2-1")
	usbIf := filepath.Join(usbDev, "2-1:1.0")
	cardLinkDir := filepath.Join(sysRoot, "class", "sound", "card1")
	cardProcDir := filepath.Join(procAsound, "card1")
	for _, d := range []string{
		filepath.Join(usbHub, "power"),
		filepath.Join(usbDev, "power"),
		usbIf,
		cardLinkDir,
		cardProcDir,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.Symlink(usbIf, filepath.Join(cardLinkDir, "device"))
	_ = os.WriteFile(filepath.Join(usbDev, "urbnum"), []byte("1000\n"), 0o644)
	_ = os.WriteFile(filepath.Join(usbDev, "speed"), []byte("480\n"), 0o644)
	_ = os.WriteFile(filepath.Join(usbDev, "idVendor"), []byte("152a\n"), 0o644)
	_ = os.WriteFile(filepath.Join(usbDev, "idProduct"), []byte("85dd\n"), 0o644)
	_ = os.WriteFile(filepath.Join(usbDev, "power", "control"), []byte("on\n"), 0o644)
	_ = os.WriteFile(filepath.Join(usbHub, "power", "control"), []byte("on\n"), 0o644)
	_ = os.WriteFile(filepath.Join(cardProcDir, "stream0"), []byte(`Playback:
  Status: Running
    Interface = 1
    Altset = 1
    Momentary freq = 48000 Hz (0x6.0002)
  Interface 1
    Altset 1
    Format: S32_LE
    Endpoint: 0x01 (1 OUT) (ASYNC)
    Data packet interval: 125 us
    Sync Endpoint: 0x81 (1 IN)
`), 0o644)

	mon := newUSBHealthMonitorWithRoots(sysRoot, procAsound)
	s1 := mon.SampleWithClock(1, true, 48000, 0)
	if !s1.Attached || s1.Status != "healthy" || s1.SpeedMbps != 480 || s1.VIDPID != "152a:85dd" {
		t.Fatalf("unexpected USB snapshot: %+v", s1)
	}
	// 0x6.0002 * 8000 = (6 + 2/65536)*8000 = 48000.24414 Hz -> +5.1 ppm
	if s1.ClockSource != "UAC2-0x81" || !s1.ClockStable || s1.ClockDriftPPM < 4.5 || s1.ClockDriftPPM > 5.6 {
		t.Fatalf("expected UAC2-0x81 +5.1 ppm crystal drift, got %+v", s1)
	}
	if s1.PacketInterval != "125 us" || !strings.HasPrefix(s1.SyncMode, "ASYNC") {
		t.Fatalf("unexpected stream0 parse: interval=%q sync=%q", s1.PacketInterval, s1.SyncMode)
	}

	time.Sleep(220 * time.Millisecond)
	_ = os.WriteFile(filepath.Join(usbDev, "urbnum"), []byte("1400\n"), 0o644)
	s2 := mon.Sample(1, true)
	if s2.URBsPerSec <= 0 {
		t.Fatalf("expected positive URBs/sec, got %d", s2.URBsPerSec)
	}

	// Simulate kernel cable EMI (-71 / -EPROTO) error line from /dev/kmsg.
	mon.IngestKernelLine("3,412,98234123,-;usb 2-1: cannot submit urb 0, error -71: protocol error", true)
	s3 := mon.Sample(1, true)
	if s3.CableErrors != 1 || s3.Status != "err_cable_emi" {
		t.Fatalf("expected err_cable_emi after -71 kmsg, got %+v", s3)
	}

	// Simulate VBUS over-current -> takes highest severity.
	mon.IngestKernelLine("3,413,98240000,-;usb usb2-port1: over-current condition", true)
	s4 := mon.Sample(1, true)
	if s4.PowerDrops != 1 || s4.Status != "err_power_vbus" {
		t.Fatalf("expected err_power_vbus after over-current, got %+v", s4)
	}

	mon.Reset()
	s5 := mon.Sample(1, false)
	if s5.Status != "healthy" || s5.CableErrors != 0 || s5.PowerDrops != 0 {
		t.Fatalf("expected healthy after Reset(), got %+v", s5)
	}
}
