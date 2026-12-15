package modem

// Post-call statistics capture: the operator's per-line AT command sequence
// run once per call, after teardown, with the raw response text kept
// verbatim. Nothing here parses vendor output — the formats differ per
// manufacturer and per firmware, and the point of this stage is to have the
// text on disk so a parser can be written against real captures later.
//
// This is the long-standing mailer option of sending a list of AT commands
// after hangup and logging the responses, with the one thing such options
// usually lack: PAGING. A statistics dump is commonly longer than one
// screen and the modem stops at a prompt waiting for a keypress. Measured on
// a Motorola Codex 3266, AT*ST0 is nine pages of ~5.6 KB gated behind
// "Hit any key to continue  ( Q to QUIT )".
//
// Paging makes the capture DANGEROUS to abandon, which is why this file is
// mostly recovery logic. Also measured on that modem: with the pager
// mid-document, a plain "AT\r" is consumed as the keypress — the modem
// answered with the next stats page instead of OK. A capture that walked
// away at a cap would therefore leave the line unable to accept its next
// init/dial/answer. So every command ends by proving the modem is back in
// command mode, and a line that cannot be recovered is reported to the
// caller as an error so it can be taken out of service.

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Defaults for the Stats* knobs on Config. See the field docs for why each
// bound exists.
const (
	defaultStatsPageKey   = " "
	defaultStatsQuitKey   = "Q"
	defaultStatsPageIdle  = 1200 * time.Millisecond
	defaultStatsTimeout   = 20 * time.Second
	defaultStatsBudget    = 45 * time.Second
	defaultStatsMaxPages  = 30
	defaultStatsMaxBytes  = 32 * 1024
	statsResyncProbes     = 3
	statsResyncProbeAfter = 300 * time.Millisecond
)

// ErrStatsResyncFailed means the modem did not return to command mode after
// a statistics capture. The line is NOT safe to reuse: it is most likely
// still sitting at a pager prompt, where it will swallow the next AT command
// as a keypress. Callers must take the line out of service.
var ErrStatsResyncFailed = errors.New("modem: line did not return to command mode after statistics capture")

// StatsCapture is one statistics command's raw result. Response is the
// verbatim modem output with line endings normalised to \n and the pager
// prompts left in place — they are part of what a future parser will have to
// cope with, and stripping them here would hide which vendor wording was
// actually seen in the field.
type StatsCapture struct {
	Command   string
	Response  string
	Pages     int    // continue-keys sent (0 = single-screen output)
	Terminal  string // "OK" / "ERROR" / … ; "" = ended on a cap or timeout
	Truncated bool   // hit StatsMaxPages / StatsMaxBytes
	Duration  time.Duration
	Err       string // capture-level failure (transport error), not an AT ERROR
}

// StatsCommands returns the configured post-call statistics sequence.
func (m *Modem) StatsCommands() []string { return m.config.StatsCommands }

// PostCallStats runs the line's configured statistics commands and returns
// one capture per command. It is a no-op returning (nil, nil) when the line
// has no commands configured, or when no call has happened since the last
// capture — so a maintenance session that only ran `AT` costs nothing, while
// an operator-issued `ATDT…` that really placed a call is covered.
//
// The modem must be in command mode; a caller finishing with a line that
// is still off-hook should hang up first. A non-nil error is
// ErrStatsResyncFailed and means the caller MUST NOT return this line to
// service.
func (m *Modem) PostCallStats() ([]StatsCapture, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.port == nil || !m.callPending || len(m.config.StatsCommands) == 0 {
		// Still disarm: a call with no configured commands must not make
		// the NEXT user of the line collect stale statistics.
		m.callPending = false
		return nil, nil
	}
	if m.inDataMode {
		// Refuse rather than firing AT commands down a live call.
		m.callPending = false
		return nil, nil
	}
	m.callPending = false
	return m.captureLocked(m.config.StatsCommands)
}

