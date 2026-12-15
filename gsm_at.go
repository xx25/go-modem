package modem

// The two command-mode shapes a GSM device needs and a Hayes modem does
// not. Both are here rather than in the GSM protocol layer above because
// both touch the serial port under the modem mutex, and this package is
// the only place allowed to do that.
//
//	SendATAwait   — send, take the immediate result code, then KEEP
//	                READING without releasing the port until an unsolicited
//	                line arrives. USSD needs it: AT+CUSD=1,"*100#",15
//	                answers OK in 0.4s and the actual answer arrives as
//	                an unsolicited +CUSD: line 2.7-4.1s later, measured
//	                on a Wavecom Q2403A on a live network.
//	SendATPrompt  — send, wait for the bare "> " prompt, write the
//	                payload terminated by Ctrl-Z, read the result.
//	                AT+CMGS uses it.
//
// What makes them worth writing carefully is the failure mode they
// share with the pager wedge already recorded in stats.go: a modem left
// at a prompt SWALLOWS the next AT command as input instead of executing
// it. On a line that also answers inbound FTN calls that means the next
// ATA is eaten and the call is silently missed. So every path out of
// SendATPrompt that did not reach a result code writes ESC and proves
// command mode, and reports ErrStatsResyncFailed when it cannot — which
// is the caller's signal to take the line out of service rather than
// treat it as idle.

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// escapeByte cancels an in-progress "> " prompt. Measured on the
// Q2403A: AT+CMGS=20 prints the prompt, a single ESC returns OK, and
// the modem answers AT and AT+CSQ normally afterwards. Nothing is
// submitted and nothing is billed.
const escapeByte = 0x1B

// submitByte terminates the payload at a "> " prompt and hands it to the
// network. It is the point of no return: after this byte is written the
// outcome cannot be determined from the device, so a caller that loses
// the response must record "unknown" rather than guess.
const submitByte = 0x1A

// AwaitOutcome is what SendATAwait observed. It reports THREE distinct
// endings rather than an error/no-error pair, because the underlying
// read loop cannot distinguish them: readResponseCoreLocked returns a
// nil error on deadline expiry whenever any bytes at all were received,
// so "the line I wanted arrived" and "I timed out after reading the OK"
// are otherwise identical to the caller.
//
//	Matched            the awaited line arrived; Line holds it, whole
//	TimedOut           the deadline expired with no such line
//	neither, Terminal  the command itself failed (an extended error), so
//	                   no unsolicited line can ever arrive and the call
//	                   returns immediately instead of waiting it out
type AwaitOutcome struct {
	// Response is the command's own response up to and including its
	// result code.
	Response string
	// Terminal is the result code the COMMAND returned ("OK", or a
	// complete "+CME ERROR: 3"). Empty when the command read ended on a
	// timeout.
	Terminal string
	// Line is the complete matched unsolicited line, prefix included.
	Line string
	// Tail is everything read during the await phase, matched line
	// included — kept verbatim so an unparseable answer can still be
	// stored and diagnosed later.
	Tail string

	Matched  bool
	TimedOut bool
}

// PromptOutcome is what SendATPrompt observed.
//
// Submitted is the field that matters. It records whether the Ctrl-Z was
// written, which is the moment the operation stops being reversible: the
// network may or may not have accepted the payload, and no command on the
// device can be consulted afterwards to find out. A caller that sees
// Submitted with no Terminal must record an explicitly unknown outcome —
// retrying double-sends a real message to a real person, and giving up
// silently strands one.
type PromptOutcome struct {
	// Prompted reports that the "> " prompt appeared.
	Prompted bool
	// Submitted reports that the payload and its Ctrl-Z were written.
	Submitted bool
	// Response is the raw text read after submission, Terminal the
	// result code it ended on ("OK", "+CMS ERROR: 322", or "" on a
	// timeout).
	Response string
	Terminal string
	// Cancelled reports that the prompt was aborted with ESC — either
	// because the caller asked for a dry run or because something failed
	// before submission.
	Cancelled bool
}

