package alsa

import "unsafe"

// ALSA Control interface constants (<uapi/sound/asound.h>).
const (
	ctlElemIfaceMixer = 2

	ctlElemTypeBoolean = 1
	ctlElemTypeInteger = 2

	ctlElemAccessRead  = 1 << 0
	ctlElemAccessWrite = 1 << 1
)

func ctlIOC(dir, typ, nr, size uintptr) uintptr {
	return (dir << 30) | (size << 16) | (typ << 8) | nr
}

var (
	ioctlCtlElemList  = ctlIOC(3, 'U', 0x10, unsafe.Sizeof(sndCtlElemList{}))
	ioctlCtlElemInfo  = ctlIOC(3, 'U', 0x11, unsafe.Sizeof(sndCtlElemInfo{}))
	ioctlCtlElemRead  = ctlIOC(3, 'U', 0x12, unsafe.Sizeof(sndCtlElemValue{}))
	ioctlCtlElemWrite = ctlIOC(3, 'U', 0x13, unsafe.Sizeof(sndCtlElemValue{}))
)

// sndCtlElemID matches Linux 64-bit `struct snd_ctl_elem_id` (64 bytes).
type sndCtlElemID struct {
	NumID     uint32
	Iface     int32
	Device    uint32
	Subdevice uint32
	Name      [44]byte
	Index     uint32
}

// sndCtlElemList matches `struct snd_ctl_elem_list` (80 bytes on 64-bit, 72 bytes on 32-bit).
type sndCtlElemList struct {
	Offset   uint32
	Space    uint32
	Used     uint32
	Count    uint32
	PIDs     uintptr
	Reserved [50]byte
}

// sndCtlElemInfo matches `struct snd_ctl_elem_info` (272 bytes on both 64-bit and 32-bit).
type sndCtlElemInfo struct {
	ID       sndCtlElemID
	Type     int32
	Access   uint32
	Count    uint32
	Owner    int32
	Value    [128]byte // union: integer { long min, max, step } (3x4B on 32-bit, 3x8B on 64-bit)
	Dimen    [4]uint16
	Reserved [56]byte
}

// sndCtlElemValue matches `struct snd_ctl_elem_value` (1224B on 64-bit, 712B on armv7 EABI, 708B on 386).
type sndCtlElemValue struct {
	ID       sndCtlElemID
	Indirect uint32
	_        ctlValueAlignPad
	Values   [128]int // `long value[128]` (512B on 32-bit, 1024B on 64-bit)
	TStamp   [2]int   // struct timespec (8B on 32-bit, 16B on 64-bit)
	Reserved [128 - unsafe.Sizeof([2]int{})]byte
}

// MixerInfo summarizes UAC2 hardware mixer capabilities and current state for a DAC.
type MixerInfo struct {
	Available     bool   `json:"available"`
	VolumeControl string `json:"volume_control,omitempty"`
	MuteControl   string `json:"mute_control,omitempty"`
	Volume        int    `json:"volume"` // 0..100
	Muted         bool   `json:"muted"`
}
