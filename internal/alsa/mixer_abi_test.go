package alsa

import (
	"testing"
	"unsafe"
)

func TestALSAControlABISizes(t *testing.T) {
	if got := unsafe.Sizeof(sndCtlElemID{}); got != 64 {
		t.Fatalf("sndCtlElemID size = %d, want 64", got)
	}
	if got := unsafe.Sizeof(sndCtlElemList{}); got != 80 {
		t.Fatalf("sndCtlElemList size = %d, want 80", got)
	}
	if got := unsafe.Sizeof(sndCtlElemInfo{}); got != 272 {
		t.Fatalf("sndCtlElemInfo size = %d, want 272", got)
	}
	if got := unsafe.Sizeof(sndCtlElemValue{}); got != 1224 {
		t.Fatalf("sndCtlElemValue size = %d, want 1224", got)
	}
}
