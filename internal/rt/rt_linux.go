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

// ApplyAudioThreadRT pins the current locked OS thread to the dedicated audio CPU core
// and raises it to SCHED_FIFO real-time priority (falling back to nice -15 if unprivileged).
// Caller MUST invoke runtime.LockOSThread() before calling ApplyAudioThreadRT.
func ApplyAudioThreadRT(logger *slog.Logger) RTStatus {
	numCPUs := runtime.NumCPU()
	core := AudioCoreIndex()
	tid := syscall.Gettid()

	st := RTStatus{
		Policy:    "SCHED_OTHER",
		AudioCore: core,
		NumCPUs:   numCPUs,
		AudioTID:  tid,
	}

	// 1. Pin OS thread to dedicated audio core via sched_setaffinity.
	var mask [16]uint64
	if core >= 0 && core < len(mask)*64 {
		mask[core/64] |= 1 << uint(core%64)
		_, _, errno := syscall.Syscall(
			syscall.SYS_SCHED_SETAFFINITY,
			0, // current thread
			uintptr(unsafe.Sizeof(mask)),
			uintptr(unsafe.Pointer(&mask[0])),
		)
		if errno != 0 {
			st.Note = fmt.Sprintf("affinity err: %v", errno)
			if logger != nil {
				logger.Debug("sched_setaffinity failed", "core", core, "err", errno)
			}
		} else {
			st.Enabled = true
		}
	}

	// 2. Promote thread to SCHED_FIFO priority 80 (real-time audio DMA).
	param := schedParam{Priority: 80}
	_, _, errno := syscall.Syscall(
		syscall.SYS_SCHED_SETSCHEDULER,
		0, // current thread
		uintptr(schedFIFO),
		uintptr(unsafe.Pointer(&param)),
	)
	if errno == 0 {
		st.Enabled = true
		st.Policy = "SCHED_FIFO"
		st.Priority = int(param.Priority)
	} else {
		// Fallback to high nice priority (-15) when running without CAP_SYS_NICE.
		if err := syscall.Setpriority(syscall.PRIO_PROCESS, tid, -15); err == nil {
			st.Policy = "NICE"
			st.Priority = -15
		} else if st.Note == "" {
			st.Note = fmt.Sprintf("rt sched err: %v", errno)
		}
	}

	if logger != nil {
		logger.Info("audio thread auto-pinned",
			"tid", tid,
			"core", core,
			"policy", st.Policy,
			"prio", st.Priority,
		)
	}
	return st
}

// OptimizeSystemIRQs isolates Ethernet and USB IRQs away from the dedicated audio core
// on multi-core Linux SBCs (e.g. NanoPi NEO3 4x Cortex-A53) and switches audio core governor to performance.
func OptimizeSystemIRQs(logger *slog.Logger) (ethPinned, usbPinned int, governor string) {
	numCPUs := runtime.NumCPU()
	audioCore := AudioCoreIndex()

	// Best-effort governor readout / performance mode on audio core.
	govPath := fmt.Sprintf("/sys/devices/system/cpu/cpu%d/cpufreq/scaling_governor", audioCore)
	if err := os.WriteFile(govPath, []byte("performance\n"), 0o644); err == nil {
		governor = "performance"
	} else if raw, err := os.ReadFile(govPath); err == nil {
		governor = strings.TrimSpace(string(raw))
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
