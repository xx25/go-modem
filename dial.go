package modem

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"time"
)

// DialResult contains the outcome of a dial attempt
type DialResult struct {
	Success        bool          // True if CONNECT was received
	ConnectSpeed   int           // Line speed - min(TX,RX) if available, else first number
	ConnectSpeedTX int           // Explicit TX speed (0 if not reported)
	ConnectSpeedRX int           // Explicit RX speed (0 if not reported)
	ConnectString  string        // Raw CONNECT string from modem (e.g., "CONNECT 33600/ARQ/V34/LAPM")
	Protocol       string        // Protocol info (e.g., "V34/LAPM/V42BIS")
	Error          string        // Error message if failed (e.g., "BUSY", "NO CARRIER")
	RingCount      int           // Number of RINGs detected before answer
	DialTime       time.Duration // Time from dial to CONNECT/failure
	CarrierTime    time.Duration // Time from CONNECT to stable DCD
}

// DialNumber dials a phone number using config timeouts.
// Returns a non-nil DialResult even on error, containing timing and error info.
func (m *Modem) DialNumber(phone string) (*DialResult, error) {
	return m.Dial(phone, m.config.DialTimeout, m.config.CarrierTimeout)
}

// Dial dials a phone number and waits for connection.
// Returns a non-nil DialResult even on error, containing timing and error info.
//
// The dialTimeout is how long to wait for CONNECT/BUSY/NO CARRIER response.
// The carrierTimeout is how long to wait for DCD to stabilize after CONNECT.
func (m *Modem) Dial(phone string, dialTimeout, carrierTimeout time.Duration) (*DialResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	startTime := time.Now()
	result := &DialResult{} // Always non-nil per contract

	// Validate modem state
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
	// unplugged/off/wedged — fail fast instead of burning the dial
	// timeout. lineReadyLocked is the no-lock form (we already hold m.mu).
	if m.config.RequireDSR {
		if ready, known := m.lineReadyLocked(); known && !ready {
			result.Error = "DSR low"
			result.DialTime = time.Since(startTime)
			return result, errors.New("modem not ready: DSR low")
		}
	}

	// Sanitise the dial string. FormatDialString (not FormatPhoneNumber)
	// keeps the Hayes modifiers a localised international number carries
	// (e.g. the W in "8W10W495..."); it is idempotent, so a caller
	// having already cleaned the string is harmless.
	phone = FormatDialString(phone)
	if phone == "" {
		result.Error = "empty phone number"
		result.DialTime = time.Since(startTime)
		return result, errors.New("empty phone number after formatting")
	}

	// Flush buffers before dialing
	_ = m.port.ResetInputBuffer()

	// Build dial command
	dialCmd := m.config.DialPrefix + phone + "\r"

	// Send dial command through the bounded command-mode write: the
	// serial library blocks in Write indefinitely with no write
	// timeout set, and Dial holds m.mu for its whole timeout window — so a
	// modem that stops asserting CTS right here would wedge the line with
	// no way out (the outbound path has no ForceClose watchdog).
	if err := m.writeLocked([]byte(dialCmd)); err != nil {
		result.Error = "write error"
		result.DialTime = time.Since(startTime)
		return result, fmt.Errorf("failed to send dial command: %w", err)
	}

	// Wait for response
	response, early, err := m.readDialResponseLocked(dialTimeout)
	result.DialTime = time.Since(startTime)

	if err != nil {
		result.Error = "timeout"
		return result, fmt.Errorf("dial timeout: %w", err)
	}

	// Count rings in response
	result.RingCount = strings.Count(response, ResponseRing)

	// Check for CONNECT
	if IsConnectResponse(response) {
		// Extract the CONNECT line
		result.ConnectString = extractConnectLine(response)

		// Parse speed and protocol (including TX/RX for ZyXEL modems)
		info := ParseConnectInfo(result.ConnectString)
		result.ConnectSpeed = info.Speed
		result.ConnectSpeedTX = info.SpeedTX
		result.ConnectSpeedRX = info.SpeedRX
		result.Protocol = info.Protocol

		// Wait for DCD to stabilize
		connectTime := time.Now()
		if err := m.waitForDCDLocked(carrierTimeout); err != nil {
			result.Error = "no carrier detect"
			// Note: we got CONNECT but DCD didn't come up
			return result, fmt.Errorf("carrier detect timeout: %w", err)
		}
		result.CarrierTime = time.Since(connectTime)

		// Mark modem as in data mode
		m.enterDataModeLocked()
		m.keepEarlyData(early)
		result.Success = true
		return result, nil
	}

	// Check for failure responses
	if failed, reason := IsFailureResponse(response); failed {
		result.Error = reason
		return result, nil // Not a Go error, just unsuccessful dial
	}

	// Unknown response
	result.Error = "unknown response: " + strings.TrimSpace(response)
	return result, nil
}

