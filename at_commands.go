// Package modem drives a Hayes-compatible modem on a serial port: it opens
// and initialises the line, dials, answers, hangs up, and hands the caller
// a net.Conn for the data phase of a call.
package modem

import (
	"strconv"
	"strings"
	"unicode"
)

// Common AT commands
const (
	ATZ         = "ATZ"    // Reset to profile 0
	ATI         = "ATI"    // Modem identification
	ATI3        = "ATI3"   // Detailed modem identification
	ATDT        = "ATDT"   // Dial tone
	ATDP        = "ATDP"   // Dial pulse
	ATD         = "ATD"    // Dial (mode depends on modem settings)
	ATA         = "ATA"    // Answer incoming call
	ATH         = "ATH"    // Hangup
	ATH0        = "ATH0"   // Hangup (explicit)
	ATO         = "ATO"    // Return to online mode
	ATE0        = "ATE0"   // Echo off
	ATE1        = "ATE1"   // Echo on
	ATQ0        = "ATQ0"   // Result codes on
	ATV1        = "ATV1"   // Verbose result codes
	ATX4        = "ATX4"   // Extended result codes (BUSY, NO DIALTONE, etc.)
	ATS0        = "ATS0=0" // Auto-answer off
	ATLineStats = "AT&V1"  // Line quality statistics

	ATCarrierDCD   = "&C1" // DCD follows remote carrier
	ATDTRHangup    = "&D2" // DTR drop hangs up
	ATHardwareFlow = "&K3" // Modem-side RTS/CTS flow control
	ATNoFlow       = "&K0" // Modem-side flow control disabled
)

// Escape sequence for returning to command mode from data mode
const (
	EscapeSequence  = "+++"
	EscapeGuardTime = 1000 // milliseconds
)

// Response codes from modem
const (
	ResponseOK         = "OK"
	ResponseConnect    = "CONNECT"
	ResponseRing       = "RING"
	ResponseNoCarrier  = "NO CARRIER"
	ResponseError      = "ERROR"
	ResponseNoDialtone = "NO DIALTONE"
	ResponseBusy       = "BUSY"
	ResponseNoAnswer   = "NO ANSWER"
	ResponseRinging    = "RINGING"
)

// 3GPP TS 27.007 extended error result codes. A GSM device does NOT
// answer a failed command with the Hayes "ERROR" — it answers
// "+CME ERROR: 3" (equipment) or "+CMS ERROR: 302" (message service),
// where the number IS the diagnosis: 302 is "operation not allowed",
// 321 "invalid memory index", 322 "memory full". Losing it turns every
// distinguishable GSM failure into one indistinguishable one.
//
// Both readers got these wrong before they were named here, and in
// opposite directions:
//
//   - the SUBSTRING reader (IsFailureResponse) matches on the bare word
//     ERROR, so it declares the response terminal the instant the bytes
//     "+CMS ERROR" have arrived — BEFORE the ": 302" that follows. The
//     reason code is left in the port buffer and surfaces at the head of
//     the NEXT command's output (measured three times on a Wavecom
//     Q2403A; sendATLocked's ResetInputBuffer is what stops it being
//     mis-attributed, so the damage is a lost diagnosis, not corruption);
//   - the LINE-ANCHORED reader (terminalResultLine) compares the whole
//     line for equality, so "+CMS ERROR: 302" is not terminal AT ALL and
//     every GSM error burns a full read timeout.
//
// The fix for both is the same and lives in the readers: recognise the
// PREFIX, and do not declare the read finished until the line carrying
// it has ended.
const (
	ResponseCMEError = "+CME ERROR:"
	ResponseCMSError = "+CMS ERROR:"
)

