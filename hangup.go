package modem

// Call teardown: the Hangup entry point and its three primitives — the
// PTY-mode close+reopen state reset, the DTR-drop method with its DCD-drop
// wait ladder, and the +++ATH escape-sequence method (also the DTR paths'
// fallback when DCD never drops).

import (
	"errors"
	"fmt"
	"time"
)

// Hangup terminates the current call.
// Uses either DTR drop or escape sequence method based on
// configuration. On a PTY-fronted modem (isPTY latched at Open
// time) DTR-drop is meaningless (no real control line), and the
// PTY → socat → tcpser bridge doesn't propagate close as
// POLLHUP because socat itself keeps the slave open. The only
// signal that works in-band is the +++ATH escape sequence — it
// makes tcpser switch to command mode and drop its TCP connection.
//
// Escape-then-close-and-reopen is the belt-and-suspenders fallback
// for PTY: send +++ATH first so tcpser tears down its TCP, then
// close+reopen our side to reset our own modem state (init AT
// commands etc.) cleanly.
func (m *Modem) Hangup() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.port == nil {
		return errors.New("modem not open")
	}

	// What the peer said with the CONNECT line was for this call only.
	m.keepEarlyData(nil)
	if !m.inDataMode {
		// Already in command mode, nothing to do
		return nil
	}

	if m.isPTY {
		// Escape sequence first to signal hangup to tcpser
		// (DTR-drop is a PTY no-op so we never use it here).
		// Best-effort: if the escape sequence times out we
		// still proceed to close+reopen, which at least restores
		// our own state.
		if err := m.hangupEscapeLocked(); err != nil {
			m.debugLog("PTY hangup: escape returned %v (proceeding to close+reopen)", err)
		}
		if err := m.hangupViaReopenLocked(); err != nil {
			// close+reopen failed — m.port is now nil; the next
			// Open will retry. inDataMode is
			// already false from the escape attempt (or we set
			// it here defensively).
			m.inDataMode = false
			return fmt.Errorf("PTY-mode hangup close+reopen: %w", err)
		}
		m.inDataMode = false
		return nil
	}

	var err error
	if m.config.HangupMethod == "escape" {
		err = m.hangupEscapeLocked()
	} else {
		err = m.hangupDTRLocked()
	}

	if err == nil {
		m.inDataMode = false
	}

	return err
}

// hangupViaReopenLocked is the PTY-mode in-process state reset.
// Closes the serial port and immediately reopens it via
// openLocked (re-runs init AT commands). Caller must hold m.mu.
//
// Why this is the right shape on PTY: after the escape sequence
// signals tcpser to drop its TCP connection, our own modem state
// (inDataMode, response buffer, last ATZ result) is still
// stale-feeling from the data-mode session. Close+reopen restores
// the in-process invariants (m.port, m.initialized,
// m.inDataMode=false, forcePort mirror) so the next Dial sees the
// same state as right after the very first Open.
func (m *Modem) hangupViaReopenLocked() error {
	if err := m.closePortLocked(); err != nil {
		// Best-effort: log and continue to reopen anyway. A close
		// error here means the underlying port.Close returned
		// something, but for our purposes the fd is gone and we
		// just need to bring up a fresh one.
		m.debugLog("PTY hangup: closePortLocked returned %v (continuing)", err)
	}
	// initialized must be cleared so openLocked's flow re-init's;
	// the existing openLocked sets it back to true on success.
	m.initialized = false
	return m.openLocked()
}