const (
	// connectLineWait bounds the wait for the rest of a CONNECT line whose
	// first bytes have arrived. The line takes 20 ms at 19200 bit/s.
	connectLineWait = 500 * time.Millisecond
	// connectLFWait is how long a line feed may trail the carriage return.
	connectLFWait = 50 * time.Millisecond
	// A port read returns only when its buffer is full or its time is up, not
	// with the first byte: these bound how late an answer is noticed.
	dialReadSlice    = 100 * time.Millisecond
	connectReadSlice = 20 * time.Millisecond
)

// splitConnect divides a dial response at the end of its CONNECT line.
// Everything behind it came from the peer, not the modem. ended is false while
// the line is incomplete; lf is true when the line ended in a bare carriage
// return at the very end, whose line feed may still be on its way.
func splitConnect(response []byte) (line, rest []byte, ended, lf bool) {
	at := connectLineAt(string(response))
	if at < 0 {
		return response, nil, false, false
	}
	end := bytes.IndexAny(response[at:], "\r\n")
	if end < 0 {
		return response, nil, false, false
	}
	end += at + 1
	if response[end-1] == '\r' {
		if end == len(response) {
			return response, nil, true, true
		}
		if response[end] == '\n' {
			end++
		}
	}
	return response[:end], response[end:], true, false
}