// CaptureStats runs cmds through the same capture machinery PostCallStats
// uses — paged read, command-mode proof, quit-key recovery — but WITHOUT
// the "a call happened" gate and without consulting the line's configured
// sequence. It is the probe an operator needs before committing a command
// to a line: modem statistics commands are vendor-specific, and the way to
// find the right one is to try it on the actual modem.
//
// Same contract as PostCallStats: the modem must be in command mode, and a
// non-nil error is ErrStatsResyncFailed meaning the line is unsafe to use.
func (m *Modem) CaptureStats(cmds []string) ([]StatsCapture, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.port == nil {
		return nil, errors.New("modem not open")
	}
	if m.inDataMode {
		return nil, errors.New("modem in data mode, cannot capture statistics")
	}
	return m.captureLocked(cmds)
}

// EnsureCommandMode proves the modem answers AT with a bare OK and, if it
// does not, walks the quit-key ladder to get it back. Returns
// ErrStatsResyncFailed when the line is still unusable.
//
// This is the guard for ANY path that may have issued a paged command —
// most importantly an operator's AT console, where typing a statistics
// command (`AT*ST0`, `ATI11`, `AT&V` on some firmwares) parks the modem at
// its pager prompt. From there the next AT command is consumed as the
// keypress, so a console poke would silently break the line's next call.
// It shares its body with ensureCommandModeLocked, which the GSM prompt
// transaction uses: that path already holds the mutex for the whole
// command/prompt/payload exchange and must not drop it mid-recovery,
// where another caller could arrive at a half-finished prompt.
func (m *Modem) EnsureCommandMode() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ensureCommandModeLocked()
}

// captureLocked is the shared body of PostCallStats and CaptureStats.
// Caller must hold mutex.
func (m *Modem) captureLocked(cmds []string) ([]StatsCapture, error) {
	if len(cmds) == 0 {
		return nil, nil
	}
	budget := m.statsBounds().Budget
	if budget <= 0 {
		budget = defaultStatsBudget
	}

	// Let the modem settle before talking to it; one that has just dropped
	// carrier is still emitting NO CARRIER.
	time.Sleep(300 * time.Millisecond)
	m.drainQuietLocked(500*time.Millisecond, 150*time.Millisecond)

	return runStatsCapture(cmds, m.statsTuning(),
		time.Now().Add(budget), m.statsIOLocked(), m.debugLog, m.debugPrefix())
}

// statsIO is the wire surface runStatsCapture drives. It exists so the
// sequencing — budget, per-command capture, the command-mode proof after
// each one, the quit-key ladder — is a pure function testable without a
// serial port, the same seam runInitCommands uses for the init sequence
// (m.port is a concrete *serial.Port and cannot be faked directly).
type statsIO struct {
	// capture sends one command and reads its (possibly paged) response.
	capture func(cmd string, timeout time.Duration) (readOutcome, error)
	// inCommandMode probes with a bare AT and reports whether the modem
	// answered OK on a line of its own.
	inCommandMode func() bool
	// sendQuit writes the quit key and drains whatever it shakes loose.
	sendQuit func() error
	now      func() time.Time
}

func (m *Modem) statsIOLocked() statsIO {
	tune := m.statsTuning()
	return statsIO{
		capture: func(cmd string, timeout time.Duration) (readOutcome, error) {
			_ = m.port.ResetInputBuffer()
			if err := m.writeLocked([]byte(cmd + "\r")); err != nil {
				return readOutcome{}, fmt.Errorf("write failed: %w", err)
			}
			time.Sleep(100 * time.Millisecond)
			return m.readResponseCoreLocked(timeout, readMode{
				paginate:     true,
				idleContinue: tune.pageIdle,
				pageKey:      tune.pageKey,
				lineAnchored: true,
				maxPages:     tune.maxPages,
				maxBytes:     tune.maxBytes,
			})
		},
		inCommandMode: m.inCommandModeLocked,
		sendQuit: func() error {
			if err := m.writeLocked([]byte(tune.quitKey)); err != nil {
				return err
			}
			m.drainQuietLocked(2*time.Second, 250*time.Millisecond)
			return nil
		},
		now: time.Now,
	}
}

