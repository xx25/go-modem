package modem

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xx25/go-serial/v2"
)

// FlowControl selects the host-side (DTE) serial flow-control discipline
// applied when the port is opened. It is a string enum rather than a bool
// so the zero value can mean "unset → use the default" while still letting
// an operator pin an explicit choice — a plain bool would conflate "the
// field was never populated" with "the operator chose no flow control",
// which matters because Config literals are built field-by-field and a
// dropped field must fall back to hardware, not silently disable it.
type FlowControl string

const (
	// FlowDefault is the zero value: New() resolves it to FlowHardware.
	// Real modems are the overwhelmingly common case, and hardware flow
	// control is mandatory for reliable bulk transfer when the DTE rate
	// (locked at the host baud) exceeds the negotiated DCE rate.
	FlowDefault FlowControl = ""
	// FlowHardware enables RTS/CTS flow control on the serial port.
	FlowHardware FlowControl = "hardware"
	// FlowNone disables flow control entirely. Used for PTY/tcpser rigs
	// where there are no real RTS/CTS lines to honour.
	FlowNone FlowControl = "none"
)

// Config contains modem configuration
type Config struct {
	Device           string       // Serial port device (e.g., /dev/ttyUSB0, /dev/ttyACM0)
	BaudRate         int          // Serial port baud rate (e.g., 115200)
	InitCommands     []string     // Ordered operator init sequence, one AT command per step; empty → DefaultInitSequence(FlowControl)
	DialPrefix       string       // Dial command prefix (e.g., "ATDT" or "ATD")
	HangupMethod     string       // "dtr" (drop DTR) or "escape" (+++ ATH)
	FlowControl      FlowControl  // Host-side serial flow control ("" → hardware; see FlowControl)
	LineStatsCommand string       // AT command for a one-shot line-stats read (GetLineStats; default AT&V1)
	Debug            bool         // Enable debug logging of modem events (AT dialogs, CONNECT, RS232 control lines, session lifecycle)
	WireTrace        bool         // Additionally hex-dump every host<->modem data byte (RX/TX). VERY verbose; routed off the read/write goroutine via a drop-on-full ring (see wiretrace.go), so it is safe to leave on during a live transfer
	DebugWriter      io.Writer    // Output writer for Debug events (default: os.Stderr)
	WireTraceWriter  io.Writer    // Dedicated, bounded sink for the WireTrace byte dump; falls back to DebugWriter when nil. Kept separate so the verbose trace self-rotates without contending on the main log's mutex
	Logger           *slog.Logger // Structured warnings (default: slog.Default)
	Name             string       // Optional name for identifying modem in debug logs

	// Unsolicited receives complete unsolicited result-code lines that
	// arrive while WaitForRing, or Answer waiting for its RING, is
	// polling an idle line — the only moments anything can observe one. See unsolicited.go for the
	// three rules a sink must obey; the short version is that it runs
	// inside the call-answering path and must return immediately.
	//
	// It is DECORATION, like Logger and the trace sinks: it does not
	// describe the line, and a caller that compares configurations to
	// decide whether a port must be reopened should ignore it. That has
	// a consequence worth stating: a sink cannot be switched on and off
	// at runtime by changing this field, because New takes a copy of
	// the Config. Install it unconditionally (a nil-channel-shaped
	// consumer costs nothing) and gate the CONSUMER on a live setting
	// instead, or the switch is a switch that does nothing.
	Unsolicited UnsolicitedSink

	// StatsCommands is the operator's post-call statistics sequence: one AT
	// command per element, run after the call is torn down and the modem is
	// back in command mode. The raw response text is captured verbatim (see
	// stats.go) — nothing is parsed. EMPTY (the default) disables capture
	// for this line, which is the right default because the command is
	// entirely vendor-specific: AT&V1 on a Multi-Tech, ATI6/ATI11 on a USR
	// Courier, AT*ST0 on a Motorola Codex. Sending another vendor's command
	// just yields ERROR.
	StatsCommands []string
	// StatsPageKey is written to advance a paged dump. Empty → a space.
	StatsPageKey string
	// StatsQuitKey aborts a paged dump that we are giving up on. Empty →
	// "Q". This is NOT cosmetic: a modem left sitting at its pager prompt
	// consumes the next AT command as the keypress (measured on a Motorola
	// Codex 3266 — a plain AT returned the next stats page instead of OK),
	// so an abandoned capture would break the line's next call.
	StatsQuitKey string
	// StatsPageIdle is how long a silent modem may sit mid-dump before we
	// assume it is waiting for a keypress it never prompted for. 0 → 1.2s.
	StatsPageIdle time.Duration
	// StatsTimeout bounds ONE stats command. 0 → 20s.
	StatsTimeout time.Duration
	// StatsBudget bounds the WHOLE post-call capture — every command plus
	// every recovery probe. The per-command timeout does not bound the
	// aggregate, and the line is held for the duration, so a line
	// configured with a dozen commands that all time out would otherwise be
	// out of service for minutes. 0 → 45s.
	StatsBudget time.Duration
	// StatsMaxPages / StatsMaxBytes cap a runaway dump. 0 → 30 / 32 KiB.
	StatsMaxPages int
	StatsMaxBytes int

	// StatsBoundsFunc, when non-nil, supplies the four bounds above LIVE
	// at each capture, overriding any non-zero value set on them.
	//
	// It is DECORATION, like Logger and the sinks, and that is the whole
	// point. New takes a copy of the Config, so a
	// bound copied into the fields above would never
	// reach a line that is already open — the operator would save a new
	// value, no port would be reopened, and the setting would silently do
	// nothing on exactly the busy lines they were trying to fix. Passing
	// a FUNC instead means the value is resolved when a capture runs, so
	// there is nothing to propagate.
	StatsBoundsFunc func() StatsBounds

	// RequireDSR gates Dial/Answer on a readable, asserted DSR line: a
	// powered modem at the Hayes default &S0 raises DSR whenever it is
	// alive, so DSR=low means the modem is unplugged/off/wedged and we
	// should fail fast instead of burning a dial/answer timeout. Default
	// false (off) — modems run with &S1 (DSR follows handshake, low when
	// idle) would otherwise refuse every call. Enable per line only after
	// AT&V confirms &S0. Inert when DSR is unreadable (PTY/unsupported).
	RequireDSR bool

	// Timeouts
	DialTimeout      time.Duration // Timeout for dial (waiting for CONNECT/error), default 200s
	CarrierTimeout   time.Duration // Timeout for DCD after CONNECT, default 5s
	ATCommandTimeout time.Duration // Timeout for AT command responses
	ReadTimeout      time.Duration // Default read timeout for serial port

	// DTR Hangup timing
	DTRHoldTime      time.Duration // How long to hold DTR low initially, default 500ms
	DTRWaitInterval  time.Duration // Interval between DCD checks while waiting, default 150ms
	DTRMaxWaitTime   time.Duration // Max time to wait for DCD drop after initial hold, default 1500ms
	DTRStabilizeTime time.Duration // Time to wait after raising DTR, default 200ms
}