// SendATAwait sends cmd, reads its result code, and then keeps reading
// the same port, with the modem still locked, until a complete line
// beginning with prefix arrives.
//
// The modem stays locked across the whole wait, and that is not an
// oversight. The alternative — return after the OK and catch the
// unsolicited line later — cannot work here: once the modem is free, the
// answer lands in a WaitForRing poll's read, which accumulates bytes
// looking for RING and DISCARDS the buffer on timeout. Unless an
// Unsolicited sink is installed and happens to be the one that wants
// it, the answer is lost with no error anywhere. For USSD there is no
// second chance, because unlike an SMS nothing on the device holds a
// copy.
//
// awaitTimeout therefore bounds a real hold on the line and callers must
// keep it small. A command that returns an extended error skips the wait
// entirely: the network has already refused, so no unsolicited line can
// follow and continuing to hold the line would turn a fast failure into
// a full-timeout stall.
func (m *Modem) SendATAwait(cmd string, cmdTimeout time.Duration, prefix string, awaitTimeout time.Duration) (AwaitOutcome, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.port == nil {
		return AwaitOutcome{}, errors.New("modem not open")
	}
	if m.inDataMode {
		return AwaitOutcome{}, errors.New("modem in data mode, cannot send AT commands")
	}

	res, err := m.sendATLockedAnchored(cmd, cmdTimeout)
	out := AwaitOutcome{Response: res.Response, Terminal: res.Terminal}
	if err != nil {
		return out, err
	}
	if _, isErr := IsExtendedErrorLine(res.Terminal); isErr || res.Terminal == ResponseError {
		return out, nil
	}
	if strings.TrimSpace(prefix) == "" {
		return out, nil
	}

	// The awaited line may ALREADY be in the command's own response.
	// Nothing forces the device to put its result code and its
	// unsolicited answer in different reads — if both land in one
	// Read(), the terminal scan stops at the OK and the answer is
	// sitting in the buffer we are about to walk away from. Scanning it
	// first costs nothing and is the difference between catching that
	// answer and timing out having already been given it. For USSD that
	// matters more than usual: there is no stored copy to re-read.
	if line, ok := matchLine(res.Response, prefix); ok {
		out.Line = line
		out.Tail = res.Response
		out.Matched = true
		return out, nil
	}

	line, tail, matched, err := m.awaitLineLocked(prefix, awaitTimeout)
	out.Line = line
	out.Tail = tail
	out.Matched = matched
	out.TimedOut = !matched && err == nil
	return out, err
}

// sendATLockedAnchored is sendATLocked with LINE-ANCHORED terminal
// detection. The distinction is not cosmetic on a GSM device: the
// substring reader declares a response finished the moment the bytes
// "+CMS ERROR" arrive and throws away the numeric reason that follows,
// which is the whole diagnostic content of the reply. Caller must hold
// mutex.
func (m *Modem) sendATLockedAnchored(cmd string, timeout time.Duration) (readOutcome, error) {
	if m.config.Debug {
		fmt.Fprintf(m.config.DebugWriter, "[%s] [%s] MODEM  sendAT (anchored): cmd=%q timeout=%v\n",
			debugTimestamp(), m.debugPrefix(), cmd, timeout)
	}
	_ = m.port.ResetInputBuffer()
	_ = m.port.ResetOutputBuffer()
	m.debugLogStatus("before TX")

	if err := m.writeLocked([]byte(cmd + "\r")); err != nil {
		return readOutcome{}, fmt.Errorf("write failed: %w", err)
	}
	time.Sleep(100 * time.Millisecond)
	return m.readResponseCoreLocked(timeout, readMode{lineAnchored: true, maxBytes: gsmReadMaxBytes})
}

// gsmReadMaxBytes bounds any single GSM read. A +CMGL=4 listing of a
// full store is a few kilobytes of hex; this is generous against that
// and still finite against a device babbling into the port.
const gsmReadMaxBytes = 64 * 1024