// extendedErrorScanPrefixes are the same two prefixes WITHOUT their
// colon, and the missing colon is load-bearing rather than sloppy.
//
// Detection has to fire on the bytes "+CMS ERROR" — before the colon
// arrives — because the substring reader's fallback matches the bare
// word ERROR, which those bytes already contain. Requiring the colon
// first would leave a window in which the fallback wins, declares the
// read finished, and discards the reason code: precisely the bug.
var extendedErrorScanPrefixes = [2]string{
	strings.TrimSuffix(ResponseCMEError, ":"),
	strings.TrimSuffix(ResponseCMSError, ":"),
}

// IsExtendedErrorLine reports whether a COMPLETE response line is a
// 27.007 extended error, returning the line trimmed. The whole line is
// the result code here — "+CMS ERROR: 322" rather than "ERROR" — because
// the numeric reason is the only part with diagnostic value.
func IsExtendedErrorLine(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	upper := strings.ToUpper(trimmed)
	for _, p := range extendedErrorScanPrefixes {
		if strings.HasPrefix(upper, p) {
			return trimmed, true
		}
	}
	return "", false
}

// extendedErrorTerminal scans an in-progress response buffer for a 27.007
// extended error and reports what the reader should do about it.
//
// The three-way answer is the point. A plain "found it" boolean cannot
// express the state that made this function necessary — the prefix has
// arrived but its reason code has not — and a reader that treats that
// state as terminal throws the reason away.
//
//	terminal != ""            a complete extended-error line, reason included
//	terminal == "", pending   the prefix is here, the line has not ended: KEEP READING
//	terminal == "", !pending  no extended error in this buffer
func extendedErrorTerminal(response string) (terminal string, pending bool) {
	upper := strings.ToUpper(response)
	idx := -1
	for _, p := range extendedErrorScanPrefixes {
		if at := strings.Index(upper, p); at >= 0 && (idx < 0 || at < idx) {
			idx = at
		}
	}
	if idx < 0 {
		return "", false
	}
	rest := response[idx:]
	end := indexAnyLineEnd([]byte(rest))
	if end < 0 {
		// The reason code is still on the wire. Reporting terminal here
		// is precisely the bug this function exists to prevent.
		return "", true
	}
	return strings.TrimSpace(rest[:end]), false
}

// ModemInfo contains modem identification from ATI response
type ModemInfo struct {
	Manufacturer string // e.g., "USRobotics", "ZyXEL", "Hayes"
	Model        string // e.g., "Courier", "U-1496"
	Firmware     string // Firmware version if available
	RawResponse  string // Full ATI response for debugging
}

// ConnectInfo contains parsed CONNECT string information
type ConnectInfo struct {
	Speed    int    // Line speed - min(TX,RX) if available, else first number
	SpeedTX  int    // Explicit TX speed (0 if not reported)
	SpeedRX  int    // Explicit RX speed (0 if not reported)
	Protocol string // Protocol info (e.g., "V34/LAPM/V42BIS")
}