// DefaultConfig returns a config with sensible defaults
func DefaultConfig() Config {
	return Config{
		BaudRate:         115200,
		DialPrefix:       ATDT,
		HangupMethod:     "dtr",
		FlowControl:      FlowHardware,
		LineStatsCommand: ATLineStats,
		Logger:           slog.Default(),
		DialTimeout:      200 * time.Second,
		CarrierTimeout:   5 * time.Second,
		ATCommandTimeout: 5 * time.Second,
		ReadTimeout:      1 * time.Second,
		// DTR hangup timing defaults
		DTRHoldTime:      500 * time.Millisecond,
		DTRWaitInterval:  150 * time.Millisecond,
		DTRMaxWaitTime:   1500 * time.Millisecond,
		DTRStabilizeTime: 200 * time.Millisecond,
	}
}

// ModemStatus represents the current state of modem control lines
type ModemStatus struct {
	DCD bool // Data Carrier Detect - true when connected
	DSR bool // Data Set Ready - modem is powered and ready
	CTS bool // Clear To Send - flow control
	RI  bool // Ring Indicator - incoming call
}

// Modem represents a single modem connected via serial port
type Modem struct {
	config Config
	port   *serial.Port

	mu          sync.Mutex
	initialized bool
	inDataMode  bool // true after CONNECT, false after hangup/reset
	// Peer data read together with the CONNECT line, for the first reads of
	// the data phase. Its own lock: ModemConn.Read does not hold mu.
	earlyMu sync.Mutex
	early   []byte

	// callPending is set at every CONNECT and cleared by PostCallStats. It
	// is what makes post-call statistics fire once per CALL: Hangup clears
	// inDataMode, so by the time the caller is done with the line that flag can
	// no longer answer "did this line just carry a call?". Surviving the
	// hangup is the entire point.
	callPending bool

	// isPTY is set in Open when SetDTR returns ENOTTY/EINVAL — the
	// fd is a pseudo-terminal (or USB-serial without control-line
	// support). PTYs have no real DTR/DCD signals, so Hangup
	// switches to a close+reopen primitive instead of the
	// DTR-drop / +++ATH paths (both of which are no-ops or
	// timing-fragile over a PTY → socat → tcpser bridge). See
	// hangupViaReopenLocked for the rationale.
	isPTY bool

	// forcePort is an atomic mirror of port used solely by
	// ForceClose so the shutdown preemption path doesn't need to
	// acquire m.mu (which Answer/Dial hold for the full connect
	// timeout). Lifecycle: Open writes it after assigning m.port;
	// ForceClose Swap-nils it (returns the pointer iff this caller
	// is the first); Close also Swap-nils it (deduplicating with a
	// concurrent ForceClose at the atomic step). On Open the mirror
	// is repopulated, so a reopened modem is force-closeable again.
	forcePort atomic.Pointer[serial.Port]

	// USB device info (for USB reset capability)
	usbVendor  string
	usbProduct string

	initLintWarned bool

	// unsolTail carries the PARTIAL unsolicited-result-code line across
	// RING-watch poll windows, and unsolDropped counts the over-long
	// runs discarded rather than buffered. See unsolicited.go: each
	// waitForRingLocked call opens a fresh RING buffer, so without a
	// tail that outlives it a record split across two windows reaches
	// the consumer as two unparseable fragments.
	unsolTail    []byte
	unsolDropped int

	// wt is the decoupled wire tracer, non-nil only when WireTrace is
	// enabled. It owns its own drain goroutine and bounded sink, so the
	// per-byte RX/TX dump never runs on the serial read/write goroutine
	// (see wiretrace.go for why that distinction is load-bearing). Created
	// once in New for the modem's whole lifetime — it must survive
	// Hangup/Close+reopen cycles, so it is not torn down there.
	wt *wireTracer
}

