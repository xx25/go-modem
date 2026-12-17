package modem

// AT command transactions: the command-mode send/receive layer — SendAT and
// its pagination-aware sibling, the locked senders they share, the polled
// response reader (one folded core serving both the plain and the
// pagination-handling variant), response line-ending normalisation, the
// pagination-prompt detector, and the post-hangup response drain.

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// SendAT sends an AT command and waits for response.
// This should only be called when modem is in command mode.
func (m *Modem) SendAT(cmd string, timeout time.Duration) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.port == nil {
		return "", errors.New("modem not open")
	}
	if m.inDataMode {
		return "", errors.New("modem in data mode, cannot send AT commands")
	}

	resp, err := m.sendATLocked(cmd, timeout)
	// A command that elicits CONNECT (e.g. an operator-issued ATD typed
	// at an AT console) leaves the modem off-hook in data mode.
	// Dial/Answer set inDataMode themselves; the raw SendAT path must too,
	// so a later Hangup actually tears the call down instead of treating
	// the line as still in command mode.
	if err == nil && IsConnectResponse(resp) {
		m.enterDataModeLocked()
	}
	return resp, err
}

// enterDataModeLocked records that the line went off-hook into a live call.
// Besides the existing inDataMode bookkeeping it arms callPending, which is
// what makes the post-call statistics capture fire exactly once per CALL
// rather than once per use of the line — a maintenance session that only
// ran `AT` has no call to report on, while an operator's `ATDT…` does.
// Caller must hold mutex.
func (m *Modem) enterDataModeLocked() {
	m.inDataMode = true
	m.callPending = true
	m.keepEarlyData(nil)
}

// GetLineStats sends the configured line stats command and returns raw response.
func (m *Modem) GetLineStats() (string, error) {
	cmd := strings.TrimSpace(m.config.LineStatsCommand)
	if cmd == "" {
		cmd = ATLineStats
	}

	// Small delay after hangup for modem to stabilize.
	time.Sleep(500 * time.Millisecond)

	resp, err := m.SendAT(cmd, m.config.ATCommandTimeout)
	if err != nil {
		return "", err
	}
	if failed, reason := IsFailureResponse(resp); failed {
		return "", fmt.Errorf("line stats command failed: %s", reason)
	}
	return resp, nil
}

// sendATLocked sends an AT command (caller must hold mutex)
func (m *Modem) sendATLocked(cmd string, timeout time.Duration) (string, error) {
	if m.config.Debug {
		fmt.Fprintf(m.config.DebugWriter, "[%s] [%s] MODEM  sendAT: cmd=%q timeout=%v\n", debugTimestamp(), m.debugPrefix(), cmd, timeout)
	}
	// Flush input/output buffers before sending
	_ = m.port.ResetInputBuffer()
	_ = m.port.ResetOutputBuffer()

	m.debugLogStatus("before TX")

	// Write command with CR
	if err := m.writeLocked([]byte(cmd + "\r")); err != nil {
		return "", fmt.Errorf("write failed: %w", err)
	}

	// Small delay for modem to process and respond
	time.Sleep(100 * time.Millisecond)

	// Read response until we get OK, ERROR, or a terminal result
	return m.readResponseLocked(timeout)
}

// readMode selects the read loop's behaviour. The zero value is the
// historical plain AT read: substring terminal detection, no paging.
type readMode struct {
	// paginate makes the loop answer a pagination prompt
	// (findPaginationPrompt) with pageKey as soon as it appears.
	paginate bool
	// idleContinue > 0 additionally sends pageKey after that much silence
	// with no terminal result. Needed because plenty of modems page
	// SILENTLY — they emit a screen and simply stop, with no prompt to
	// match. 0 disables the fallback.
	idleContinue time.Duration
	// pageKey is written to continue a paged dump. Empty ⇒ a single space.
	pageKey string
	// lineAnchored switches terminal detection from "the buffer CONTAINS
	// OK/ERROR" to "some complete line IS OK/ERROR". Mandatory for stats
	// dumps: a Motorola Codex 3266 AT*ST0 dump contains the line
	// "ERROR PROBABILITY     10 %", which the substring form reports as a
	// failed command halfway through the capture.
	lineAnchored bool
	// maxBytes / maxPages bound a runaway dump. 0 = unbounded.
	maxBytes int
	maxPages int
}

// readOutcome is what the read loop observed. Terminal is the result code
// that ended the read ("OK", "ERROR", "CONNECT", …) or "" when the read
// ended on a timeout or a cap instead.
type readOutcome struct {
	Response  string
	Terminal  string
	Pages     int
	Truncated bool
}

