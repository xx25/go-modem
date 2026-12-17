package modem

import (
	"errors"
	"net"
	"sync/atomic"
	"time"

	"github.com/xx25/go-serial/v2"
)

const (
	// writeAttemptTimeoutMs bounds a single port.Write so the wrapper
	// regains control roughly this often to re-check carrier loss and the
	// write deadline. Matches the Read poll cadence.
	writeAttemptTimeoutMs = 50
	// writeChunkSize caps the bytes offered to one port.Write attempt.
	// With the breakable-write fork each attempt is non-blocking, so this
	// only bounds how much a single attempt processes before the loop
	// re-checks carrier; it is not a flow-control limit.
	writeChunkSize = 4096
	// writeCTSPollInterval is the sleep between attempts when CTS is known
	// low (the modem is holding off our transmit).
	writeCTSPollInterval = 50 * time.Millisecond
)

// ErrCarrierLost is returned by ModemConn Read/Write once the modem has
// dropped carrier (DCD deasserted) during the data phase. It is a
// permanent, non-retryable condition: the remote call is gone. Failing
// fast with it stops a protocol state machine (e.g. a ZMODEM receiver)
// from mistaking the modem's command-mode local echo for peer frames and
// spinning on it until its own retry budget is exhausted.
var ErrCarrierLost = errors.New("modem: carrier lost (DCD dropped)")

// ModemConn wraps a modem's serial port as net.Conn for protocol compatibility.
//
// LIFECYCLE CONTRACT:
//   - ModemConn is a thin wrapper that does NOT own the connection
//   - Close() is a NO-OP - it does not hang up or close the serial port
//   - Caller MUST call Modem.Hangup() separately after using ModemConn
//   - This allows the caller to handle hangup errors and perform recovery if needed
type ModemConn struct {
	modem *Modem

	// readDeadline/writeDeadline are atomic because deadlines arrive
	// from OTHER goroutines while a Read is parked: a transfer driver
	// tearing down unblocks its reader goroutine by
	// setting an already-expired read deadline from the session
	// goroutine, and Read's poll loop must observe that store on its
	// next tick. A plain time.Time field would be a torn-read data
	// race (multi-word struct) and, worse, an unsequenced one — the
	// unblock poke could simply never become visible to the loop.
	readDeadline  atomic.Pointer[time.Time]
	writeDeadline atomic.Pointer[time.Time]

	// lostCarrier latches once a low DCD has been observed during the
	// data phase: after that, every Read/Write short-circuits to
	// ErrCarrierLost without touching the port. Carrier loss is permanent
	// for a call, so re-querying the line is pointless once we've seen it
	// drop.
	lostCarrier atomic.Bool

	// aborted latches when the session is ended locally (Abort): from
	// then on Read and Write fail without touching the port, exactly as
	// after a carrier loss. The call is still up — the hang-up comes
	// from the session's normal close, once the driver has returned.
	aborted atomic.Bool
}

// ErrAborted is returned by ModemConn Read/Write after Abort.
var ErrAborted = errors.New("modem: session aborted locally")

// Abort ends the data phase from our side without touching the line:
// every Read and Write, including one polling right now, fails from here
// on, so the protocol driver unwinds and returns. It deliberately does
// NOT hang up. A hang-up from inside a transfer puts the modem back in
// command mode — where it echoes whatever the driver still writes, and
// where the carrier-loss guard that would stop that is switched off —
// and releasing the line then hands it to the next call with the old
// driver still attached. The owner hangs up and releases afterwards, on
// the path it always uses. Safe from any goroutine; idempotent.
func (c *ModemConn) Abort() { c.aborted.Store(true) }

// nameAbort reports an I/O that the latch ended in mid-poll as what it
// was. The polling loops only know "carrier lost"; a session record
// saying the carrier dropped, when we ended the call ourselves over a
// fault of our own, sends whoever reads it looking at the line.
func (c *ModemConn) nameAbort(err *error) {
	if *err != nil && errors.Is(*err, ErrCarrierLost) && c.aborted.Load() && !c.lostCarrier.Load() {
		*err = ErrAborted
	}
}

// carrierLost reports whether the modem has lost carrier (DCD deasserted)
// during the data phase. The result is sticky: once a low DCD is observed
// the connection is treated as permanently gone for the rest of this
// conn's life, so Read/Write fail fast and fatally instead of feeding the
// modem's command-mode local echo back into the protocol state machine.
//
// Returns false whenever DCD cannot be read: PTY/tcpser rig fds have no
// real carrier line (GetModemStatusBits returns an unsupported-ioctl
// error) and a transient ioctl failure is likewise inconclusive. We abort
// only on a POSITIVE reading of DCD=low, never on an inability to tell —
// so the test rigs and a momentarily-busy modem are unaffected.
func (c *ModemConn) carrierLost() bool {
	if c.lostCarrier.Load() || c.aborted.Load() {
		return true
	}
	if c.modem.dcdDropped() {
		c.lostCarrier.Store(true)
		return true
	}
	return false
}