// runStatsCapture is the pure sequencing core: run each command within the
// shared budget, and after every one PROVE the modem is back in command
// mode, recovering with the quit key when it is not.
//
// Proving after every command (not only after one that hit a cap) is
// deliberate. A dump whose own body contains a bare "OK" line terminates
// the read early while the modem is still paging — which looks like a clean
// capture right up until the next call on that line silently fails.
//
// On the BOUND, precisely: the budget gates whether the NEXT command starts,
// and io.now() is real time, so recovery spent between commands counts
// against it. What the budget cannot pre-empt is recovery already under way
// — a failed ladder is ~3 probe+drain rounds. That is capped at ONE such
// ladder per capture: a failed resync aborts the remaining commands, and the
// shared final proof runs at most once. So the true worst case is the budget
// plus a single recovery ladder, not the budget times the command count.
// Recovery deliberately does not get skipped when the budget is blown —
// leaving a modem parked at its pager is the one outcome worse than a slow
// release.
func runStatsCapture(cmds []string, tune statsTuning, deadline time.Time,
	io statsIO, debug func(string, ...any), line string) ([]StatsCapture, error) {

	captures := make([]StatsCapture, 0, len(cmds))
	for i, cmd := range cmds {
		cmd = strings.TrimSpace(cmd)
		if cmd == "" {
			continue
		}
		remaining := deadline.Sub(io.now())
		if remaining <= 0 {
			debug("stats: budget exhausted, skipping %q", cmd)
			captures = append(captures, StatsCapture{
				Command: cmd,
				Err:     "skipped: capture budget exhausted",
			})
			continue
		}
		timeout := min(tune.timeout, remaining)

		start := io.now()
		out := StatsCapture{Command: cmd}
		res, err := io.capture(cmd, timeout)
		out.Response = res.Response
		out.Pages = res.Pages
		out.Terminal = res.Terminal
		out.Truncated = res.Truncated
		out.Duration = io.now().Sub(start)
		if err != nil {
			out.Err = err.Error()
		}
		if !io.inCommandMode() && !resync(tune, io, debug) {
			// The modem is wedged and would not come back. STOP: every
			// further command would be fed into a pager as keypresses, and
			// each would drag its own recovery ladder behind it — which is
			// how a bounded capture turns into a minutes-long one. Record
			// the rest as skipped and let the shared final proof below
			// deliver the verdict.
			if out.Err == "" {
				out.Err = ErrStatsResyncFailed.Error()
			}
			captures = append(captures, out)
			for _, rest := range cmds[i+1:] {
				if rest = strings.TrimSpace(rest); rest != "" {
					captures = append(captures, StatsCapture{
						Command: rest,
						Err:     "skipped: line did not return to command mode",
					})
				}
			}
			break
		}
		captures = append(captures, out)
	}

	// One shared final proof: a capture that gave up on the LAST command
	// leaves the pager live, and that is exactly the state that breaks the
	// next call. Only this outcome is reported to the caller as an error,
	// because only this one means the line is unsafe to hand back.
	if !io.inCommandMode() && !resync(tune, io, debug) {
		return captures, fmt.Errorf("%w (line %s)", ErrStatsResyncFailed, line)
	}
	return captures, nil
}

// resync walks the quit-key ladder, reporting whether the modem came back.
func resync(tune statsTuning, io statsIO, debug func(string, ...any)) bool {
	for i := range statsResyncProbes {
		debug("stats: line not in command mode, sending quit key %q (attempt %d)", tune.quitKey, i+1)
		if err := io.sendQuit(); err != nil {
			return false
		}
		if io.inCommandMode() {
			return true
		}
	}
	return false
}

// statsTuning resolves the Stats* knobs against their defaults.
type statsTuning struct {
	pageKey  string
	quitKey  string
	pageIdle time.Duration
	timeout  time.Duration
	maxPages int
	maxBytes int
}