// readResponseLocked reads modem response until terminal result or timeout.
// Uses short polling intervals to avoid blocking on slow serial reads.
func (m *Modem) readResponseLocked(timeout time.Duration) (string, error) {
	out, err := m.readResponseCoreLocked(timeout, readMode{})
	return out.Response, err
}

// readResponseCoreLocked is the ONE read loop behind every command-mode
// response read — the plain one, the pagination-handling one, and the
// post-call statistics capture. They were once ~95%-identical copies; the
// deltas now live in readMode rather than in forked bodies, because a
// fourth hand-rolled copy is exactly how the terminal-detection and
// prompt-scanning bugs fixed here got to differ between siblings in the
// first place. Caller must hold mutex.
func (m *Modem) readResponseCoreLocked(timeout time.Duration, mode readMode) (readOutcome, error) {
	deadline := time.Now().Add(timeout)
	var response []byte
	buf := make([]byte, 64) // Small buffer for quick reads
	out := readOutcome{}

	// promptScanned is how far into the response the prompt scanner has
	// already consumed. Scanning only the UNCONSUMED TAIL is load-bearing:
	// strings.Index always returns the LEFTMOST match, so an absolute
	// "position of the last handled prompt" can never advance past the
	// first occurrence of a byte-identical repeated prompt — a 9-page dump
	// whose every page ends in the same "Hit any key to continue" would
	// page exactly once and then fall back to the idle timer.
	promptScanned := 0
	// lineCursor is the start of the last (possibly incomplete) line, so
	// line-anchored terminal detection only ever examines complete lines.
	lineCursor := 0
	pageKey := mode.pageKey
	if pageKey == "" {
		pageKey = " "
	}

	// Use short read timeout for polling (50ms for fast responsiveness)
	const defaultPollTimeout = 50 // milliseconds

	// Restore original read timeout when done
	defer func() {
		_ = m.port.SetReadTimeout(int(m.config.ReadTimeout.Milliseconds()))
	}()

	// Set initial poll timeout
	currentTimeout := defaultPollTimeout
	_ = m.port.SetReadTimeout(currentTimeout)

	// terminalOf reports the result code the accumulated response ended on,
	// or "" if it has not terminated yet. Advances lineCursor in the
	// line-anchored mode.
	terminalOf := func() string {
		if !mode.lineAnchored {
			resp := string(response)
			// The 27.007 extended errors are checked FIRST and can veto
			// the whole decision: "+CMS ERROR: 302" contains the
			// substring ERROR, so IsFailureResponse below would declare
			// the read finished as soon as those five bytes landed and
			// discard the reason code that follows. pending means the
			// prefix is here but its line has not ended — the one case
			// where more bytes are worth waiting for.
			if t, pending := extendedErrorTerminal(resp); pending {
				return ""
			} else if t != "" {
				return t
			}
			if IsSuccessResponse(resp) {
				return ResponseOK
			}
			if IsConnectResponse(resp) {
				return ResponseConnect
			}
			if failed, reason := IsFailureResponse(resp); failed {
				return reason
			}
			return ""
		}
		found := ""
		for {
			idx := indexAnyLineEnd(response[lineCursor:])
			if idx < 0 {
				break
			}
			line := strings.TrimSpace(string(response[lineCursor : lineCursor+idx]))
			lineCursor += idx + 1
			if t := terminalResultLine(line); t != "" {
				found = t
			}
		}
		return found
	}

	lastRX := time.Now()
	for time.Now().Before(deadline) {
		// Adjust timeout if remaining time is less than poll timeout
		remaining := time.Until(deadline)
		if remaining < time.Duration(defaultPollTimeout)*time.Millisecond {
			newTimeout := max(int(remaining.Milliseconds()), 10) // minimum 10ms
			if newTimeout != currentTimeout {
				currentTimeout = newTimeout
				_ = m.port.SetReadTimeout(currentTimeout)
			}
		}

		// Read directly from port (bypass bufio to avoid 4KB buffer fill wait)
		n, err := m.port.Read(buf)
		if n > 0 {
			m.debugLogRX(buf[:n])
			response = append(response, buf[:n]...)
			lastRX = time.Now()

			// Check for terminal responses
			if t := terminalOf(); t != "" {
				m.debugLogStatus("after RX (terminal)")
				out.Response = normalizeResponseLineEndings(string(response))
				out.Terminal = t
				return out, nil
			}

			// Check for a pagination prompt in the not-yet-scanned tail.
			if mode.paginate {
				for {
					pos, length := findPaginationPrompt(string(response[promptScanned:]))
					if pos < 0 {
						break
					}
					promptScanned += pos + length
					if mode.maxPages > 0 && out.Pages >= mode.maxPages {
						out.Truncated = true
						break
					}
					m.debugLog("detected pagination prompt, sending %q to continue", pageKey)
					out.Pages++
					if werr := m.writeLocked([]byte(pageKey)); werr != nil {
						m.debugLog("failed to send pagination continue: %v", werr)
					}
					// Small delay for modem to process
					time.Sleep(50 * time.Millisecond)
					lastRX = time.Now()
				}
			}

			if mode.maxBytes > 0 && len(response) >= mode.maxBytes {
				out.Truncated = true
			}
			if out.Truncated {
				out.Response = normalizeResponseLineEndings(string(response))
				return out, nil
			}
		}

		if err != nil {
			// Check for fatal errors (not just timeout)
			errStr := err.Error()
			if strings.Contains(errStr, "closed") || strings.Contains(errStr, "denied") ||
				strings.Contains(errStr, "no such") || strings.Contains(errStr, "not open") {
				m.debugLogStatus("after RX (fatal error)")
				return out, fmt.Errorf("port error: %w", err)
			}

			// On timeout error, check if we have a complete response
			if len(response) > 0 {
				if t := terminalOf(); t != "" {
					m.debugLogStatus("after RX (terminal)")
					out.Response = normalizeResponseLineEndings(string(response))
					out.Terminal = t
					return out, nil
				}
			}
			// Timeout with no/incomplete data - continue polling
		}

		// Silent pager fallback: the modem stopped mid-document without
		// printing anything we recognise as a prompt. Nudge it.
		if mode.idleContinue > 0 && time.Since(lastRX) >= mode.idleContinue && len(response) > 0 {
			if mode.maxPages > 0 && out.Pages >= mode.maxPages {
				out.Truncated = true
				out.Response = normalizeResponseLineEndings(string(response))
				return out, nil
			}
			m.debugLog("stats: idle %v with no terminal, sending %q to continue", mode.idleContinue, pageKey)
			out.Pages++
			if werr := m.writeLocked([]byte(pageKey)); werr != nil {
				m.debugLog("failed to send idle continue: %v", werr)
			}
			lastRX = time.Now()
			continue
		}

		if n == 0 && err == nil {
			// No data available, brief pause before next poll
			time.Sleep(10 * time.Millisecond)
		}
	}

	m.debugLogStatus("after RX (timeout)")
	if len(response) > 0 {
		out.Response = normalizeResponseLineEndings(string(response))
		return out, nil
	}
	return out, fmt.Errorf("timeout waiting for response")
}