// hangupDTRLocked hangs up by dropping DTR (caller must hold mutex)
func (m *Modem) hangupDTRLocked() error {
	// Get timing config with defaults
	holdTime := m.config.DTRHoldTime
	if holdTime == 0 {
		holdTime = 500 * time.Millisecond
	}
	waitInterval := m.config.DTRWaitInterval
	if waitInterval == 0 {
		waitInterval = 150 * time.Millisecond
	}
	maxWaitTime := m.config.DTRMaxWaitTime
	if maxWaitTime == 0 {
		maxWaitTime = 1500 * time.Millisecond
	}
	stabilizeTime := m.config.DTRStabilizeTime
	if stabilizeTime == 0 {
		stabilizeTime = 200 * time.Millisecond
	}

	// Drop DTR. PTY-fronted modem rigs (rig-mode) don't honour
	// DTR — tolerate ENOTTY and continue. The DCD-drop loop below
	// will short-circuit via getStatusLocked's same PTY tolerance,
	// and the actual session teardown happens at the byte-stream
	// layer (closing the conn).
	if err := m.port.SetDTR(false); err != nil {
		if !isUnsupportedIoctl(err) {
			return fmt.Errorf("failed to drop DTR: %w", err)
		}
		m.debugLog("SetDTR unsupported (PTY mode: hangup proceeds via byte-stream close)")
	}

	// Hold DTR low for configured time to ensure modem recognizes the drop
	// (S25 register typically controls DTR recognition time, default ~50ms,
	// but we need extra time for the modem to actually disconnect)
	time.Sleep(holdTime)

	// Check if DCD dropped
	dcdDropped := false
	status, err := m.getStatusLocked()
	if err == nil && !status.DCD {
		dcdDropped = true
	}

	// If DCD still high, wait longer (up to maxWaitTime)
	if !dcdDropped {
		iterations := int(maxWaitTime / waitInterval)
		if iterations < 1 {
			iterations = 1
		}
		for i := 0; i < iterations; i++ {
			time.Sleep(waitInterval)
			status, err = m.getStatusLocked()
			if err == nil && !status.DCD {
				dcdDropped = true
				break
			}
		}
	}

	// Now raise DTR (after confirming disconnect or timeout)
	if err := m.port.SetDTR(true); err != nil {
		if !isUnsupportedIoctl(err) {
			return fmt.Errorf("failed to raise DTR: %w", err)
		}
		m.debugLog("SetDTR unsupported (PTY mode: skipping DTR raise)")
	}

	// Wait for modem to stabilize after DTR raised
	time.Sleep(stabilizeTime)

	// If DCD never dropped, try escape sequence as fallback
	if !dcdDropped {
		// Re-check DCD one more time after raising DTR
		status, err = m.getStatusLocked()
		if err == nil && status.DCD {
			if m.config.Debug {
				totalWait := holdTime + maxWaitTime
				fmt.Fprintf(m.config.DebugWriter, "[%s] [%s] MODEM  DTR hangup failed (DCD still high after %v), trying escape sequence\n", debugTimestamp(), m.debugPrefix(), totalWait)
			}
			// DTR method failed, try escape sequence as fallback
			return m.hangupEscapeLocked()
		}
	}

	// Flush buffers (modem may emit garbage during hangup)
	_ = m.port.ResetInputBuffer()
	_ = m.port.ResetOutputBuffer()

	return nil
}

// hangupEscapeLocked hangs up using escape sequence (caller must hold mutex)
func (m *Modem) hangupEscapeLocked() error {
	// Guard time before escape sequence
	time.Sleep(time.Duration(EscapeGuardTime) * time.Millisecond)

	// Send escape sequence. Bounded write (see writeLocked): teardown on a
	// modem that has stopped asserting CTS is exactly where an unbounded
	// Write wedges the modem mutex for good.
	if err := m.writeLocked([]byte(EscapeSequence)); err != nil {
		return fmt.Errorf("failed to send escape sequence: %w", err)
	}

	// Guard time after escape sequence
	time.Sleep(time.Duration(EscapeGuardTime) * time.Millisecond)

	// Wait for OK
	response, err := m.readResponseLocked(2 * time.Second)
	if err != nil {
		return fmt.Errorf("no response to escape sequence: %w", err)
	}
	if !IsSuccessResponse(response) {
		return fmt.Errorf("escape sequence returned: %s", response)
	}

	// Send hangup command (bounded write, same rationale as above)
	if err := m.writeLocked([]byte(ATH + "\r")); err != nil {
		return fmt.Errorf("failed to send ATH: %w", err)
	}

	// Wait for OK
	_, err = m.readResponseLocked(2 * time.Second)
	if err != nil {
		return fmt.Errorf("ATH failed: %w", err)
	}

	// Flush buffers
	_ = m.port.ResetInputBuffer()

	return nil
}
