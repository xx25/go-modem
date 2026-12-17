package modem

// Modem state inspection: RS232 control-line status reads (DCD/DSR/CTS/RI
// and their conservative unknown-tolerant helpers), the readiness/data-mode
// predicates, modem identification, and the raw port / buffer-flush
// accessors.

import (
	"errors"
	"fmt"
)

// GetStatus returns current modem control line status
func (m *Modem) GetStatus() (*ModemStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.getStatusLocked()
}

// getStatusLocked returns modem status (caller must hold mutex)
func (m *Modem) getStatusLocked() (*ModemStatus, error) {
	if m.port == nil {
		return nil, errors.New("modem not open")
	}

	bits, err := m.port.GetModemStatusBits()
	if err != nil {
		return nil, fmt.Errorf("failed to get modem status: %w", err)
	}

	return &ModemStatus{
		DCD: bits.DCD,
		DSR: bits.DSR,
		CTS: bits.CTS,
		RI:  bits.RI,
	}, nil
}

// dcdDropped reports whether the modem's Data Carrier Detect line is
// currently LOW while we believe a call is up (data mode) — i.e. the
// remote hung up mid-session. It returns false ("cannot determine,
// assume still connected") when the port is closed, when the status
// ioctl is unsupported (PTY-fronted rig fds have no real carrier line,
// see waitForDCDLocked / isUnsupportedIoctl), or on any transient ioctl
// error, so callers never infer a hangup from an unreadable line. This
// is the data-phase counterpart to waitForDCDLocked's "carrier coming
// up" wait; ModemConn.Read/Write poll it to abort a dead call instead of
// reading the modem's command-mode local echo.
func (m *Modem) dcdDropped() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.port == nil || !m.inDataMode {
		return false
	}
	bits, err := m.port.GetModemStatusBits()
	if err != nil {
		return false
	}
	return !bits.DCD
}

// ctsLow reports whether CTS is deasserted — the modem holding off our
// transmit under hardware flow control. The second return is false
// whenever CTS cannot be read (port closed, or a PTY/tcpser fd whose
// status ioctl is unsupported), so callers stay conservative and just
// attempt the write rather than gating on an unreadable line. Takes m.mu
// for the brief ioctl, mirroring dcdDropped; the data-phase write loop
// polls it between attempts to avoid burning a write attempt on a line
// that is already blocked.
func (m *Modem) ctsLow() (low, known bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.port == nil {
		return false, false
	}
	bits, err := m.port.GetModemStatusBits()
	if err != nil {
		return false, false
	}
	return !bits.CTS, true
}

// lineReadyLocked reports whether the modem's DSR line is asserted (the
// modem powered and ready). known is false whenever DSR cannot be read —
// the port is closed, or a PTY/tcpser fd whose status ioctl is
// unsupported, or a transient ioctl error — so callers stay conservative
// and proceed rather than refusing on an unreadable line. Caller holds
// m.mu; Dial/Answer call this form directly because they already hold it.
func (m *Modem) lineReadyLocked() (ready, known bool) {
	if m.port == nil {
		return false, false
	}
	bits, err := m.port.GetModemStatusBits()
	if err != nil {
		return false, false
	}
	return bits.DSR, true
}

// LineReady is the lock-acquiring wrapper around lineReadyLocked, for the
// /system page and diagnostics. Dial/Answer must NOT call this — they
// already hold m.mu and the mutex is non-reentrant; they use
// lineReadyLocked instead.
func (m *Modem) LineReady() (ready, known bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lineReadyLocked()
}

// IsReady returns true if modem is initialized and in command mode
func (m *Modem) IsReady() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.port != nil && m.initialized && !m.inDataMode
}

// InDataMode returns true if modem is in data mode (after CONNECT)
func (m *Modem) InDataMode() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.inDataMode
}

// GetInfo returns modem identification info
func (m *Modem) GetInfo() (*ModemInfo, error) {
	response, err := m.SendAT(ATI, m.config.ATCommandTimeout)
	if err != nil {
		return nil, err
	}
	return ParseModemInfo(response), nil
}

// FlushBuffers flushes serial port input and output buffers
func (m *Modem) FlushBuffers() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.port == nil {
		return errors.New("modem not open")
	}

	m.keepEarlyData(nil)
	if err := m.port.ResetInputBuffer(); err != nil {
		return fmt.Errorf("failed to flush input buffer: %w", err)
	}
	if err := m.port.ResetOutputBuffer(); err != nil {
		return fmt.Errorf("failed to flush output buffer: %w", err)
	}

	return nil
}