// StatsBounds is the live half of the capture configuration: how long a
// capture may take and how much it may produce. WHICH commands run stays
// per-line (the modems table); these are fleet policy, supplied by
// Config.StatsBoundsFunc. A zero field falls back to the per-line Config
// value and then to the package default, so a partially-filled struct is
// safe.
type StatsBounds struct {
	Timeout  time.Duration // per command
	Budget   time.Duration // whole capture
	MaxPages int
	MaxBytes int
}

// statsBounds resolves the live bounds, falling back to the per-line
// Config fields when no supplier is installed.
func (m *Modem) statsBounds() StatsBounds {
	b := StatsBounds{
		Timeout:  m.config.StatsTimeout,
		Budget:   m.config.StatsBudget,
		MaxPages: m.config.StatsMaxPages,
		MaxBytes: m.config.StatsMaxBytes,
	}
	if m.config.StatsBoundsFunc == nil {
		return b
	}
	live := m.config.StatsBoundsFunc()
	if live.Timeout > 0 {
		b.Timeout = live.Timeout
	}
	if live.Budget > 0 {
		b.Budget = live.Budget
	}
	if live.MaxPages > 0 {
		b.MaxPages = live.MaxPages
	}
	if live.MaxBytes > 0 {
		b.MaxBytes = live.MaxBytes
	}
	return b
}

func (m *Modem) statsTuning() statsTuning {
	b := m.statsBounds()
	t := statsTuning{
		pageKey:  m.config.StatsPageKey,
		quitKey:  m.config.StatsQuitKey,
		pageIdle: m.config.StatsPageIdle,
		timeout:  b.Timeout,
		maxPages: b.MaxPages,
		maxBytes: b.MaxBytes,
	}
	if t.pageKey == "" {
		t.pageKey = defaultStatsPageKey
	}
	if t.quitKey == "" {
		t.quitKey = defaultStatsQuitKey
	}
	if t.pageIdle <= 0 {
		t.pageIdle = defaultStatsPageIdle
	}
	if t.timeout <= 0 {
		t.timeout = defaultStatsTimeout
	}
	if t.maxPages <= 0 {
		t.maxPages = defaultStatsMaxPages
	}
	if t.maxBytes <= 0 {
		t.maxBytes = defaultStatsMaxBytes
	}
	return t
}

// inCommandModeLocked probes the modem with a bare AT and reports whether it
// answered with a real OK line. Line-anchored on purpose: a modem still
// paging answers this probe with the next screen of statistics, which a
// substring test for "OK" could easily match somewhere in that text.
// Caller must hold mutex.
func (m *Modem) inCommandModeLocked() bool {
	_ = m.port.ResetInputBuffer()
	if err := m.writeLocked([]byte("AT\r")); err != nil {
		return false
	}
	res, err := m.readResponseCoreLocked(statsResyncProbeAfter+700*time.Millisecond, readMode{
		lineAnchored: true,
		maxBytes:     4096,
	})
	if err != nil {
		return false
	}
	return res.Terminal == ResponseOK
}

// drainQuietLocked reads and discards until the line has been silent for
// quiet, or maxWait elapses. Unlike DrainPendingResponse it does NOT stop on
// a substring "OK"/"ERROR": statistics text contains lines such as
// "ERROR PROBABILITY     10 %", and stopping there would leave pager output
// queued to corrupt the next probe. Caller must hold mutex.
func (m *Modem) drainQuietLocked(maxWait, quiet time.Duration) {
	buf := make([]byte, 256)
	deadline := time.Now().Add(maxWait)
	lastRX := time.Now()

	_ = m.port.SetReadTimeout(50)
	defer func() {
		_ = m.port.SetReadTimeout(int(m.config.ReadTimeout.Milliseconds()))
	}()

	for time.Now().Before(deadline) {
		n, err := m.port.Read(buf)
		if n > 0 {
			m.debugLogRX(buf[:n])
			lastRX = time.Now()
			continue
		}
		if err != nil && m.port == nil {
			return
		}
		if time.Since(lastRX) >= quiet {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}
