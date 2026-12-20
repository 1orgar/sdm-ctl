//go:build arm

package alsa

import "unsafe"

// Compile-time 32-bit ARM EABI ALSA Control UAPI struct size verification (<uapi/sound/asound.h>).
var (
	_ [64 - unsafe.Sizeof(sndCtlElemID{})]byte
	_ [unsafe.Sizeof(sndCtlElemID{}) - 64]byte
	_ [72 - unsafe.Sizeof(sndCtlElemList{})]byte
	_ [unsafe.Sizeof(sndCtlElemList{}) - 72]byte
	_ [272 - unsafe.Sizeof(sndCtlElemInfo{})]byte
	_ [unsafe.Sizeof(sndCtlElemInfo{}) - 272]byte
	_ [712 - unsafe.Sizeof(sndCtlElemValue{})]byte
	_ [unsafe.Sizeof(sndCtlElemValue{}) - 712]byte
)