// ParseConnectInfo extracts detailed connection info from CONNECT response.
// Handles various modem formats including explicit TX/RX speeds.
// Examples:
//   - "CONNECT 33600" -> Speed=33600
//   - "CONNECT 33600/ARQ/V34/LAPM" -> Speed=33600, Protocol="ARQ/V34/LAPM"
//   - "CONNECT 115200/V34/LAPM/V42B/31200:TX/28800:RX" -> Speed=28800, TX=31200, RX=28800
func ParseConnectInfo(response string) ConnectInfo {
	var info ConnectInfo

	// Find the CONNECT line
	lines := strings.Split(response, "\n")
	var connectLine string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(strings.ToUpper(line), "CONNECT") {
			connectLine = line
			break
		}
	}
	// Try \r as separator if not found
	if connectLine == "" {
		lines = strings.Split(response, "\r")
		for _, line := range lines {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(strings.ToUpper(line), "CONNECT") {
				connectLine = line
				break
			}
		}
	}

	if connectLine == "" {
		return info
	}

	// Remove "CONNECT" prefix
	upper := strings.ToUpper(connectLine)
	idx := strings.Index(upper, "CONNECT")
	if idx < 0 {
		return info
	}
	tail := strings.TrimSpace(connectLine[idx+len("CONNECT"):])

	// Split into tokens by / and whitespace
	tokens := strings.FieldsFunc(tail, func(r rune) bool {
		return r == '/' || r == ' ' || r == '\t'
	})

	// Pass 1: Look for explicit TX/RX speeds (e.g., "31200:TX" or "TX:31200")
	var protocolParts []string
	for _, t := range tokens {
		upperT := strings.ToUpper(t)

		if strings.Contains(t, ":") {
			parts := strings.SplitN(t, ":", 2)
			if len(parts) == 2 {
				// Format: "31200:TX" or "31200:RX"
				if isDigits(parts[0]) && (strings.ToUpper(parts[1]) == "TX" || strings.ToUpper(parts[1]) == "RX") {
					v, _ := strconv.Atoi(parts[0])
					if strings.ToUpper(parts[1]) == "TX" {
						info.SpeedTX = v
					} else {
						info.SpeedRX = v
					}
					continue
				}
				// Format: "TX:31200" or "RX:31200"
				if isDigits(parts[1]) && (strings.ToUpper(parts[0]) == "TX" || strings.ToUpper(parts[0]) == "RX") {
					v, _ := strconv.Atoi(parts[1])
					if strings.ToUpper(parts[0]) == "TX" {
						info.SpeedTX = v
					} else {
						info.SpeedRX = v
					}
					continue
				}
			}
		}

		// Not a TX/RX token - might be protocol info or speed
		if !strings.Contains(upperT, "TX") && !strings.Contains(upperT, "RX") {
			protocolParts = append(protocolParts, t)
		}
	}

	// Calculate line speed
	if info.SpeedTX > 0 && info.SpeedRX > 0 {
		// Use minimum of TX/RX (conservative)
		if info.SpeedTX < info.SpeedRX {
			info.Speed = info.SpeedTX
		} else {
			info.Speed = info.SpeedRX
		}
	} else if info.SpeedTX > 0 {
		info.Speed = info.SpeedTX
	} else if info.SpeedRX > 0 {
		info.Speed = info.SpeedRX
	} else {
		// Pass 2: First pure numeric token is the speed
		for _, t := range protocolParts {
			if isDigits(t) {
				info.Speed, _ = strconv.Atoi(t)
				break
			}
		}
	}

	// Build protocol string (exclude the first numeric token which is DTE speed)
	var protoTokens []string
	skippedFirst := false
	for _, t := range protocolParts {
		if !skippedFirst && isDigits(t) {
			skippedFirst = true
			continue
		}
		protoTokens = append(protoTokens, t)
	}
	info.Protocol = strings.Join(protoTokens, "/")

	return info
}

// isDigits returns true if s contains only digits
func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// ParseModemInfo extracts modem information from ATI response
func ParseModemInfo(response string) *ModemInfo {
	info := &ModemInfo{
		RawResponse: response,
	}

	lines := strings.Split(response, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || line == "OK" {
			continue
		}

		lineLower := strings.ToLower(line)

		// Try to identify manufacturer
		switch {
		case strings.Contains(lineLower, "usrobotics") || strings.Contains(lineLower, "usr"):
			info.Manufacturer = "USRobotics"
		case strings.Contains(lineLower, "zyxel"):
			info.Manufacturer = "ZyXEL"
		case strings.Contains(lineLower, "hayes"):
			info.Manufacturer = "Hayes"
		case strings.Contains(lineLower, "motorola"):
			info.Manufacturer = "Motorola"
		case strings.Contains(lineLower, "lucent"):
			info.Manufacturer = "Lucent"
		case strings.Contains(lineLower, "conexant"):
			info.Manufacturer = "Conexant"
		case strings.Contains(lineLower, "rockwell"):
			info.Manufacturer = "Rockwell"
		}

		// Look for model info
		if strings.Contains(lineLower, "courier") {
			info.Model = "Courier"
		} else if strings.Contains(lineLower, "sportster") {
			info.Model = "Sportster"
		} else if strings.Contains(lineLower, "u-1496") || strings.Contains(lineLower, "u1496") {
			info.Model = "U-1496"
		}

		// Look for version/firmware info
		if strings.Contains(lineLower, "version") || strings.Contains(lineLower, "ver") {
			if info.Firmware == "" {
				info.Firmware = line
			}
		}
	}

	// If we couldn't identify anything, use the first non-empty line as model
	if info.Model == "" && info.Manufacturer == "" {
		for _, line := range lines {
			line = strings.TrimSpace(line)
			if line != "" && line != "OK" {
				info.Model = line
				break
			}
		}
	}

	return info
}