// indexAnyLineEnd returns the index of the first CR or LF in b, or -1.
func indexAnyLineEnd(b []byte) int {
	for i, c := range b {
		if c == '\r' || c == '\n' {
			return i
		}
	}
	return -1
}

// terminalResultLine reports the AT result code a COMPLETE response line
// represents, or "" when the line is ordinary output. Line-anchored by
// construction — see readMode.lineAnchored for why a substring test is
// wrong for statistics dumps.
func terminalResultLine(line string) string {
	// 27.007 extended errors carry their reason code in the same line, so
	// they are matched by PREFIX and returned whole. The exact-match
	// switch below cannot see them at all, which is why a GSM error used
	// to burn a full read timeout in every line-anchored read.
	if t, ok := IsExtendedErrorLine(line); ok {
		return t
	}
	switch strings.ToUpper(line) {
	case ResponseOK:
		return ResponseOK
	case ResponseError:
		return ResponseError
	case ResponseNoCarrier:
		return ResponseNoCarrier
	case ResponseBusy:
		return ResponseBusy
	case ResponseNoDialtone:
		return ResponseNoDialtone
	case ResponseNoAnswer:
		return ResponseNoAnswer
	}
	return ""
}

// writeLocked writes to the port under a bounded write timeout. Every
// command-mode write goes through here: the serial library blocks in
// Write INDEFINITELY unless a write timeout was set, so a modem that
// stops asserting CTS would otherwise wedge the modem mutex — and with it
// whoever holds the line — with no way out but a process restart. The data path
// already takes this precaution (conn.go writeChunked); command mode must
// too. Caller must hold mutex.
func (m *Modem) writeLocked(b []byte) error {
	_ = m.port.SetWriteTimeout(commandWriteTimeoutMs)
	m.debugLogTX(b)
	_, err := m.port.Write(b)
	return err
}

// commandWriteTimeoutMs bounds a single command-mode write. Generous
// relative to the data path's per-attempt budget (a stalled AT write is not
// on a throughput-critical path) but finite, which is the whole point.
const commandWriteTimeoutMs = 2000

