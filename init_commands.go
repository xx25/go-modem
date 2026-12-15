package modem

// Modem initialisation: the managed default sequence, the single
// per-step executor BOTH sequence kinds run through (one runner, two
// policies), the shared step validator, and the
// RS232-safety lint that warns when an operator-supplied init sequence
// could leave the carrier/DTR control-line discipline (&C/&D) unsafe.

import (
	"errors"
	"fmt"
	"strings"
)

// initModem sends the initialization sequence to the modem. A
// non-empty operator sequence (Config.InitCommands) is sent verbatim
// under the operator policy (tolerant middles, fail-closed final); an
// empty one runs the managed default under its stricter historical
// policy.
func (m *Modem) initModem() error {
	// Flush any pending data
	_ = m.port.ResetInputBuffer()
	_ = m.port.ResetOutputBuffer()

	send := func(cmd string) (string, error) {
		return m.sendATLocked(cmd, m.config.ATCommandTimeout)
	}
	if len(m.config.InitCommands) > 0 {
		m.warnUnsafeInitCommandsLocked()
		return runInitCommands(m.config.InitCommands, m.operatorInitPolicy(), send, m.debugLog)
	}
	return runInitCommands(DefaultInitSequence(m.config.FlowControl), m.managedInitPolicy(), send, m.debugLog)
}

const (
	defaultInitStepReset = iota
	defaultInitStepEchoOff
	defaultInitStepVerbose
	defaultInitStepControlLines
	defaultInitStepFlow
	defaultInitStepExtended
	defaultInitStepAutoAnswer
)

// DefaultInitSequence renders the managed default init sequence for a
// host-side flow-control discipline: reset, echo off, verbose result
// codes, carrier/DTR discipline, modem-side flow control, extended
// result codes, auto-answer off. This is what an EMPTY init sequence
// means; it is exported so a front end can show it and the fallback is
// never invisible. Deliberately does NOT mute the speaker — silence
// belongs in an operator sequence's ATM0 tail.
func DefaultInitSequence(flow FlowControl) []string {
	flowCmd := ATHardwareFlow
	if flow == FlowNone {
		flowCmd = ATNoFlow
	}
	return []string{
		ATZ,
		ATE0,
		ATV1,
		"AT" + ATCarrierDCD + ATDTRHangup,
		"AT" + flowCmd,
		ATX4,
		ATS0,
	}
}

func defaultInitCommandRequiresOK(step int) bool {
	switch step {
	case defaultInitStepReset, defaultInitStepEchoOff, defaultInitStepControlLines:
		return true
	default:
		return false
	}
}

// ErrBadATCommand means an AT command failed input validation: empty, or
// containing control characters (more than one line).
var ErrBadATCommand = errors.New("modem: invalid AT command")

// ValidateInitStep reports whether cmd is a valid single init/AT step:
// non-empty after trimming and free of C0 control characters and DEL —
// one command per step, so an embedded CR/LF can't smuggle a second
// line past the OK-gate or an audit log. Every place that accepts an AT
// command from an operator should share this one check rather than keep
// a parallel copy.
func ValidateInitStep(cmd string) error {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return fmt.Errorf("%w: empty command", ErrBadATCommand)
	}
	for _, r := range cmd {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%w: control characters not allowed (one line only)", ErrBadATCommand)
		}
	}
	return nil
}

// initStepPolicy captures how runInitCommands treats step outcomes.
// The two success matchers are DELIBERATELY independent axes and must
// never merge: requireOK steps use the LOOSE
// IsSuccessResponse substring matcher (a nonstandard-but-successful
// "OKAY" passes, as it always has), while failClosedFinal uses the
// STRICT hasDelimitedOK matcher (a "NOK" must not sneak through the
// mute guarantee).
type initStepPolicy struct {
	// requireOK marks steps whose modem-returned failure or non-success
	// response aborts init. Nil = no required steps.
	requireOK func(step int) bool
	// preRequireFail, when set, runs just before a requireOK step
	// aborts init (the managed default's control-line warn).
	preRequireFail func(step int, cmd, response string)
	// failClosedFinal gates the FINAL non-empty step on hasDelimitedOK
	// — the operator sequence's ATM0-last mute guarantee.
	failClosedFinal bool
	// onTolerated, when set, observes a tolerated step failure (the
	// sequence continues); when nil the failure is debug-logged.
	onTolerated func(cmd, response, reason string)
}

