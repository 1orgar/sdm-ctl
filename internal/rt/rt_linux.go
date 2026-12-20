//go:build linux

package rt

import (
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

const schedFIFO = 1

type schedParam struct {
	Priority int32
}

// PinProcessHousekeeping confines ALL existing and future Go runtime OS threads (sysmon, GC mark workers,
// netpoller, HTTP/SSE, UPnP, mDNS) to Housekeeping Cores (e.g. CPU 0-1 on 4-core NanoPi NEO3) via Linux
// sched_setaffinity across /proc/self/task/* and caps GOMAXPROCS accordingly.
// Dedicated RT threads (ALSA DMA on CPU 3, SDM-Link UDP on CPU 1) subsequently override ONLY their own locked TID.
func PinProcessHousekeeping(logger *slog.Logger) (pinned bool, hkCPUs string, gomaxprocs, pinnedTasks int) {
	layout := ComputeCoreLayout(runtime.NumCPU())
	hkCPUs = layout.HousekeepingCPUs
	gomaxprocs = layout.HousekeepingCount
	runtime.GOMAXPROCS(gomaxprocs)

	if layout.NumCPUs <= 1 {
		return false, hkCPUs, gomaxprocs, 0
	}

	var mask [16]uint64
	mask[0] = layout.HousekeepingMask

	// 1. Pin calling thread first so any concurrent clone() immediately inherits the housekeeping mask.
	if _, _, errno := syscall.Syscall(
		syscall.SYS_SCHED_SETAFFINITY,
		0,
		uintptr(unsafe.Sizeof(mask)),
		uintptr(unsafe.Pointer(&mask[0])),
	); errno == 0 {
		pinned = true
	}

	// 2. Pin every already-spawned Go runtime OS thread (sysmon, scavenger, M0..Mn) in /proc/self/task/*.
	if entries, err := os.ReadDir("/proc/self/task"); err == nil {
		for _, e := range entries {
			tid, convErr := strconv.Atoi(e.Name())
			if convErr != nil || tid <= 0 {
				continue
			}
			_, _, errno := syscall.Syscall(
				syscall.SYS_SCHED_SETAFFINITY,
				uintptr(tid),
				uintptr(unsafe.Sizeof(mask)),
				uintptr(unsafe.Pointer(&mask[0])),
			)
			if errno == 0 {
				pinnedTasks++
				pinned = true
			}
		}
	}

	if logger != nil {
		logger.Info("mandatory process housekeeping CPU pinning engaged",
			"housekeeping_cpus", hkCPUs,
			"gomaxprocs", gomaxprocs,
			"pinned_runtime_tasks", pinnedTasks,
			"isolated_usb_irq_core", layout.USBIRQCore,
			"isolated_audio_core", layout.AudioCore,
		)
	}
	return pinned, hkCPUs, gomaxprocs, pinnedTasks
}

// PinDedicatedRTThread pins a PERMANENT runtime.LockOSThread()-locked worker thread to `core`
// and promotes it to SCHED_FIFO `fifoPriority` (falling back to `niceFallback`).
// IMPORTANT: The caller MUST NEVER call runtime.UnlockOSThread(), ensuring this RT OS thread
// is never returned to Go's general goroutine worker pool!
func PinDedicatedRTThread(core, fifoPriority, niceFallback int, role string, logger *slog.Logger) RTStatus {
	layout := ComputeCoreLayout(runtime.NumCPU())
	tid := syscall.Gettid()

	st := RTStatus{
		Policy:           "SCHED_OTHER",
		HousekeepingCPUs: layout.HousekeepingCPUs,
		AudioCore:        layout.AudioCore,
		USBIRQCore:       layout.USBIRQCore,
		NetCore:          layout.NetThreadCore,
		NumCPUs:          layout.NumCPUs,
		AudioTID:         tid,
	}

	var mask [16]uint64
	if core >= 0 && core < len(mask)*64 {
		mask[core/64] |= 1 << uint(core%64)
		_, _, errno := syscall.Syscall(
			syscall.SYS_SCHED_SETAFFINITY,
			0,
			uintptr(unsafe.Sizeof(mask)),
			uintptr(unsafe.Pointer(&mask[0])),
		)
		if errno != 0 {
			st.Note = fmt.Sprintf("affinity err: %v", errno)
		} else {
			st.Enabled = true
		}
	}

	if fifoPriority > 0 {
		// On single-core boards (e.g. BeagleBone Black AM335x, NumCPUs == 1), all userland threads
		// share CPU 0 with Linux kernel threaded IRQ handlers (`irq/*`, running at SCHED_FIFO 50).
		// Cap userland RT priority below 50 on 1-core CPUs so USB/Ethernet hardware IRQ threads are never starved!
		if layout.NumCPUs <= 1 && fifoPriority >= 50 {
			switch {
			case fifoPriority >= 85:
				fifoPriority = 45
			case fifoPriority >= 80:
				fifoPriority = 44
			default:
				fifoPriority = 40
			}
		}
		param := schedParam{Priority: int32(fifoPriority)}
		_, _, errno := syscall.Syscall(
			syscall.SYS_SCHED_SETSCHEDULER,
			0,
			uintptr(schedFIFO),
			uintptr(unsafe.Pointer(&param)),
		)
		if errno == 0 {
			st.Enabled = true
			st.Policy = "SCHED_FIFO"
			st.Priority = fifoPriority
		} else if err := syscall.Setpriority(syscall.PRIO_PROCESS, tid, niceFallback); err == nil {
			st.Policy = "NICE"
			st.Priority = niceFallback
		} else if st.Note == "" {
			st.Note = fmt.Sprintf("rt sched err: %v", errno)
		}
	}

	if logger != nil {
		logger.Info("dedicated permanent RT thread pinned",
			"role", role,
			"tid", tid,
			"core", core,
			"policy", st.Policy,
			"prio", st.Priority,
		)
	}
	return st
}

// ApplyAudioThreadRT pins the dedicated permanent ALSA DMA OS thread to AudioCore at SCHED_FIFO priority 85.
func ApplyAudioThreadRT(logger *slog.Logger) RTStatus {
	return PinDedicatedRTThread(AudioCoreIndex(), 85, -18, "alsa-dma", logger)
}

// OptimizeSystemIRQs isolates Ethernet and USB IRQs away from the dedicated audio core
// on multi-core Linux SBCs (e.g. NanoPi NEO3 4x Cortex-A53) and switches audio core governor to performance.
func OptimizeSystemIRQs(logger *slog.Logger) (ethPinned, usbPinned int, governor string) {
	numCPUs := runtime.NumCPU()
	audioCore := AudioCoreIndex()

	// Set performance governor on both AudioCore and USBIRQCore so neither ALSA DMA nor xHCI 125us IRQs suffer DVFS transitions.
	layout := ComputeCoreLayout(numCPUs)
	for _, c := range []int{layout.USBIRQCore, audioCore} {
		p := fmt.Sprintf("/sys/devices/system/cpu/cpu%d/cpufreq/scaling_governor", c)
		if err := os.WriteFile(p, []byte("performance\n"), 0o644); err == nil && c == audioCore {
			governor = "performance"
		}
	}
	if governor == "" {
		govPath := fmt.Sprintf("/sys/devices/system/cpu/cpu%d/cpufreq/scaling_governor", audioCore)
		if raw, err := os.ReadFile(govPath); err == nil {
			governor = strings.TrimSpace(string(raw))
		}
	}

	if numCPUs < 3 {
		return 0, 0, governor
	}

	// Ethernet IRQs -> Core 0 (mask 0x1), USB host controller IRQs -> Core numCPUs-2 (e.g. Core 2 on 4-core).
	ethMask := fmt.Sprintf("%x\n", 1<<0)
	usbCore := numCPUs - 2
	usbMask := fmt.Sprintf("%x\n", 1<<uint(usbCore))

	raw, err := os.ReadFile("/proc/interrupts")
	if err != nil {
		return 0, 0, governor
	}

	for _, line := range strings.Split(string(raw), "\n") {
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		irqStr := strings.TrimSpace(line[:colon])
		irqNum, err := strconv.Atoi(irqStr)
		if err != nil || irqNum <= 0 {
			continue
		}
		lower := strings.ToLower(line[colon+1:])
		affPath := fmt.Sprintf("/proc/irq/%d/smp_affinity", irqNum)

		switch {
		case strings.Contains(lower, "eth") || strings.Contains(lower, "stmmac") || strings.Contains(lower, "gmac") || strings.Contains(lower, "end0"):
			if err := os.WriteFile(affPath, []byte(ethMask), 0o644); err == nil {
				ethPinned++
			}
		case strings.Contains(lower, "xhci") || strings.Contains(lower, "ehci") || strings.Contains(lower, "ohci") || strings.Contains(lower, "dwc") || strings.Contains(lower, "usb"):
			if err := os.WriteFile(affPath, []byte(usbMask), 0o644); err == nil {
				usbPinned++
			}
		}
	}

	if logger != nil && (ethPinned > 0 || usbPinned > 0) {
		logger.Info("isolated system IRQs away from audio core",
			"audio_core", audioCore,
			"eth_irqs_core0", ethPinned,
			"usb_irqs_core", usbCore,
			"usb_irqs_count", usbPinned,
			"governor", governor,
		)
	}
	return ethPinned, usbPinned, governor
}

// LockProcessMemory pins all current and future virtual memory pages of sdm-ctl into physical DRAM
// via mlockall(MCL_CURRENT | MCL_FUTURE) so the RT audio thread never experiences page-fault TLB traps (H9).
func LockProcessMemory(logger *slog.Logger) bool {
	const (
		mclCurrent = 1
		mclFuture  = 2
	)
	if err := syscall.Mlockall(mclCurrent | mclFuture); err != nil {
		if logger != nil {
			logger.Debug("mlockall unavailable (check LimitMEMLOCK)", "err", err)
		}
		return false
	}
	if logger != nil {
		logger.Info("locked process pages in physical RAM (mlockall MCL_CURRENT|MCL_FUTURE)")
	}
	return true
}
