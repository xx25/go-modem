package modem

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// GetUSBDeviceID finds the USB vendor:product IDs for a serial device.
// Maps /dev/ttyACM0 -> 0ace:1611 by following sysfs symlinks, so it is
// implemented on Linux only. Returns an error if the device is not
// USB-based.
func GetUSBDeviceID(serialDevice string) (vendor, product string, err error) {
	devName := filepath.Base(serialDevice)

	// Follow symlink: /sys/class/tty/ttyACM0/device -> ../../../1-9:1.0
	devicePath := filepath.Join("/sys/class/tty", devName, "device")
	resolved, err := filepath.EvalSymlinks(devicePath)
	if err != nil {
		return "", "", fmt.Errorf("failed to resolve device path: %w", err)
	}

	// Walk up the directory tree to find USB device with idVendor
	for dir := resolved; dir != "/" && dir != "."; dir = filepath.Dir(dir) {
		vendorFile := filepath.Join(dir, "idVendor")
		vendorData, err := os.ReadFile(vendorFile)
		if err != nil {
			continue // Not a USB device directory, keep walking up
		}

		vendor = strings.TrimSpace(string(vendorData))

		productFile := filepath.Join(dir, "idProduct")
		productData, err := os.ReadFile(productFile)
		if err != nil {
			return "", "", fmt.Errorf("found idVendor but not idProduct in %s", dir)
		}
		product = strings.TrimSpace(string(productData))

		return vendor, product, nil
	}

	return "", "", fmt.Errorf("USB device IDs not found for %s", serialDevice)
}

// ResetUSBDevice resets a USB device by running "sudo usbreset
// vendor:product", then waits three seconds for it to re-enumerate.
// Linux only; the process needs passwordless sudo for usbreset. The two
// values become an argument of that command, so pass only what
// GetUSBDeviceID returned.
func ResetUSBDevice(vendor, product string) error {
	deviceID := fmt.Sprintf("%s:%s", vendor, product)

	cmd := exec.Command("sudo", "usbreset", deviceID)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("usbreset %s failed: %v: %s", deviceID, err, strings.TrimSpace(string(output)))
	}

	// Wait for device to re-enumerate
	time.Sleep(3 * time.Second)
	return nil
}
