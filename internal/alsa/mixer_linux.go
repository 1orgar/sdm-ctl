//go:build linux

package alsa

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
	"syscall"
	"unsafe"
)

type ctlElemMeta struct {
	id    sndCtlElemID
	name  string
	count uint32
	min   int64
	max   int64
}

// ProbeMixer inspects /dev/snd/controlC<cardIndex> for UAC2 Playback Volume and Playback Switch controls.
func ProbeMixer(cardIndex int) MixerInfo {
	fd, err := openCtl(cardIndex)
	if err != nil {
		return MixerInfo{Volume: 100}
	}
	defer syscall.Close(fd)

	vol, sw := findPlaybackControls(fd)
	if vol == nil && sw == nil {
		return MixerInfo{Available: false, Volume: 100}
	}

	info := MixerInfo{
		Available: true,
		Volume:    100,
	}

	if vol != nil {
		info.VolumeControl = vol.name
		if vals, err := readElem(fd, vol.id); err == nil && vol.max > vol.min {
			raw := vals[0]
			pct := int(math.Round(float64(raw-vol.min) / float64(vol.max-vol.min) * 100.0))
			if pct < 0 {
				pct = 0
			}
			if pct > 100 {
				pct = 100
			}
			info.Volume = pct
		}
	}

	if sw != nil {
		info.MuteControl = sw.name
		if vals, err := readElem(fd, sw.id); err == nil {
			// In ALSA Playback Switch: 1 = unmuted (ON), 0 = muted (OFF).
			info.Muted = vals[0] == 0
		}
	}

	return info
}

// SetHardwareVolume sets the DAC's UAC2 Playback Volume control (0..100%).
func SetHardwareVolume(cardIndex int, pct int) error {
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}

	fd, err := openCtl(cardIndex)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)

	vol, _ := findPlaybackControls(fd)
	if vol == nil {
		return errors.New("DAC does not expose a writable UAC2 Playback Volume control")
	}

	target := vol.min + int64(math.Round(float64(pct)/100.0*float64(vol.max-vol.min)))
	if target < vol.min {
		target = vol.min
	}
	if target > vol.max {
		target = vol.max
	}

	return writeElemUniform(fd, vol.id, vol.count, target)
}

// SetHardwareMute toggles the DAC's UAC2 Playback Switch (muted=true -> switch=0).
func SetHardwareMute(cardIndex int, muted bool) error {
	fd, err := openCtl(cardIndex)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)

	_, sw := findPlaybackControls(fd)
	if sw == nil {
		return errors.New("DAC does not expose a writable UAC2 Playback Switch control")
	}

	val := int64(1)
	if muted {
		val = 0
	}
	return writeElemUniform(fd, sw.id, sw.count, val)
}

func openCtl(cardIndex int) (int, error) {
	path := fmt.Sprintf("/dev/snd/controlC%d", cardIndex)
	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("open %s: %w", path, err)
	}
	return fd, nil
}

func findPlaybackControls(fd int) (vol *ctlElemMeta, sw *ctlElemMeta) {
	var list sndCtlElemList
	if err := ctlIoctl(fd, ioctlCtlElemList, unsafe.Pointer(&list)); err != nil || list.Count == 0 {
		return nil, nil
	}

	ids := make([]sndCtlElemID, list.Count)
	list.Offset = 0
	list.Space = list.Count
	list.PIDs = uintptr(unsafe.Pointer(&ids[0]))
	if err := ctlIoctl(fd, ioctlCtlElemList, unsafe.Pointer(&list)); err != nil {
		return nil, nil
	}

	for i := uint32(0); i < list.Used; i++ {
		if ids[i].Iface != ctlElemIfaceMixer {
			continue
		}
		var info sndCtlElemInfo
		info.ID = ids[i]
		if err := ctlIoctl(fd, ioctlCtlElemInfo, unsafe.Pointer(&info)); err != nil {
			continue
		}
		if info.Access&ctlElemAccessWrite == 0 || info.Count == 0 {
			continue
		}

		name := cString(info.ID.Name[:])
		lower := strings.ToLower(name)
		if strings.Contains(lower, "capture") || strings.Contains(lower, "mic") {
			continue
		}

		if info.Type == ctlElemTypeInteger && strings.Contains(lower, "volume") {
			var minV, maxV int64
			if unsafe.Sizeof(uintptr(0)) == 8 {
				minV = int64(binary.LittleEndian.Uint64(info.Value[0:8]))
				maxV = int64(binary.LittleEndian.Uint64(info.Value[8:16]))
			} else {
				minV = int64(int32(binary.LittleEndian.Uint32(info.Value[0:4])))
				maxV = int64(int32(binary.LittleEndian.Uint32(info.Value[4:8])))
			}
			if maxV > minV {
				meta := &ctlElemMeta{id: info.ID, name: name, count: info.Count, min: minV, max: maxV}
				// Prefer explicit "Playback Volume" over generic controls.
				if vol == nil || strings.Contains(lower, "playback") {
					vol = meta
				}
			}
		}

		if info.Type == ctlElemTypeBoolean && strings.Contains(lower, "switch") {
			meta := &ctlElemMeta{id: info.ID, name: name, count: info.Count}
			if sw == nil || strings.Contains(lower, "playback") {
				sw = meta
			}
		}
	}

	return vol, sw
}

func readElem(fd int, id sndCtlElemID) ([128]int64, error) {
	var (
		val sndCtlElemValue
		out [128]int64
	)
	val.ID = id
	if err := ctlIoctl(fd, ioctlCtlElemRead, unsafe.Pointer(&val)); err != nil {
		return out, err
	}
	for i, v := range val.Values {
		out[i] = int64(v)
	}
	return out, nil
}

func writeElemUniform(fd int, id sndCtlElemID, count uint32, v int64) error {
	var val sndCtlElemValue
	val.ID = id
	if count > 128 {
		count = 128
	}
	for i := uint32(0); i < count; i++ {
		val.Values[i] = int(v)
	}
	return ctlIoctl(fd, ioctlCtlElemWrite, unsafe.Pointer(&val))
}

func ctlIoctl(fd int, req uintptr, ptr unsafe.Pointer) error {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), req, uintptr(ptr))
	if errno != 0 {
		return errno
	}
	return nil
}

func cString(b []byte) string {
	if idx := bytes.IndexByte(b, 0); idx >= 0 {
		return string(b[:idx])
	}
	return string(b)
}
