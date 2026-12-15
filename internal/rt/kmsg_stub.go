//go:build !linux

package rt

func openKernelLogDrainer() kmsgDrainer {
	return nil
}
