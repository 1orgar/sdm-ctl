//go:build arm || 386

package player

import "unsafe"

// Compile-time 32-bit Linux ALSA UAPI struct size verification (<uapi/sound/asound.h>).
var (
	_ [604 - unsafe.Sizeof(sndPCMHWParams{})]byte
	_ [unsafe.Sizeof(sndPCMHWParams{}) - 604]byte
	_ [104 - unsafe.Sizeof(sndPCMSWParams{})]byte
	_ [unsafe.Sizeof(sndPCMSWParams{}) - 104]byte
	_ [12 - unsafe.Sizeof(sndXferi{})]byte
	_ [unsafe.Sizeof(sndXferi{}) - 12]byte
	_ [132 - unsafe.Sizeof(sndPCMSyncPtr{})]byte
	_ [unsafe.Sizeof(sndPCMSyncPtr{}) - 132]byte
)