// managedInitPolicy is the managed default's historical policy: the
// reset, echo-off and control-line steps must succeed; everything else
// — including the final auto-answer-off step — tolerates a modem that
// rejects it.
func (m *Modem) managedInitPolicy() initStepPolicy {
	return initStepPolicy{
		requireOK: defaultInitCommandRequiresOK,
		preRequireFail: func(step int, cmd, response string) {
			if step == defaultInitStepControlLines {
				m.logger().Warn("modem control-line init failed",
					"modem", m.debugPrefix(),
					"command", cmd,
					"response", strings.TrimSpace(response))
			}
		},
	}
}

// operatorInitPolicy is the operator-sequence policy: middle steps
// tolerate a modem-returned failure (some modems legitimately reject
// optional settings mid-sequence), the final step is fail-closed, and
// a tolerated failure on a step carrying safety tokens (&C/&D/S0) is
// raised to WARN — a silently failed &C1&D2 breaks hangup detection
// invisibly, and those steps live in operator sequences, not the
// strict managed path.
func (m *Modem) operatorInitPolicy() initStepPolicy {
	return initStepPolicy{
		failClosedFinal: true,
		onTolerated: func(cmd, response, reason string) {
			if initStepCarriesSafetyTokens(cmd) {
				m.logger().Warn("modem init: safety-related step failed (continuing)",
					"modem", m.debugPrefix(),
					"command", cmd,
					"response", strings.TrimSpace(response))
				return
			}
			m.debugLog("init command %q returned %s (continuing)", cmd, reason)
		},
	}
}

// initStepCarriesSafetyTokens reports whether cmd touches the RS232
// safety registers: &C (carrier discipline), &D (DTR discipline), or
// the S0 auto-answer register (token-checked so S10/S31/… don't
// match).
func initStepCarriesSafetyTokens(cmd string) bool {
	up := strings.ToUpper(cmd)
	return strings.Contains(up, "&C") || strings.Contains(up, "&D") ||
		containsATRegisterToken(up, "S0")
}

func (m *Modem) warnUnsafeInitCommandsLocked() {
	if m.initLintWarned || m.isPTY || len(m.config.InitCommands) == 0 {
		return
	}
	m.initLintWarned = true

	hazards := LintInitSequence(m.config.InitCommands)
	if len(hazards) == 0 {
		return
	}
	m.logger().Warn("modem init commands may leave RS232 control lines unsafe",
		"modem", m.debugPrefix(),
		"hazards", strings.Join(hazards, "; "))
}

// LintInitSequence reports operator-visible hazard strings for an init
// sequence — missing/contradicted &C/&D control-line discipline. The
// same lint runs at line bring-up; it is exported so a front end can
// surface hazards when a sequence is saved or shown. Empty result = no
// hazards.
func LintInitSequence(commands []string) []string {
	text := strings.Join(commands, "\n")
	hasC1 := containsATRegisterToken(text, ATCarrierDCD)
	hasC0 := containsATRegisterToken(text, "&C0")
	hasD2 := containsATRegisterToken(text, ATDTRHangup)
	hasD3 := containsATRegisterToken(text, "&D3")
	hasD0 := containsATRegisterToken(text, "&D0")
	hasD1 := containsATRegisterToken(text, "&D1")

	var hazards []string
	if !hasC1 {
		hazards = append(hazards, "carrier hazard: "+ATCarrierDCD+" absent")
	}
	if hasC0 {
		hazards = append(hazards, "carrier hazard: &C0 present")
	}
	if !hasD2 {
		hazards = append(hazards, "DTR hazard: "+ATDTRHangup+" absent")
	}
	if hasD3 {
		hazards = append(hazards, "DTR hazard: &D3 present (factory-profile reload on DTR drop re-enables the speaker; hangup does not re-run init)")
	}
	if hasD0 {
		hazards = append(hazards, "DTR hazard: &D0 present")
	}
	if hasD1 {
		hazards = append(hazards, "DTR hazard: &D1 present")
	}
	return hazards
}