// ForceClose closes the underlying serial port WITHOUT acquiring the
// modem's mutex. Intended for shutdown preemption: Close() and
// Hangup() both block on m.mu, which Answer() / Dial() hold for the
// full connect-timeout window. ForceClose bypasses the mutex so an
// in-flight serial read returns immediately via go-serial's close-pipe
// path (serial_unix.go's Close writes to closePipeW to break pending
// reads).
//
// What that ends depends on who was reading. A ModemConn Read or
// Write fails at once with net.ErrClosed. Dial, Answer and WaitForRing
// do NOT return early: their loops treat a failed read as a quiet tick
// and keep polling until their own timeout, so a Close() waiting on
// m.mu behind them still waits that long.
//
// Safe to call concurrently with itself AND with a regular Close.
// The atomic Swap deduplicates: only the caller that observes the
// non-nil mirror invokes port.Close, regardless of which caller it
// is. After every Open, the mirror is repopulated so a previously
// force-closed modem becomes force-closeable again.
//
// After ForceClose the modem is in an unspecified state until
// Close() runs its bookkeeping; Open() refuses with "modem already
// open" before that.
// Other m.mu-holding methods that hold a stale snapshot of m.port
// will see read/write errors from the closed fd — exactly the
// preemption signal callers want.
func (m *Modem) ForceClose() error {
	p := m.forcePort.Swap(nil)
	if p == nil {
		return nil
	}
	return p.Close()
}

