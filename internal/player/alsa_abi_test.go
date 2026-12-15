package player

import (
	"testing"
	"unsafe"
)

func TestALSAKernelABISizes(t *testing.T) {
	if got := unsafe.Sizeof(sndPCMHWParams{}); got != 608 {
		t.Fatalf("sndPCMHWParams size = %d, want 608 (Linux 64-bit ABI)", got)
	}
	if got := unsafe.Sizeof(sndPCMSWParams{}); got != 136 {
		t.Fatalf("sndPCMSWParams size = %d, want 136 (Linux 64-bit ABI)", got)
	}
	if got := unsafe.Sizeof(sndXferi{}); got != 24 {
		t.Fatalf("sndXferi size = %d, want 24 (Linux 64-bit ABI)", got)
	}
	if got := unsafe.Sizeof(sndPCMSyncPtr{}); got != 136 {
		t.Fatalf("sndPCMSyncPtr size = %d, want 136 (Linux 64-bit ABI)", got)
	}
}