// Ensure ModemConn implements net.Conn
var _ net.Conn = (*ModemConn)(nil)

// GetConn returns a net.Conn-compatible wrapper for the modem's serial port.
// The modem must be in data mode (after successful Dial).
//
// IMPORTANT: The returned conn.Close() is a NO-OP.
// Caller must call Modem.Hangup() separately to terminate the call.
func (m *Modem) GetConn() *ModemConn {
	return &ModemConn{
		modem: m,
	}
}

// pollTimeoutMs is the Read poll tick: short enough to return data
// promptly and to notice a concurrently-set deadline or a dropped
// carrier, long enough that a quiet line parks in the port's select
// instead of spinning. Same cadence as readResponseLocked() in modem.go.
const pollTimeoutMs = 50 // milliseconds

// Read reads data from the modem serial port.
//
// It NEVER returns (0, nil) for a non-empty b — the io.Reader contract.
// With a read deadline set it polls in pollTimeoutMs ticks until data,
// error, carrier loss, or the deadline; with no deadline it blocks the
// same way indefinitely (net.Conn semantics). The distinction matters:
// bufio-based consumers (go-hydra, go-zmodem) turn 100 consecutive
// (0, nil) reads into io.ErrNoProgress, and every quiet gap of more than
// a few seconds would then kill the session.
func (c *ModemConn) Read(b []byte) (n int, err error) {
	defer c.nameAbort(&err)
	// Carrier-loss guard: if the modem has dropped DCD the remote call is
	// gone. Without this the serial fd stays open and the modem, now back
	// in command mode, locally echoes whatever we write — which a ZMODEM
	// receiver misreads as peer frames and loops on until its retry budget
	// is spent (~90s of dead air plus a misleading "max retries waiting
	// for ZFILE"). Checked here at entry so the very next protocol read
	// after a hangup fails immediately, before consuming any echo. Inert
	// on PTY/tcpser rigs (carrierLost can't read DCD there → reports false).
	if c.aborted.Load() {
		return 0, ErrAborted
	}
	if c.carrierLost() {
		return 0, ErrCarrierLost
	}
	// Capture the port once, like Write: a concurrent Close nils
	// c.modem.port, but the captured *serial.Port stays valid and its
	// Read returns PortClosed (mapped to net.ErrClosed below) rather
	// than a nil deref on a later loop iteration.
	port := c.modem.port
	if port == nil {
		return 0, net.ErrClosed
	}
	// The peer's first words may have arrived with the CONNECT line. A read
	// whose deadline has passed, or on a port closed under it, fails below.
	if deadline := c.loadReadDeadline(); len(b) > 0 && c.modem.forcePort.Load() != nil &&
		(deadline.IsZero() || time.Now().Before(deadline)) {
		if n = c.modem.takeEarlyData(b); n > 0 {
			if c.modem.config.WireTrace {
				c.modem.debugLogRX(b[:n])
			}
			return n, nil
		}
	}
	// Data-phase wire trace: capture every byte that arrives from the peer.
	// Gated on WireTrace (NOT Debug) because this fires on every read in the
	// bulk-transfer hot path. debugLogRX is a bounded, allocation-free,
	// non-blocking enqueue into the decoupled tracer's ring (drop-on-full) —
	// the %q formatting and the actual log write happen on the tracer's own
	// drain goroutine, off this read goroutine. That decoupling is what makes
	// the trace safe to leave on during a live transfer: historically the
	// inline format+write throttled the read loop, overran the FTDI RX
	// buffer, and dropped bytes (spurious CRC re-gets). A named-return defer
	// covers all the early returns inside readPolled.
	if c.modem.config.WireTrace {
		defer func() {
			if n > 0 {
				c.modem.debugLogRX(b[:n])
			}
		}()
	}

	return readPolled(b, c.loadReadDeadline,
		func(timeoutMs int, p []byte) (int, error) {
			_ = port.SetReadTimeout(timeoutMs)
			return port.Read(p)
		},
		c.carrierLost)
}

