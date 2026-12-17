package modem

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Answer picks up an incoming call. It optionally waits up to
// ringTimeout for at least one RING indication on the line, sends
// ATA, reads the response up to connectTimeout, and waits up to
// carrierTimeout for DCD to come up after CONNECT.
//
// Pass ringTimeout = 0 to answer immediately without first looking
// for a RING token (e.g. when the caller has already observed RING
// through a separate poll loop). The returned *DialResult mirrors
// Dial's contract — non-nil even on error, with timing and outcome
// fields populated.
func (m *Modem) Answer(ringTimeout, connectTimeout, carrierTimeout time.Duration) (*DialResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	startTime := time.Now()
	result := &DialResult{} // Always non-nil per contract

	if m.port == nil {
		result.Error = "modem not open"
		result.DialTime = time.Since(startTime)
		return result, errors.New("modem not open")
	}

	if m.inDataMode {
		result.Error = "modem in data mode"
		result.DialTime = time.Since(startTime)
		return result, errors.New("modem in data mode, call Hangup() first")
	}

	// DSR pre-flight: if enabled and DSR is readably low, the modem is
	// unplugged/off/wedged — fail fast instead of answering into a dead
	// line. lineReadyLocked is the no-lock form (we already hold m.mu).
	if m.config.RequireDSR {
		if ready, known := m.lineReadyLocked(); known && !ready {
			result.Error = "DSR low"
			result.DialTime = time.Since(startTime)
			return result, errors.New("modem not ready: DSR low")
		}
	}

	if ringTimeout > 0 {
		rings, err := m.waitForRingLocked(ringTimeout)
		if err != nil {
			result.Error = "no ring"
			result.DialTime = time.Since(startTime)
			return result, fmt.Errorf("wait for RING: %w", err)
		}
		result.RingCount = rings
	}

	// Flush any leftover bytes (RING tokens, etc.) before issuing ATA
	// so the response parser sees only the ATA echo + outcome.
	_ = m.port.ResetInputBuffer()

	// Bounded command-mode write; see Dial for why an unbounded one here
	// can wedge the line for the process lifetime.
	if err := m.writeLocked([]byte(ATA + "\r")); err != nil {
		result.Error = "write error"
		result.DialTime = time.Since(startTime)
		return result, fmt.Errorf("failed to send ATA: %w", err)
	}

	response, early, err := m.readDialResponseLocked(connectTimeout)
	result.DialTime = time.Since(startTime)
	if err != nil {
		result.Error = "timeout"
		return result, fmt.Errorf("answer timeout: %w", err)
	}

	// readDialResponseLocked already counts any RINGs that arrived
	// after we sent ATA (rare but possible); fold them into the total.
	result.RingCount += strings.Count(response, ResponseRing)

	if IsConnectResponse(response) {
		result.ConnectString = extractConnectLine(response)
		info := ParseConnectInfo(result.ConnectString)
		result.ConnectSpeed = info.Speed
		result.ConnectSpeedTX = info.SpeedTX
		result.ConnectSpeedRX = info.SpeedRX
		result.Protocol = info.Protocol

		connectTime := time.Now()
		if err := m.waitForDCDLocked(carrierTimeout); err != nil {
			result.Error = "no carrier detect"
			return result, fmt.Errorf("carrier detect timeout: %w", err)
		}
		result.CarrierTime = time.Since(connectTime)

		m.enterDataModeLocked()
		m.keepEarlyData(early)
		result.Success = true
		return result, nil
	}

	if failed, reason := IsFailureResponse(response); failed {
		result.Error = reason
		return result, nil
	}

	result.Error = "unknown response: " + strings.TrimSpace(response)
	return result, nil
}

// ErrPortUnreadable means every read against the port failed for a
// whole poll window with no clean read in between: the device is almost
// certainly unplugged, powered off or wedged, as opposed to a merely
// quiet idle line (which reads back (0, nil)). WaitForRing returns it
// wrapped, so a caller polling for RING can tell a dead port from a
// quiet one with errors.Is.
var ErrPortUnreadable = errors.New("modem: port unreadable")

