package alsa

import (
	"testing"
	"unsafe"
)

func TestALSAControlABISizes(t *testing.T) {
	if got := unsafe.Sizeof(sndCtlElemID{}); got != 64 {
		t.Fatalf("sndCtlElemID size = %d, want 64", got)
	}
	if got := unsafe.Sizeof(sndCtlElemInfo{}); got != 272 {
		t.Fatalf("sndCtlElemInfo size = %d, want 272", got)
	}
	if unsafe.Sizeof(uintptr(0)) == 8 {
		if got := unsafe.Sizeof(sndCtlElemList{}); got != 80 {
			t.Fatalf("64-bit sndCtlElemList size = %d, want 80", got)
		}
		if got := unsafe.Sizeof(sndCtlElemValue{}); got != 1224 {
			t.Fatalf("64-bit sndCtlElemValue size = %d, want 1224", got)
		}
	} else {
		if got := unsafe.Sizeof(sndCtlElemList{}); got != 72 {
			t.Fatalf("32-bit sndCtlElemList size = %d, want 72", got)
		}
		wantVal := uintptr(68) + unsafe.Sizeof(ctlValueAlignPad{}) + 512 + 128
		if got := unsafe.Sizeof(sndCtlElemValue{}); got != wantVal {
			t.Fatalf("32-bit sndCtlElemValue size = %d, want %d", got, wantVal)
		}
	}
}
