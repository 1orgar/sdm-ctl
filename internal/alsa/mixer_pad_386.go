//go:build 386

package alsa

// On 32-bit i386 System V ABI, GCC aligns `long long` to 4 bytes (offset 68, zero padding).
type ctlValueAlignPad [0]byte