func normalizeResponseLineEndings(response string) string {
	if !strings.Contains(response, "\r") {
		return response
	}
	response = strings.ReplaceAll(response, "\r\n", "\n")
	response = strings.ReplaceAll(response, "\r", "\n")
	return response
}

// SendATWithPagination sends an AT command and handles paginated responses.
// Some modems (e.g., MT5634ZBA with ATI11) show multi-page output and wait
// for a keypress at "Press any key to continue" prompts before showing more.
// This method detects such prompts and sends a space to continue.
func (m *Modem) SendATWithPagination(cmd string, timeout time.Duration) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.port == nil {
		return "", errors.New("modem not open")
	}
	if m.inDataMode {
		return "", errors.New("modem in data mode, cannot send AT commands")
	}

	return m.sendATWithPaginationLocked(cmd, timeout)
}

// sendATWithPaginationLocked sends AT command handling pagination (caller must hold mutex)
func (m *Modem) sendATWithPaginationLocked(cmd string, timeout time.Duration) (string, error) {
	if m.config.Debug {
		fmt.Fprintf(m.config.DebugWriter, "[%s] [%s] MODEM  sendATWithPagination: cmd=%q timeout=%v\n", debugTimestamp(), m.debugPrefix(), cmd, timeout)
	}

	// Flush input/output buffers before sending
	_ = m.port.ResetInputBuffer()
	_ = m.port.ResetOutputBuffer()

	m.debugLogStatus("before TX")

	// Write command with CR
	if err := m.writeLocked([]byte(cmd + "\r")); err != nil {
		return "", fmt.Errorf("write failed: %w", err)
	}

	// Small delay for modem to process and respond
	time.Sleep(100 * time.Millisecond)

	// Read response with pagination handling
	return m.readResponseWithPaginationLocked(timeout)
}

// readResponseWithPaginationLocked reads modem response, handling pagination prompts.
func (m *Modem) readResponseWithPaginationLocked(timeout time.Duration) (string, error) {
	out, err := m.readResponseCoreLocked(timeout, readMode{paginate: true})
	return out.Response, err
}

// paginationPrompts are the "the screen is full, hit something" prompts we
// answer with the page key. Substrings, matched case-insensitively.
//
// The list is deliberately keyed on the invariant part of each vendor's
// wording, not the whole sentence: Multi-Tech says "Press any key to
// continue; ESC to quit." while a Motorola Codex 3266 says "Hit any key to
// continue  ( Q to QUIT )" — the trailing clause differs per vendor and per
// firmware, and matching it is how the Motorola went undetected.
var paginationPrompts = []string{
	"press any key",
	"hit any key",
	"strike any key",
	"-- more --",
	"--more--",
}

// findPaginationPrompt returns the offset and length of the FIRST pagination
// prompt in response, or (-1, 0). Callers scan only the not-yet-consumed
// tail and advance past the returned match; see readResponseCoreLocked's
// promptScanned for why an absolute position cannot work.
func findPaginationPrompt(response string) (int, int) {
	lower := strings.ToLower(response)
	best, bestLen := -1, 0
	for _, p := range paginationPrompts {
		if pos := strings.Index(lower, p); pos >= 0 && (best < 0 || pos < best) {
			best, bestLen = pos, len(p)
		}
	}
	return best, bestLen
}

// DrainPendingResponse reads and discards any pending modem output.
// Waits up to timeout for data, returns what was received.
// Useful after hangup to consume NO CARRIER before sending new commands.
func (m *Modem) DrainPendingResponse(timeout time.Duration) string {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.port == nil {
		return ""
	}

	var response []byte
	buf := make([]byte, 256)
	deadline := time.Now().Add(timeout)
	silenceStart := time.Now()
	const silenceTimeout = 200 * time.Millisecond // Stop after 200ms of silence

	_ = m.port.SetReadTimeout(50) // 50ms read chunks

	for time.Now().Before(deadline) {
		n, _ := m.port.Read(buf)
		if n > 0 {
			if m.config.Debug {
				m.debugLogRX(buf[:n])
			}
			response = append(response, buf[:n]...)
			silenceStart = time.Now() // Reset silence timer

			// Check for terminal responses
			resp := string(response)
			if strings.Contains(resp, "NO CARRIER") ||
				strings.Contains(resp, "OK") ||
				strings.Contains(resp, "ERROR") {
				break
			}
		} else {
			// No data - check silence timeout
			if time.Since(silenceStart) > silenceTimeout {
				break
			}
		}
	}

	// Restore default read timeout
	_ = m.port.SetReadTimeout(int(m.config.ReadTimeout.Milliseconds()))

	return string(response)
}