// WaitForRing is the exported, lock-acquiring wrapper around
// waitForRingLocked. A caller watching an idle line calls it once per
// poll iteration to spot an incoming call, then invokes Answer with
// ringTimeout=0 since the RING has already been observed.
func (m *Modem) WaitForRing(timeout time.Duration) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.port == nil {
		return 0, errors.New("modem not open")
	}
	if m.inDataMode {
		return 0, errors.New("modem in data mode")
	}
	return m.waitForRingLocked(timeout)
}

// waitForRingLocked reads from the port until at least one RING
// token has arrived or timeout elapses. Returns the number of RINGs
// seen. Caller holds m.mu.
//
// We don't issue ATA inside this helper — Answer() does that after
// flushing any buffered RING-tail bytes — so this is purely a
// "wait for an incoming call" primitive that can also be used by a
// listener that wants to log ring counts before deciding to pick up.
func (m *Modem) waitForRingLocked(timeout time.Duration) (int, error) {
	return scanForRing(timeout, func(timeoutMs int, p []byte) (int, error) {
		_ = m.port.SetReadTimeout(timeoutMs)
		return m.port.Read(p)
	}, m.feedUnsolicitedLocked)
}

// scanForRing is the ring-watch loop with the port swapped for a read
// function, so its three exits can be exercised without a serial device.
//
// It is extracted rather than inlined because those three exits are the
// whole contract, and two of them are hard to reach on real hardware:
// the RING-seen early return happens on every call, the plain timeout
// happens on every quiet poll, and the ErrPortUnreadable escalation
// happens only when a modem is physically yanked. The same extraction
// was already made for the data-phase read path (readPolled), for the
// same reason.
//
// feed, when non-nil, receives every chunk read AS IT ARRIVES rather
// than at any exit. That ordering is the load-bearing part: a flush
// written at one or two of the exits would silently drop exactly the
// notification that arrived in the same read as the RING.
func scanForRing(timeout time.Duration, read func(timeoutMs int, p []byte) (int, error), feed func([]byte)) (int, error) {
	deadline := time.Now().Add(timeout)
	buf := make([]byte, 256)
	var seen []byte
	rings := 0

	// Liveness bookkeeping. A healthy idle port returns (0, nil) on a
	// read timeout — a "clean" read with no data (go-serial's select
	// fires with the handle not readable). A yanked / powered-off /
	// wedged port instead errors on every read (EBADF/EIO from select,
	// a 0-byte EOF read, or checkValid failing). We track whether ANY
	// read came back clean so the caller can tell "quiet line" from
	// "dead port" — both otherwise return the same plain timeout error,
	// which is why an idle modem that dies goes unnoticed today.
	attempts := 0
	sawClean := false
	var lastErr error

	for time.Now().Before(deadline) {
		remaining := time.Until(deadline)
		readTimeout := 2000
		if int(remaining.Milliseconds()) < readTimeout {
			readTimeout = int(remaining.Milliseconds())
		}
		if readTimeout < 100 {
			readTimeout = 100
		}

		n, err := read(readTimeout, buf)
		attempts++
		if n > 0 {
			if feed != nil {
				feed(buf[:n])
			}
			seen = append(seen, buf[:n]...)
			newCount := strings.Count(string(seen), ResponseRing)
			if newCount > rings {
				rings = newCount
				return rings, nil
			}
		}
		if err != nil {
			lastErr = err
			// Reading nothing isn't fatal here — keep waiting.
			time.Sleep(50 * time.Millisecond)
		} else {
			sawClean = true
		}
	}

	if rings > 0 {
		return rings, nil
	}
	// Every read in the window errored and not one came back clean: the
	// port is almost certainly gone. Surface it distinctly (with the
	// underlying read error's text) so whoever watches the line can
	// escalate to recovery instead of treating it as a merely-quiet line.
	if attempts > 0 && !sawClean && lastErr != nil {
		return 0, fmt.Errorf("%w: %v", ErrPortUnreadable, lastErr)
	}
	return 0, errors.New("timeout waiting for RING")
}