// readPolled drives ModemConn.Read's poll loop: bounded, breakable
// attempts that re-check the (concurrently settable) deadline and
// carrier loss between ticks. It is the data-phase read counterpart to
// writeChunked, and is kept pure (no *Modem references) so the control
// flow is unit-testable with fakes.
//
// Contract (the load-bearing part): NEVER returns (0, nil). A quiet
// tick loops instead of surfacing, so with no deadline the caller
// blocks like a net.Conn would.
//
// Error classification:
//   - carrierLost() true  → fatal ErrCarrierLost (the remote call is gone);
//   - serial.PortClosed   → fatal net.ErrClosed (parity with writeChunked;
//     callers test for the canonical sentinel);
//   - deadline exceeded   → timeout error (only when a deadline is set —
//     including one set concurrently mid-read, which is how a driver
//     unblocks its reader on teardown);
//   - any other error     → fatal, returned verbatim.
func readPolled(b []byte,
	loadDeadline func() time.Time,
	attempt func(timeoutMs int, p []byte) (int, error),
	carrierLost func() bool) (int, error) {

	if len(b) == 0 {
		// io.Reader explicitly permits (0, nil) for an empty buffer,
		// and go-serial's Port.Read returns (0, nil) INSTANTLY for
		// size 0 — without this short-circuit the loop below would
		// busy-spin at full CPU instead of pacing on the port timeout.
		return 0, nil
	}

	for {
		// Re-load every tick: the deadline can be (re)set from another
		// goroutine while we are parked in attempt().
		deadline := loadDeadline()
		timeout := pollTimeoutMs
		if !deadline.IsZero() {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return 0, &net.OpError{Op: "read", Net: "serial", Err: timeoutError{}}
			}
			// Use the shorter of poll timeout or remaining time
			if remainMs := int(remaining.Milliseconds()); remainMs < timeout {
				timeout = remainMs
				if timeout < 10 {
					timeout = 10 // minimum 10ms
				}
			}
		}

		n, err := attempt(timeout, b)
		if n > 0 || err != nil {
			var pe *serial.PortError
			if errors.As(err, &pe) && pe.Code() == serial.PortClosed {
				return n, net.ErrClosed
			}
			return n, err
		}
		// No data this tick. A silent line is the carrier-loss signature
		// once the modem's command-mode echo has been drained, and a long
		// single read (e.g. the ~35s first-header wait) would otherwise
		// burn its whole deadline before noticing. Re-check DCD before
		// polling again; a dropped carrier means the peer is gone, not
		// merely quiet.
		if carrierLost() {
			return 0, ErrCarrierLost
		}
		// No data yet: poll again. NEVER return (0, nil).
	}
}

// Write writes data to the modem serial port
func (c *ModemConn) Write(b []byte) (n int, err error) {
	defer c.nameAbort(&err)
	// Carrier-loss guard (see Read). Guarding Write is what makes the
	// abort fatal rather than merely fast: a ZMODEM receiver answers a
	// failed read by re-sending ZRINIT, and that send returning
	// ErrCarrierLost aborts the exchange after a single cycle instead of
	// re-prompting a dead line up to MaxRetries times.
	if c.aborted.Load() {
		return 0, ErrAborted
	}
	if c.carrierLost() {
		return 0, ErrCarrierLost
	}
	if c.modem.port == nil {
		return 0, net.ErrClosed
	}

	// Data-phase wire trace + flow-control snapshot. With hardware
	// flow control the kernel write BLOCKS while the modem deasserts
	// CTS, so capturing the RS232 lines (CTS in particular) right
	// before the write — and the byte payload — pins down a stalled
	// transmit: a "conn TX (pre) … CTS=0" line with no following data
	// progress means the host is parked waiting for CTS the modem
	// never raised.
	if c.modem.config.Debug {
		c.modem.debugLogStatus("conn TX (pre)")
	}
	c.modem.debugLogTX(b) // self-gates on WireTrace (the verbose byte spew)

	// Capture the port once. A concurrent Close() can nil c.modem.port,
	// but the captured *serial.Port stays valid and its Write returns
	// PortClosed (→ net.ErrClosed) rather than panicking — so the loop
	// below always terminates on a close instead of dereferencing nil.
	port := c.modem.port

	// writeChunked drives the actual transmit: bounded, breakable attempts
	// that re-check carrier loss (a dead call) and the write deadline
	// between each, so a stalled transmit on a wedged line aborts instead
	// of hanging. See the helper for the error classification.
	return writeChunked(b, c.loadWriteDeadline(),
		func(p []byte) (int, error) {
			_ = port.SetWriteTimeout(writeAttemptTimeoutMs)
			return port.Write(p)
		},
		c.modem.ctsLow,
		c.carrierLost)
}