func containsATRegisterToken(text, token string) bool {
	text = strings.ToUpper(text)
	token = strings.ToUpper(token)
	for {
		idx := strings.Index(text, token)
		if idx < 0 {
			return false
		}
		end := idx + len(token)
		if end == len(text) || !isASCIIDigit(text[end]) {
			return true
		}
		text = text[idx+1:]
	}
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

// hasDelimitedOK reports whether response carries an "OK" result token
// bounded by non-letter characters — so "OK", "\r\nOK\r\n" and
// "ATM0\r\nOK" all match, but "NOK"/"OKAY" (letter-adjacent) do not.
// Used only by the fail-closed final init step, where a bare substring
// match would let a non-standard reply defeat the guarantee.
func hasDelimitedOK(response string) bool {
	up := strings.ToUpper(response)
	for {
		idx := strings.Index(up, "OK")
		if idx < 0 {
			return false
		}
		beforeOK := idx == 0 || !isASCIILetter(up[idx-1])
		end := idx + 2
		afterOK := end == len(up) || !isASCIILetter(up[end])
		if beforeOK && afterOK {
			return true
		}
		up = up[idx+1:]
	}
}

func isASCIILetter(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

// runInitCommands is the port-free single executor every init sequence
// runs through (the send/debugLog seam exists so tests can script
// responses — *serial.Port is a concrete struct, same reasoning as
// writeChunked). pol decides per-step strictness; see initStepPolicy
// for the matcher-independence contract.
//
// Under failClosedFinal the FINAL non-empty command is fail-closed:
// the recommended safe+mute init tail ends with the speaker-off step
// ('ATM0'), and a modem that rejected it would otherwise stay audible
// with no distinct signal — so a failure or non-OK response there
// fails init (and Open, riding the existing quarantine machinery).
// Trailing empty/whitespace-only entries are skipped by the loop,
// hence the up-front last-non-empty scan.
func runInitCommands(commands []string, pol initStepPolicy, send func(cmd string) (string, error), debugLog func(format string, args ...interface{})) error {
	finalIdx := -1
	if pol.failClosedFinal {
		for i := len(commands) - 1; i >= 0; i-- {
			if strings.TrimSpace(commands[i]) != "" {
				finalIdx = i
				break
			}
		}
	}

	for i, cmd := range commands {
		cmd = strings.TrimSpace(cmd)
		if cmd == "" {
			continue
		}

		debugLog("init command %d/%d: %s", i+1, len(commands), cmd)

		response, err := send(cmd)
		if err != nil {
			return fmt.Errorf("init command %q failed: %w", cmd, err)
		}

		failed, reason := IsFailureResponse(response)

		if i == finalIdx {
			// Final non-empty command: fail-closed. Require a DELIMITED
			// "OK" token, not IsSuccessResponse's bare substring — this is
			// the one gate whose whole purpose is fail-closed safety, so a
			// non-standard reply like "NOK" (which contains "OK") must not
			// pass it. A real modem's "OK" (bounded by CR/LF/whitespace or
			// the ends of the string) still matches.
			if failed {
				return fmt.Errorf("init command %q returned %s: %s", cmd, reason, response)
			}
			if !hasDelimitedOK(response) {
				return fmt.Errorf("init command %q returned unexpected: %s", cmd, response)
			}
			continue
		}

		if pol.requireOK != nil && pol.requireOK(i) {
			if failed || !IsSuccessResponse(response) {
				if pol.preRequireFail != nil {
					pol.preRequireFail(i, cmd, response)
				}
				if failed {
					return fmt.Errorf("init command %q returned %s: %s", cmd, reason, response)
				}
				return fmt.Errorf("init command %q returned unexpected: %s", cmd, response)
			}
			continue
		}

		// Tolerated step: log-and-continue on a modem-returned failure.
		if failed {
			if pol.onTolerated != nil {
				pol.onTolerated(cmd, response, reason)
			} else {
				debugLog("init command %q returned %s (continuing)", cmd, reason)
			}
			continue
		}
		if !IsSuccessResponse(response) {
			debugLog("init command %q returned unexpected: %s (continuing)", cmd, response)
		}
	}
	return nil
}