// setOpenedLocked installs port as the new m.port AND publishes it
// to the ForceClose mirror so subsequent ForceClose calls can
// preempt activity on the new fd. Caller must hold m.mu.
//
// Used by every open path — Open() and the post-USB-reset
// openLocked() — to guarantee the mirror tracks the current port.
// Without it in openLocked, USBReset+openLocked left forcePort
// pointing at the stale closed fd, so a later regular Close
// swapped/closed the stale pointer and leaked the new one.
func (m *Modem) setOpenedLocked(port *serial.Port) {
	m.port = port
	m.forcePort.Store(port)
}

// closePortLocked is the canonical port-teardown path: it
// Swap-nils the ForceClose mirror so a concurrent ForceClose
// can't double-close the fd, runs port.Close if this caller won
// the Swap, then nils m.port. Returns the underlying Close error
// (or nil if ForceClose already won the Swap, meaning the fd is
// already closed). Caller must hold m.mu.
//
// Used by Close, USBReset, and the init-time error branches in
// Open and openLocked. Does NOT touch m.initialized / m.inDataMode
// — callers handle that bookkeeping themselves because the
// expected post-state varies (Close zeroes both; init-error paths
// leave inDataMode alone since it was never set).
func (m *Modem) closePortLocked() error {
	var err error
	if p := m.forcePort.Swap(nil); p != nil {
		err = p.Close()
	}
	m.port = nil
	return err
}

