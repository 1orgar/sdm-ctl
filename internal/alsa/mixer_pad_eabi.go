//go:build !386

package alsa

// On 64-bit Linux (arm64/amd64) and 32-bit ARM EABI (armv7 AAPCS), GCC aligns
// `union value` (containing `long long value[64]`) to 8 bytes (offset 72 after 68B header).
type ctlValueAlignPad [4]byte