// writeChunked writes b through attempt in bounded pieces, regaining
// control between attempts so a stalled transmit aborts on a dead call
// (carrier loss) or an explicit deadline rather than hanging. It is the
// data-phase counterpart to ModemConn.Read's poll loop, and is kept pure
// (no *Modem references) so the control flow is unit-testable with fakes.
//
// With the breakable-write fork (non-blocking fd + select-before-write)
// each attempt is itself bounded by SetWriteTimeout and breakable by
// Close; this wrapper layers the carrier / deadline / CTS policy on top.
//
// Error classification (the load-bearing part):
//   - carrierLost() true  → fatal ErrCarrierLost (the remote call is gone);
//   - serial.PortClosed   → fatal net.ErrClosed (Close/ForceClose/closed fd);
//   - serial.WriteFailed  → poll tick: a no-progress / timed-out attempt
//     under backpressure, NOT a failure — loop and re-check carrier+deadline;
//   - deadline exceeded   → fatal timeout (only when the caller set one);
//   - any other error     → fatal, returned verbatim.
//
// With no deadline a healthy-but-slow link keeps looping and makes progress
// whenever CTS returns; a dead call is caught by carrier loss; shutdown is
// caught by Close → PortClosed. There is deliberately no fixed write timer
// (ordinary CTS backpressure must not read as a session failure).
func writeChunked(b []byte, deadline time.Time,
	attempt func(p []byte) (int, error),
	ctsLow func() (low, known bool),
	carrierLost func() bool) (int, error) {

	total := 0
	for total < len(b) {
		if carrierLost() {
			return total, ErrCarrierLost
		}
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			return total, &net.OpError{Op: "write", Net: "serial", Err: timeoutError{}}
		}
		// CTS gate: when the modem is positively holding off our transmit,
		// don't spend an attempt on it — sleep a tick and re-evaluate.
		// Inert when CTS is unreadable (PTY/unsupported → known=false).
		if low, known := ctsLow(); known && low {
			time.Sleep(writeCTSPollInterval)
			continue
		}

		end := total + writeChunkSize
		if end > len(b) {
			end = len(b)
		}
		n, err := attempt(b[total:end])
		total += n
		if err == nil {
			continue
		}

		var pe *serial.PortError
		if errors.As(err, &pe) {
			switch pe.Code() {
			case serial.WriteFailed:
				// No-progress / timed-out attempt (CTS low, buffer full):
				// a poll tick, not fatal. Loop to re-check carrier+deadline.
				continue
			case serial.PortClosed:
				return total, net.ErrClosed
			}
		}
		if errors.Is(err, net.ErrClosed) {
			return total, net.ErrClosed
		}
		return total, err
	}
	return total, nil
}

// Close is a NO-OP by design.
// Caller must call Modem.Hangup() to terminate the call.
// This design allows the caller to handle hangup errors and perform recovery.
func (c *ModemConn) Close() error {
	// NO-OP by design - see contract in type documentation
	return nil
}

// LocalAddr returns a placeholder address for the local side
func (c *ModemConn) LocalAddr() net.Addr {
	return &modemAddr{device: c.modem.config.Device}
}

// RemoteAddr returns a placeholder address for the remote side
func (c *ModemConn) RemoteAddr() net.Addr {
	return &modemAddr{device: "remote"}
}

// SetDeadline sets both read and write deadlines
func (c *ModemConn) SetDeadline(t time.Time) error {
	c.readDeadline.Store(&t)
	c.writeDeadline.Store(&t)
	return nil
}

// SetReadDeadline sets the read deadline. Safe from any goroutine:
// storing an already-expired deadline unblocks a Read parked by another
// goroutine, which is how a transfer driver tears down.
func (c *ModemConn) SetReadDeadline(t time.Time) error {
	c.readDeadline.Store(&t)
	return nil
}

// SetWriteDeadline sets the write deadline
func (c *ModemConn) SetWriteDeadline(t time.Time) error {
	c.writeDeadline.Store(&t)
	return nil
}

// loadReadDeadline returns the current read deadline (zero when unset).
func (c *ModemConn) loadReadDeadline() time.Time {
	if p := c.readDeadline.Load(); p != nil {
		return *p
	}
	return time.Time{}
}

// loadWriteDeadline returns the current write deadline (zero when unset).
func (c *ModemConn) loadWriteDeadline() time.Time {
	if p := c.writeDeadline.Load(); p != nil {
		return *p
	}
	return time.Time{}
}

// modemAddr implements net.Addr for modem connections
type modemAddr struct {
	device string
}

func (a *modemAddr) Network() string {
	return "serial"
}

func (a *modemAddr) String() string {
	return a.device
}

// timeoutError implements the net.Error interface for timeout errors
type timeoutError struct{}

func (e timeoutError) Error() string   { return "i/o timeout" }
func (e timeoutError) Timeout() bool   { return true }
func (e timeoutError) Temporary() bool { return true }