// New creates a new Modem instance with the given configuration.
// The modem is not opened until Open() is called.
func New(cfg Config) (*Modem, error) {
	if cfg.Device == "" {
		return nil, errors.New("modem device path is required")
	}

	// Apply defaults for zero values
	if cfg.BaudRate == 0 {
		cfg.BaudRate = 115200
	}
	if cfg.DialPrefix == "" {
		cfg.DialPrefix = ATDT
	}
	if cfg.HangupMethod == "" {
		cfg.HangupMethod = "dtr"
	}
	if cfg.FlowControl == FlowDefault {
		// Unset → hardware. An explicit FlowNone is preserved so a
		// PTY/tcpser line can opt out; only the never-populated zero
		// value falls through to the real-modem default.
		cfg.FlowControl = FlowHardware
	}
	if cfg.LineStatsCommand == "" {
		cfg.LineStatsCommand = ATLineStats
	}
	if cfg.DialTimeout == 0 {
		cfg.DialTimeout = 200 * time.Second
	}
	if cfg.CarrierTimeout == 0 {
		cfg.CarrierTimeout = 5 * time.Second
	}
	if cfg.ATCommandTimeout == 0 {
		cfg.ATCommandTimeout = 5 * time.Second
	}
	if cfg.ReadTimeout == 0 {
		cfg.ReadTimeout = 1 * time.Second
	}
	if cfg.DebugWriter == nil {
		cfg.DebugWriter = os.Stderr
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	m := &Modem{
		config: cfg,
	}
	if cfg.WireTrace {
		// Route the per-byte dump through the decoupled tracer: capture on
		// the hot path (bounded, alloc-free, drop-on-full), format+write on
		// a dedicated goroutine. The sink is the bounded WireTraceWriter
		// when supplied, else DebugWriter (already defaulted to os.Stderr).
		sink := cfg.WireTraceWriter
		if sink == nil {
			sink = cfg.DebugWriter
		}
		m.wt = newWireTracer(sink, m.debugPrefix(), cfg.Logger)
	}
	return m, nil
}

// debugTimestamp returns current time formatted for debug output
func debugTimestamp() string {
	return time.Now().Format("15:04:05.000")
}

// debugPrefix returns the modem identifier for log messages (name or device)
func (m *Modem) debugPrefix() string {
	if m.config.Name != "" {
		return m.config.Name
	}
	return m.config.Device
}

func (m *Modem) logger() *slog.Logger {
	if m.config.Logger != nil {
		return m.config.Logger
	}
	return slog.Default()
}

// debugLog prints debug message if debug mode is enabled
func (m *Modem) debugLog(format string, args ...interface{}) {
	if m.config.Debug {
		msg := fmt.Sprintf(format, args...)
		fmt.Fprintf(m.config.DebugWriter, "[%s] [%s] MODEM  %s\n", debugTimestamp(), m.debugPrefix(), msg)
	}
}

// debugLogTX hands data sent to the modem to the wire tracer (TX). The
// tracer, present only when WireTrace is enabled, copies into a preallocated
// ring slot and returns without formatting or writing — that work happens on
// its own drain goroutine. Doing the %q format + write inline here is what
// historically throttled the serial loop and corrupted transfers; the tracer
// exists precisely so this call is a bounded, non-blocking enqueue.
func (m *Modem) debugLogTX(data []byte) {
	if m.wt != nil {
		m.wt.emit('T', data)
	}
}

// debugLogRX hands data received from the modem to the wire tracer (RX). This
// fires on every serial read in the data hot path, so it must never block or
// allocate: the tracer's emit copies into a preallocated slot and returns
// (dropping the record if its ring is full) rather than formatting and writing
// synchronously, which would back up the FTDI RX buffer and drop bytes.
func (m *Modem) debugLogRX(data []byte) {
	if m.wt != nil {
		m.wt.emit('R', data)
	}
}

// debugLogStatus logs RS232 control line status
func (m *Modem) debugLogStatus(label string) {
	if !m.config.Debug {
		return
	}
	status, err := m.getStatusLocked()
	if err != nil {
		fmt.Fprintf(m.config.DebugWriter, "[%s] [%s] RS232  %s: error: %v\n", debugTimestamp(), m.debugPrefix(), label, err)
		return
	}
	fmt.Fprintf(m.config.DebugWriter, "[%s] [%s] RS232  %s: DCD=%s DSR=%s CTS=%s RI=%s\n",
		debugTimestamp(), m.debugPrefix(), label,
		boolTo01(status.DCD), boolTo01(status.DSR), boolTo01(status.CTS), boolTo01(status.RI))
}

// boolTo01 converts bool to "1" or "0" for compact display
func boolTo01(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// Open opens the serial port and initializes the modem
func (m *Modem) Open() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.port != nil {
		return errors.New("modem already open")
	}

	// Open serial port with modem-appropriate settings. Hardware
	// (RTS/CTS) flow control is asserted unless the line is explicitly
	// configured FlowNone — the host DTE rate is locked at BaudRate
	// while the modem↔modem DCE link is slower, so without RTS/CTS the
	// kernel/modem buffers overrun during bulk data and frame CRCs
	// fail. FlowControl is normalised by New (FlowDefault → hardware),
	// so the comparison below resolves to hardware for every real line.
	port, err := serial.Open(m.config.Device,
		serial.WithBaudrate(m.config.BaudRate),
		serial.WithDataBits(8),
		serial.WithParity(serial.NoParity),
		serial.WithStopBits(serial.OneStopBit),
		serial.WithReadTimeout(int(m.config.ReadTimeout.Milliseconds())),
		serial.WithHUPCL(true), // Drop DTR on close
		serial.WithCtsRts(m.config.FlowControl == FlowHardware),
	)
	if err != nil {
		return fmt.Errorf("failed to open serial port %s: %w", m.config.Device, err)
	}

	// setOpenedLocked publishes both m.port and the ForceClose
	// mirror as soon as port is live so a shutdown that races even
	// initModem can preempt a stuck init AT command. The error
	// paths below tear down via closePortLocked, which Swap-nils
	// the mirror so a concurrent ForceClose can't double-close
	// the fd.
	m.setOpenedLocked(port)

	// Discover USB device IDs (for USB reset capability)
	// This is non-fatal - device may not be USB-based
	if vendor, product, err := GetUSBDeviceID(m.config.Device); err == nil {
		m.usbVendor = vendor
		m.usbProduct = product
		m.debugLog("USB device detected: %s:%s", vendor, product)
	}

	// Ensure DTR is high (modem ready). Pseudo-terminals don't
	// implement TIOCMGET/TIOCMSET and return ENOTTY/EINVAL here —
	// that's the rig-mode case (socat-backed PTYs feeding tcpser).
	// Tolerate it: log once and continue, the modem-control-line
	// concept is meaningless on a PTY and the test rig depends on
	// this. A real serial device that genuinely can't drive DTR is
	// rare; we surface it as a debug line, not a hard error.
	//
	// First successful detection of a PTY-style port latches isPTY
	// for the lifetime of the Modem; Hangup then uses close+reopen
	// instead of DTR-drop / +++ATH (both of which have known
	// problems on the PTY → socat → tcpser bridge).
	if err := port.SetDTR(true); err != nil {
		if isUnsupportedIoctl(err) {
			m.isPTY = true
			m.debugLog("SetDTR unsupported (PTY mode latched: hangup will use close+reopen)")
		} else {
			_ = m.closePortLocked()
			return fmt.Errorf("failed to set DTR: %w", err)
		}
	}

	// Small delay for modem to stabilize
	time.Sleep(100 * time.Millisecond)

	// Initialize modem with the init sequence.
	//
	// Discard unsent output BEFORE closing: initModem left the AT command
	// it gave up on sitting in the tty's output buffer, and on a dead line
	// that buffer can NEVER drain — we run RTS/CTS flow control and the
	// modem is not asserting CTS, so the UART will not transmit. A plain
	// close() then blocks in the kernel's tty_wait_until_sent for the full
	// closing_wait (tty_port_init's default: 30 SECONDS), turning a 5s AT
	// timeout into a ~35s Open(). Measured five-for-five on a ZyXEL modem:
	// 5.1s to the AT timeout, then exactly 30.0s more before the quarantine
	// was logged. ResetOutputBuffer is TCOFLUSH — it drops those bytes, so
	// there is nothing left to wait for.
	//
	// Scoped deliberately to the init-failure path: here the pending output
	// is by definition an AT command a non-responding modem ignored, and we
	// are discarding the port anyway. A blanket flush in closePortLocked
	// would also truncate legitimately-pending output on a HEALTHY line's
	// teardown, which is a different (and worse) bug.
	if err := m.initModem(); err != nil {
		_ = m.port.ResetOutputBuffer()
		_ = m.closePortLocked()
		return fmt.Errorf("failed to initialize modem: %w", err)
	}

	m.initialized = true
	m.inDataMode = false

	return nil
}

// Close closes the serial port
func (m *Modem) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.port == nil {
		// Either Close already ran, or a ForceClose ran and we
		// never made it back through here. Either way nothing
		// left to do.
		return nil
	}

	// Try to hangup if we're in data mode. SetDTR on a port that
	// a concurrent ForceClose has already closed returns an error
	// we ignore — same behaviour as before, but now the race is
	// benign rather than a double-close.
	if m.inDataMode {
		_ = m.port.SetDTR(false)
		time.Sleep(100 * time.Millisecond)
	}

	// closePortLocked Swap-nils the mirror so the actual
	// port.Close is invoked at most once across ForceClose + Close
	// callers.
	err := m.closePortLocked()
	m.initialized = false
	m.inDataMode = false

	return err
}