// matchLine reports the first COMPLETE line of buf that begins with
// prefix. Complete matters: a partially-read line could match a prefix
// and then gain more characters, and returning it would hand the caller
// a truncated answer.
func matchLine(buf, prefix string) (string, bool) {
	upper := strings.ToUpper(strings.TrimSpace(prefix))
	if upper == "" {
		return "", false
	}
	for _, raw := range strings.Split(strings.ReplaceAll(buf, "\r", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if line != "" && strings.HasPrefix(strings.ToUpper(line), upper) {
			return line, true
		}
	}
	return "", false
}

// awaitLineLocked reads until a complete line starting with prefix
// arrives, the deadline expires, or an extended error line says the
// awaited answer can never come. Caller must hold mutex.
//
// Returns matched=false with a nil error on both the timeout and the
// extended-error endings; the caller distinguishes them from the tail.
// A non-nil error is a transport failure — the port is gone.
func (m *Modem) awaitLineLocked(prefix string, timeout time.Duration) (line, tail string, matched bool, err error) {
	deadline := time.Now().Add(timeout)
	upperPrefix := strings.ToUpper(strings.TrimSpace(prefix))

	var buf []byte
	chunk := make([]byte, 64)
	cursor := 0

	defer func() {
		_ = m.port.SetReadTimeout(int(m.config.ReadTimeout.Milliseconds()))
	}()
	_ = m.port.SetReadTimeout(50)

	for time.Now().Before(deadline) {
		n, rerr := m.port.Read(chunk)
		if n > 0 {
			m.debugLogRX(chunk[:n])
			buf = append(buf, chunk[:n]...)

			for {
				idx := indexAnyLineEnd(buf[cursor:])
				if idx < 0 {
					break
				}
				candidate := strings.TrimSpace(string(buf[cursor : cursor+idx]))
				cursor += idx + 1
				if candidate == "" {
					continue
				}
				if strings.HasPrefix(strings.ToUpper(candidate), upperPrefix) {
					return candidate, normalizeResponseLineEndings(string(buf)), true, nil
				}
				// An extended error during the wait means the request
				// was rejected after the fact. Stop holding the line.
				if _, isErr := IsExtendedErrorLine(candidate); isErr {
					return "", normalizeResponseLineEndings(string(buf)), false, nil
				}
			}

			if len(buf) >= gsmReadMaxBytes {
				return "", normalizeResponseLineEndings(string(buf)), false, nil
			}
			continue
		}

		if rerr != nil {
			errStr := rerr.Error()
			if strings.Contains(errStr, "closed") || strings.Contains(errStr, "denied") ||
				strings.Contains(errStr, "no such") || strings.Contains(errStr, "not open") {
				return "", normalizeResponseLineEndings(string(buf)), false, fmt.Errorf("port error: %w", rerr)
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	return "", normalizeResponseLineEndings(string(buf)), false, nil
}

// SendATPrompt sends cmd, waits for the "> " prompt, writes payload
// followed by Ctrl-Z, and reads the result.
//
// This is the ONLY path in the package that writes C0 control bytes to a
// modem, and it is deliberately a separate audited primitive rather than
// a capability of the general AT path. ValidateInitStep — the check a
// caller puts in front of operator-supplied commands — rejects every rune
// below 0x20 precisely so that pasting a Ctrl-Z into a console cannot
// turn it into an unlogged message-submission gateway. That gate stays;
// this function is the sanctioned exception, and it accepts the payload
// as a separate argument so the command line itself is still control-free.
//
// Recovery is the load-bearing part. Any ending that did not reach a
// result code writes ESC and proves command mode, because a line left at
// "> " eats the next AT command — including the ATA for an inbound call.
// A line that cannot be recovered returns ErrStatsResyncFailed, which
// means the caller MUST take it out of service.
func (m *Modem) SendATPrompt(cmd, payload string, promptTimeout, replyTimeout time.Duration) (PromptOutcome, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.port == nil {
		return PromptOutcome{}, errors.New("modem not open")
	}
	if m.inDataMode {
		return PromptOutcome{}, errors.New("modem in data mode, cannot send AT commands")
	}

	out := PromptOutcome{}

	if m.config.Debug {
		fmt.Fprintf(m.config.DebugWriter, "[%s] [%s] MODEM  sendAT (prompt): cmd=%q payload=%dB\n",
			debugTimestamp(), m.debugPrefix(), cmd, len(payload))
	}
	_ = m.port.ResetInputBuffer()
	_ = m.port.ResetOutputBuffer()
	if err := m.writeLocked([]byte(cmd + "\r")); err != nil {
		return out, fmt.Errorf("write failed: %w", err)
	}

	prompted, terminal, err := m.awaitPromptLocked(promptTimeout)
	out.Prompted = prompted
	out.Terminal = terminal
	if err != nil {
		return out, err
	}
	if !prompted {
		// The device refused before prompting (a complete extended error
		// line is the normal shape) or said nothing at all. Cancel
		// anyway: "no prompt was seen" is not the same as "no prompt
		// exists", and an ESC into a modem that is already in command
		// mode is harmless.
		out.Cancelled = true
		return out, m.cancelPromptLocked()
	}

	// Past this line the operation is no longer reversible.
	if err := m.writeLocked(append([]byte(payload), submitByte)); err != nil {
		out.Submitted = true
		_ = m.cancelPromptLocked()
		return out, fmt.Errorf("payload write failed: %w", err)
	}
	out.Submitted = true

	res, rerr := m.readResponseCoreLocked(replyTimeout, readMode{lineAnchored: true, maxBytes: gsmReadMaxBytes})
	out.Response = res.Response
	out.Terminal = res.Terminal
	if rerr != nil {
		_ = m.cancelPromptLocked()
		return out, rerr
	}
	if res.Terminal == "" {
		// Read ended on the deadline with no result code. The submission
		// already happened, so this is the genuinely unknowable case;
		// all we can still do is make the line safe for the next caller.
		return out, m.ensureCommandModeLocked()
	}
	return out, nil
}

// awaitPromptLocked reads until the bare "> " prompt appears, a complete
// result line ends the command, or the deadline expires. The prompt is
// matched on the raw byte stream rather than line-anchored because it is
// NOT a line: the device emits "\r\n> " and then waits, with no
// terminator, so a line-oriented reader would sit there until timeout
// with the prompt already on screen. Caller must hold mutex.
func (m *Modem) awaitPromptLocked(timeout time.Duration) (prompted bool, terminal string, err error) {
	deadline := time.Now().Add(timeout)
	var buf []byte
	chunk := make([]byte, 64)
	cursor := 0

	defer func() {
		_ = m.port.SetReadTimeout(int(m.config.ReadTimeout.Milliseconds()))
	}()
	_ = m.port.SetReadTimeout(50)

	for time.Now().Before(deadline) {
		n, rerr := m.port.Read(chunk)
		if n > 0 {
			m.debugLogRX(chunk[:n])
			buf = append(buf, chunk[:n]...)

			for {
				idx := indexAnyLineEnd(buf[cursor:])
				if idx < 0 {
					break
				}
				candidate := strings.TrimSpace(string(buf[cursor : cursor+idx]))
				cursor += idx + 1
				if t := terminalResultLine(candidate); t != "" {
					return false, t, nil
				}
			}
			// Scan the unterminated tail for the prompt itself.
			if strings.Contains(string(buf[cursor:]), ">") {
				return true, "", nil
			}
			if len(buf) >= gsmReadMaxBytes {
				return false, "", nil
			}
			continue
		}
		if rerr != nil {
			errStr := rerr.Error()
			if strings.Contains(errStr, "closed") || strings.Contains(errStr, "denied") ||
				strings.Contains(errStr, "no such") || strings.Contains(errStr, "not open") {
				return false, "", fmt.Errorf("port error: %w", rerr)
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false, "", nil
}

// cancelPromptLocked writes ESC to abandon a "> " prompt and then proves
// the line is usable. Caller must hold mutex.
func (m *Modem) cancelPromptLocked() error {
	if err := m.writeLocked([]byte{escapeByte}); err != nil {
		return fmt.Errorf("prompt cancel write failed: %w", err)
	}
	// Give the device a moment to answer the ESC before probing; the
	// probe resets the input buffer, so a same-instant AT would race the
	// modem's own OK.
	time.Sleep(200 * time.Millisecond)
	return m.ensureCommandModeLocked()
}

// ensureCommandModeLocked is EnsureCommandMode's body without the lock,
// so the paths in this file — which already hold the mutex for the whole
// prompt transaction — can recover without dropping it and letting
// another caller in at a half-finished prompt. Caller must hold mutex.
func (m *Modem) ensureCommandModeLocked() error {
	if m.port == nil {
		return errors.New("modem not open")
	}
	if m.inDataMode {
		return nil
	}
	if m.inCommandModeLocked() {
		return nil
	}
	if !resync(m.statsTuning(), m.statsIOLocked(), m.debugLog) {
		return fmt.Errorf("%w (line %s)", ErrStatsResyncFailed, m.debugPrefix())
	}
	return nil
}