// finishConnectLocked reads on to the end of a CONNECT line and returns it
// with the peer data that came along. A modem that hands both over at once,
// as one without error correction does when the far mailer greets right away,
// would otherwise lose that greeting. ok is false when the line turns out to
// be another word after all; response then holds all that was read.
func (m *Modem) finishConnectLocked(response []byte) (line string, early, read []byte, ok bool) {
	buf := make([]byte, 256)
	deadline := time.Now().Add(connectLineWait)
	waitingLF := false

	_ = m.port.SetReadTimeout(int(connectReadSlice / time.Millisecond))
	for {
		head, rest, ended, lf := splitConnect(response)
		if ended && !lf {
			if len(rest) > 0 {
				m.debugLog("peer data with CONNECT: %q", rest)
			}
			return string(head), append([]byte(nil), rest...), response, true
		}
		if connectLineAt(string(response)) < 0 {
			return "", nil, response, false
		}
		if lf && !waitingLF {
			waitingLF = true
			if until := time.Now().Add(connectLFWait); until.Before(deadline) {
				deadline = until
			}
		}
		if !time.Now().Before(deadline) {
			return string(response), nil, response, true
		}
		n, err := m.port.Read(buf)
		if n > 0 {
			response = append(response, buf[:n]...)
		} else if err != nil {
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// keepEarlyData holds peer data read together with the CONNECT line until the
// data phase asks for it; nil forgets what a previous call left.
func (m *Modem) keepEarlyData(data []byte) {
	m.earlyMu.Lock()
	m.early = data
	m.earlyMu.Unlock()
}

// takeEarlyData moves held data into b and reports how much.
func (m *Modem) takeEarlyData(b []byte) int {
	m.earlyMu.Lock()
	defer m.earlyMu.Unlock()
	n := copy(b, m.early)
	m.early = m.early[n:]
	if len(m.early) == 0 {
		m.early = nil
	}
	return n
}

// readDialResponseLocked reads dial response, handling RING counts. For a
// CONNECT it returns the response up to the end of that line, and apart from
// it any peer data read along.
func (m *Modem) readDialResponseLocked(timeout time.Duration) (string, []byte, error) {
	deadline := time.Now().Add(timeout)
	var response []byte
	buf := make([]byte, 256)

	for time.Now().Before(deadline) {
		// Set read timeout - use shorter intervals to be responsive
		remaining := time.Until(deadline)
		if remaining < 100*time.Millisecond {
			remaining = 100 * time.Millisecond
		}
		readTimeout := int(dialReadSlice / time.Millisecond)
		if int(remaining.Milliseconds()) < readTimeout {
			readTimeout = int(remaining.Milliseconds())
		}
		_ = m.port.SetReadTimeout(readTimeout)

		// Read raw bytes
		n, err := m.port.Read(buf)
		if n > 0 {
			response = append(response, buf[:n]...)
			resp := string(response)

			// Check for terminal responses
			if IsConnectResponse(resp) {
				line, early, read, ok := m.finishConnectLocked(response)
				if ok {
					return line, early, nil
				}
				response, resp = read, string(read)
			}
			if failed, _ := IsFailureResponse(resp); failed {
				return resp, nil, nil
			}
			// RING means still ringing - continue waiting
		}

		if err != nil {
			// Check accumulated response
			if len(response) > 0 {
				resp := string(response)
				if IsConnectResponse(resp) {
					line, early, read, ok := m.finishConnectLocked(response)
					if ok {
						return line, early, nil
					}
					response, resp = read, string(read)
				}
				if failed, _ := IsFailureResponse(resp); failed {
					return resp, nil, nil
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	if len(response) > 0 {
		return string(response), nil, nil
	}
	return "", nil, errors.New("timeout waiting for dial response")
}

// extractConnectLine extracts the CONNECT line from modem response
func extractConnectLine(response string) string {
	at := connectLineAt(response)
	if at < 0 {
		return ""
	}
	line := response[at:]
	if end := strings.IndexAny(line, "\r\n"); end >= 0 {
		line = line[:end]
	}
	return strings.TrimSpace(line)
}

// waitForDCDLocked waits for DCD (Data Carrier Detect) to go high.
// Returns immediately when modem-status ioctls are unsupported
// (PTY-fronted rig mode) — there's no real DCD signal to read,
// the CONNECT string returned by readDialResponseLocked is the
// only signal we get that the call established. A real modem on
// real hardware returns a usable status here; both paths converge
// on "Dial returns success" once CONNECT was seen.
func (m *Modem) waitForDCDLocked(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		status, err := m.port.GetModemStatusBits()
		if err != nil {
			if isUnsupportedIoctl(err) {
				m.debugLog("DCD wait skipped (PTY mode: trusting CONNECT string)")
				return nil
			}
			return fmt.Errorf("failed to read modem status: %w", err)
		}

		if status.DCD {
			return nil // Carrier detected
		}

		time.Sleep(50 * time.Millisecond)
	}

	return errors.New("DCD timeout")
}

// DialWithRetry dials with automatic retry on busy/no answer
func (m *Modem) DialWithRetry(phone string, dialTimeout, carrierTimeout time.Duration, maxRetries int, retryDelay time.Duration) (*DialResult, error) {
	var lastResult *DialResult
	var lastErr error

	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			time.Sleep(retryDelay)
		}

		result, err := m.Dial(phone, dialTimeout, carrierTimeout)
		lastResult = result
		lastErr = err

		if err != nil {
			// Go-level error (I/O, timeout, etc.) - might want to retry
			continue
		}

		if result.Success {
			return result, nil
		}

		// Check if error is retryable
		switch result.Error {
		case ResponseBusy, ResponseNoAnswer:
			// Retryable
			continue
		case ResponseNoCarrier, ResponseNoDialtone, ResponseError:
			// Not retryable
			return result, nil
		default:
			continue
		}
	}

	return lastResult, lastErr
}