// Reset resets the modem to a known state.
// This can be called in any mode (command or data) and will attempt to
// recover the modem to command mode.
func (m *Modem) Reset() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.port == nil {
		return errors.New("modem not open")
	}

	// First, try dropping DTR to force hangup
	if err := m.port.SetDTR(false); err != nil {
		return fmt.Errorf("failed to drop DTR: %w", err)
	}
	time.Sleep(500 * time.Millisecond)

	if err := m.port.SetDTR(true); err != nil {
		return fmt.Errorf("failed to raise DTR: %w", err)
	}
	time.Sleep(200 * time.Millisecond)

	// Flush buffers
	_ = m.port.ResetInputBuffer()
	_ = m.port.ResetOutputBuffer()

	// Mark as not in data mode
	m.inDataMode = false

	// Send ATZ to reset modem
	response, err := m.sendATLocked(ATZ, m.config.ATCommandTimeout)
	if err != nil {
		return fmt.Errorf("ATZ failed: %w", err)
	}
	if !IsSuccessResponse(response) {
		return fmt.Errorf("ATZ returned: %s", response)
	}

	// Re-initialize
	return m.initModem()
}

// USBReset performs a hardware-level USB reset of the modem.
// This is a last-resort recovery when software reset fails.
// Requires sudo permissions for usbreset command.
func (m *Modem) USBReset() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.usbVendor == "" || m.usbProduct == "" {
		return errors.New("not a USB device or USB IDs unknown")
	}

	m.debugLog("Attempting USB reset for %s:%s", m.usbVendor, m.usbProduct)

	// Close serial port first via the canonical helper so the
	// ForceClose mirror is Swap-nilled too — without this, the
	// subsequent openLocked installs a new port but the mirror
	// still points at the (already-closed) old fd, and a later
	// Close would no-op the new fd as a result, leaking it.
	if m.port != nil {
		_ = m.closePortLocked()
	}
	m.initialized = false
	m.inDataMode = false

	// Reset USB device
	if err := ResetUSBDevice(m.usbVendor, m.usbProduct); err != nil {
		return fmt.Errorf("USB reset failed: %w", err)
	}

	// Wait for device to reappear
	if err := WaitForDevice(m.config.Device, 10*time.Second); err != nil {
		return fmt.Errorf("device did not reappear after USB reset: %w", err)
	}

	m.debugLog("USB reset complete, reopening modem")

	// Reopen the modem
	return m.openLocked()
}

