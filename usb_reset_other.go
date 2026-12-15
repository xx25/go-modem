//go:build !linux

package modem

import "errors"

// errUSBResetUnsupported is returned by the USB helpers on platforms
// where they are not implemented.
var errUSBResetUnsupported = errors.New("modem: USB device reset is supported on Linux only")

// GetUSBDeviceID finds the USB vendor:product IDs for a serial device.
// It is implemented on Linux only and returns an error elsewhere.
func GetUSBDeviceID(serialDevice string) (vendor, product string, err error) {
	return "", "", errUSBResetUnsupported
}

// ResetUSBDevice resets a USB device. It is implemented on Linux only
// and returns an error elsewhere.
func ResetUSBDevice(vendor, product string) error {
	return errUSBResetUnsupported
}
