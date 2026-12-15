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

// sndCtlElemList matches Linux 64-bit `struct snd_ctl_elem_list` (80 bytes).
type sndCtlElemList struct {
	Offset   uint32
	Space    uint32
	Used     uint32
	Count    uint32
	PIDs     uintptr
	Reserved [50]byte
	_        [6]byte // 8-byte struct tail alignment on 64-bit
}

// sndCtlElemInfo matches Linux 64-bit `struct snd_ctl_elem_info` (272 bytes).
type sndCtlElemInfo struct {
	ID       sndCtlElemID
	Type     int32
	Access   uint32
	Count    uint32
	Owner    int32
	Value    [128]byte // union: integer { int64 min, max, step } at offset 0..24
	Dimen    [4]uint16
	Reserved [56]byte
}

// sndCtlElemValue matches Linux 64-bit `struct snd_ctl_elem_value` (1224 bytes).
type sndCtlElemValue struct {
	ID       sndCtlElemID
	Indirect uint32
	_        uint32      // 8-byte alignment padding before union
	Values   [128]int64  // union: long value[128]
	TStamp   [2]int64    // struct timespec (16 bytes)
	Reserved [112]byte
}

// MixerInfo summarizes UAC2 hardware mixer capabilities and current state for a DAC.
type MixerInfo struct {
	Available     bool   `json:"available"`
	VolumeControl string `json:"volume_control,omitempty"`
	MuteControl   string `json:"mute_control,omitempty"`
	Volume        int    `json:"volume"` // 0..100
	Muted         bool   `json:"muted"`
}