// openLocked opens the serial port (caller must hold mutex)
func (m *Modem) openLocked() error {
	if m.port != nil {
		return errors.New("modem already open")
	}

	// Open serial port with modem-appropriate settings. See Open() for
	// the RTS/CTS flow-control rationale; mirror it here so a reopen
	// after a USB reset keeps the same flow discipline.
	port, err := serial.Open(m.config.Device,
		serial.WithBaudrate(m.config.BaudRate),
		serial.WithDataBits(8),
		serial.WithParity(serial.NoParity),
		serial.WithStopBits(serial.OneStopBit),
		serial.WithReadTimeout(int(m.config.ReadTimeout.Milliseconds())),
		serial.WithHUPCL(true),
		serial.WithCtsRts(m.config.FlowControl == FlowHardware),
	)
	if err != nil {
		return fmt.Errorf("failed to open serial port %s: %w", m.config.Device, err)
	}

	// Publish via the canonical helper so the ForceClose mirror
	// tracks the new port. The error paths below tear down via
	// closePortLocked to match.
	m.setOpenedLocked(port)

	// Re-discover USB device IDs (may have changed after reset)
	if vendor, product, err := GetUSBDeviceID(m.config.Device); err == nil {
		m.usbVendor = vendor
		m.usbProduct = product
	}

	// Ensure DTR is high. See Open() for the PTY tolerance rationale.
	if err := port.SetDTR(true); err != nil {
		if isUnsupportedIoctl(err) {
			m.isPTY = true
			m.debugLog("SetDTR unsupported (PTY mode latched: hangup will use close+reopen)")
		} else {
			_ = m.closePortLocked()
			return fmt.Errorf("failed to set DTR: %w", err)
		}
	}

	time.Sleep(100 * time.Millisecond)

	// Initialize modem
	if err := m.initModem(); err != nil {
		_ = m.closePortLocked()
		return fmt.Errorf("failed to initialize modem: %w", err)
	}

	m.initialized = true
	m.inDataMode = false

	return nil
}

// isUnsupportedIoctl reports whether err looks like the kernel
// rejecting a tty ioctl because the fd isn't a real serial port —
// pseudo-terminals return ENOTTY; some USB-serial drivers return
// EINVAL. PTY-fronted modem rigs (socat → tcpser) hit this on
// every SetDTR / TIOCMGET; treat as "fake the control line" rather
// than fatal. The check is on the error text because go-serial
// wraps the underlying syscall errno as a string, not a typed
// error we can unwrap.
func isUnsupportedIoctl(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "inappropriate ioctl") ||
		strings.Contains(msg, "not a typewriter") ||
		strings.Contains(msg, "invalid argument") ||
		strings.Contains(msg, "operation not supported")
}

// IsUSBDevice returns true if this modem is connected via USB
func (m *Modem) IsUSBDevice() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.usbVendor != "" && m.usbProduct != ""
}

// GetUSBID returns the USB vendor:product ID string, or empty if not USB
func (m *Modem) GetUSBID() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.usbVendor == "" || m.usbProduct == "" {
		return ""
	}
	return m.usbVendor + ":" + m.usbProduct
}
