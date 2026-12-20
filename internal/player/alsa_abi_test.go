package player

import (
	"testing"
	"unsafe"
)

func TestALSAKernelABISizes(t *testing.T) {
	var want map[string]uintptr
	if unsafe.Sizeof(uintptr(0)) == 8 {
		want = map[string]uintptr{
			"sndPCMHWParams": 608,
			"sndPCMSWParams": 136,
			"sndXferi":       24,
			"sndPCMSyncPtr":  136,
		}
	} else {
		want = map[string]uintptr{
			"sndPCMHWParams": 604,
			"sndPCMSWParams": 104,
			"sndXferi":       12,
			"sndPCMSyncPtr":  132,
		}
	}
	got := map[string]uintptr{
		"sndPCMHWParams": unsafe.Sizeof(sndPCMHWParams{}),
		"sndPCMSWParams": unsafe.Sizeof(sndPCMSWParams{}),
		"sndXferi":       unsafe.Sizeof(sndXferi{}),
		"sndPCMSyncPtr":  unsafe.Sizeof(sndPCMSyncPtr{}),
	}
	for name, size := range want {
		if got[name] != size {
			t.Fatalf("%s size = %d, want %d (ptr=%d)", name, got[name], size, unsafe.Sizeof(uintptr(0)))
		}
	}

	if size := (ioctlPCMHWRefine >> 16) & 0x3fff; uintptr(size) != unsafe.Sizeof(sndPCMHWParams{}) {
		t.Fatalf("ioctlPCMHWRefine size = %d, want %d", size, unsafe.Sizeof(sndPCMHWParams{}))
	}
	if size := (ioctlPCMSyncPtr >> 16) & 0x3fff; uintptr(size) != unsafe.Sizeof(sndPCMSyncPtr{}) {
		t.Fatalf("ioctlPCMSyncPtr size = %d, want %d", size, unsafe.Sizeof(sndPCMSyncPtr{}))
	}
	if size := (ioctlPCMWriteIFrames >> 16) & 0x3fff; uintptr(size) != unsafe.Sizeof(sndXferi{}) {
		t.Fatalf("ioctlPCMWriteIFrames size = %d, want %d", size, unsafe.Sizeof(sndXferi{}))
	}
}