// IsSuccessResponse checks if response indicates success
func IsSuccessResponse(response string) bool {
	return strings.Contains(response, ResponseOK)
}

// IsConnectResponse checks if response indicates connection
func IsConnectResponse(response string) bool {
	return connectLineAt(response) >= 0
}

// connectLineAt returns where a CONNECT result line starts, or -1. Only a line
// of its own counts: the word also ends DISCONNECT in call reports, and starts
// CONNECTING.
func connectLineAt(response string) int {
	for at := 0; at < len(response); {
		end := strings.IndexAny(response[at:], "\r\n")
		if end < 0 {
			end = len(response)
		} else {
			end += at
		}
		line := strings.TrimLeft(response[at:end], " \t")
		if rest, ok := strings.CutPrefix(line, ResponseConnect); ok &&
			(rest == "" || !unicode.IsLetter(rune(rest[0]))) {
			return end - len(line)
		}
		at = end + 1
	}
	return -1
}

// IsFailureResponse checks if response indicates dial failure
func IsFailureResponse(response string) (bool, string) {
	failures := []string{
		ResponseNoCarrier,
		ResponseBusy,
		ResponseNoAnswer,
		ResponseNoDialtone,
		ResponseError,
	}

	for _, failure := range failures {
		if strings.Contains(response, failure) {
			return true, failure
		}
	}
	return false, ""
}

// FormatPhoneNumber cleans phone number for dialing.
// Removes all characters except digits, +, *, #, and , (pause).
//
// NB: this strips letters, so it MANGLES an international-access dial
// string such as "8W10W495..." into "810495...". The outbound dial path
// must use FormatDialString instead — FormatPhoneNumber stays for plain
// number canonicalisation where no Hayes modifier is present.
func FormatPhoneNumber(phone string) string {
	var result strings.Builder
	for _, ch := range phone {
		switch {
		case ch >= '0' && ch <= '9':
			result.WriteRune(ch)
		case ch == '+' || ch == '*' || ch == '#' || ch == ',':
			result.WriteRune(ch)
			// Skip spaces, dashes, parentheses, etc.
		}
	}
	return result.String()
}

// FormatDialString cleans a dial string for an ATDT/ATDP command while
// PRESERVING the Hayes dial modifiers a localised international number
// needs and FormatPhoneNumber would strip:
//
//	,  pause                 W / w  wait for dial tone
//	@      wait for quiet answer    !  hook flash (transfer)
//	;      return to command mode
//
// plus the DTMF tone characters * and # and a leading +. Spaces, dashes
// and parentheses are removed. The function is idempotent, so applying
// it twice (a caller may clean the string before Modem.Dial does again)
// is safe. Use this — NOT FormatPhoneNumber — on the outbound dial path,
// otherwise a string like "8W10W495..." re-mangles to "810495...".
func FormatDialString(s string) string {
	var result strings.Builder
	for _, ch := range s {
		switch {
		case ch >= '0' && ch <= '9':
			result.WriteRune(ch)
		case ch == '+' || ch == '*' || ch == '#' || ch == ',' ||
			ch == ';' || ch == '!' || ch == '@' ||
			ch == 'W' || ch == 'w':
			result.WriteRune(ch)
			// Skip spaces, dashes, parentheses, etc.
		}
	}
	return result.String()
}
