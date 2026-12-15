package modem

import (
	"fmt"
	"os"
	"time"
)

// WaitForDevice waits for a serial device to appear after USB reset.
// Returns nil if device appears within timeout, error otherwise.
func WaitForDevice(device string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	pollInterval := 200 * time.Millisecond

	for time.Now().Before(deadline) {
		if _, err := os.Stat(device); err == nil {
			// Device exists, wait a bit more for it to stabilize
			time.Sleep(500 * time.Millisecond)
			return nil
		}
		time.Sleep(pollInterval)
	}

	return fmt.Errorf("device %s did not appear within %v", device, timeout)
}
