package modem

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func TestDefaultInitSequenceControlAndFlow(t *testing.T) {
	cases := []struct {
		name string
		flow FlowControl
		want []string
	}{
		{
			name: "hardware_flow",
			flow: FlowHardware,
			want: []string{ATZ, ATE0, ATV1, "AT&C1&D2", "AT&K3", ATX4, ATS0},
		},
		{
			name: "no_flow",
			flow: FlowNone,
			want: []string{ATZ, ATE0, ATV1, "AT&C1&D2", "AT&K0", ATX4, ATS0},
		},
		{
			// The zero value resolves to hardware, matching New()'s
			// FlowDefault→FlowHardware normalisation.
			name: "default_flow_is_hardware",
			flow: FlowDefault,
			want: []string{ATZ, ATE0, ATV1, "AT&C1&D2", "AT&K3", ATX4, ATS0},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := DefaultInitSequence(tc.flow)
			if strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
				t.Fatalf("DefaultInitSequence() = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestInitCommandLintHazards(t *testing.T) {
	cases := []struct {
		name          string
		commands      []string
		wantSubstr    []string
		wantNotSubstr []string
	}{
		{
			name:     "safe_dtr_hangup",
			commands: []string{"AT&F&C1&D2", "ATS0=0"},
		},
		{
			// &D3 does NOT satisfy the DTR requirement: it reloads the
			// factory profile on every DTR drop (re-enabling the speaker,
			// dropping appended settings) and per-call hangup never re-runs
			// initModem — so a &D3-only line goes audible after the first
			// live call. Both hazards must fire.
			name:       "dtr_reset_flagged",
			commands:   []string{"AT&C1&D3"},
			wantSubstr: []string{"&D2 absent", "&D3 present"},
		},
		{
			// &D3 is its own hazard even when &D2 is also configured.
			name:          "dtr_reset_alongside_hangup",
			commands:      []string{"AT&C1&D2", "AT&D3"},
			wantSubstr:    []string{"&D3 present"},
			wantNotSubstr: []string{"&D2 absent"},
		},
		{
			name:       "missing_carrier_control",
			commands:   []string{"AT&F&D2"},
			wantSubstr: []string{"&C1 absent"},
		},
		{
			name:       "carrier_forced_high",
			commands:   []string{"AT&C0&D2"},
			wantSubstr: []string{"&C1 absent", "&C0 present"},
		},
		{
			name:       "dtr_ignored",
			commands:   []string{"AT&C1&D0"},
			wantSubstr: []string{"&D2 absent", "&D0 present"},
		},
		{
			name:       "dtr_non_hangup",
			commands:   []string{"AT&C1&D1"},
			wantSubstr: []string{"&D2 absent", "&D1 present"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hazards := strings.Join(LintInitSequence(tc.commands), "; ")
			if len(tc.wantSubstr) == 0 {
				if hazards != "" {
					t.Fatalf("hazards = %q, want none", hazards)
				}
				return
			}
			for _, want := range tc.wantSubstr {
				if !strings.Contains(hazards, want) {
					t.Fatalf("hazards = %q, want substring %q", hazards, want)
				}
			}
			for _, notWant := range tc.wantNotSubstr {
				if strings.Contains(hazards, notWant) {
					t.Fatalf("hazards = %q, must not contain %q", hazards, notWant)
				}
			}
		})
	}
}

// TestRunInitCommandsFinalStepFailClosed exercises the custom-init loop
// through the runInitCommands seam (m.port is a concrete *serial.Port, so
// the scripted send func stands in for the wire — same reasoning as the
// writeChunked tests). The FINAL non-empty command is fail-closed: an
// ERROR or non-OK response there fails init (and therefore Open); a
// non-final ERROR keeps the historical log-and-continue behaviour.
func TestRunInitCommandsFinalStepFailClosed(t *testing.T) {
	cases := []struct {
		name     string
		commands []string
		script   map[string]string // command → response; default "\r\nOK\r\n"
		wantErr  string            // error substring; "" = want success
		wantSent []string          // commands that must reach the modem, in order
	}{
		{
			name:     "final_ok_succeeds",
			commands: []string{"AT&F&C1&D2S0=0", "ATM0"},
			wantSent: []string{"AT&F&C1&D2S0=0", "ATM0"},
		},
		{
			name:     "final_error_fails",
			commands: []string{"AT&F&C1&D2S0=0", "ATM0"},
			script:   map[string]string{"ATM0": "\r\nERROR\r\n"},
			wantErr:  `init command "ATM0" returned ERROR`,
			wantSent: []string{"AT&F&C1&D2S0=0", "ATM0"},
		},
		{
			// Pin the unchanged behaviour: a NON-final ERROR still
			// logs-and-continues (some modems reject optional settings
			// mid-sequence) and the sequence completes.
			name:     "nonfinal_error_continues",
			commands: []string{"ATX4", "ATM0"},
			script:   map[string]string{"ATX4": "\r\nERROR\r\n"},
			wantSent: []string{"ATX4", "ATM0"},
		},
		{
			// Trailing empty/whitespace entries are skipped by the loop, so
			// ATM0 — not the whitespace tail — is the fail-closed final step.
			name:     "trailing_whitespace_picks_real_final",
			commands: []string{"AT&C1&D2", "ATM0", "   ", ""},
			script:   map[string]string{"ATM0": "\r\nERROR\r\n"},
			wantErr:  `init command "ATM0" returned ERROR`,
			wantSent: []string{"AT&C1&D2", "ATM0"},
		},
		{
			name:     "single_command_is_final",
			commands: []string{"ATZ"},
			script:   map[string]string{"ATZ": "\r\nERROR\r\n"},
			wantErr:  `init command "ATZ" returned ERROR`,
			wantSent: []string{"ATZ"},
		},
		{
			name:     "final_unexpected_response_fails",
			commands: []string{"AT&C1&D2", "ATM0"},
			script:   map[string]string{"ATM0": "\r\nWHAT?\r\n"},
			wantErr:  `init command "ATM0" returned unexpected`,
			wantSent: []string{"AT&C1&D2", "ATM0"},
		},
		{
			// A non-standard reply that merely CONTAINS "OK" (here "NOK")
			// must not pass the fail-closed final gate — the delimited-OK
			// check exists precisely so a bare substring can't defeat it.
			name:     "final_substring_ok_still_fails",
			commands: []string{"AT&C1&D2", "ATM0"},
			script:   map[string]string{"ATM0": "\r\nNOK\r\n"},
			wantErr:  `init command "ATM0" returned unexpected`,
			wantSent: []string{"AT&C1&D2", "ATM0"},
		},
		{
			// A real modem's OK arrives wrapped in CR/LF — the delimited
			// check must still accept it.
			name:     "final_crlf_wrapped_ok_succeeds",
			commands: []string{"AT&C1&D2", "ATM0"},
			script:   map[string]string{"ATM0": "\r\nOK\r\n"},
			wantSent: []string{"AT&C1&D2", "ATM0"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var sent []string
			send := func(cmd string) (string, error) {
				sent = append(sent, cmd)
				if resp, ok := tc.script[cmd]; ok {
					return resp, nil
				}
				return "\r\nOK\r\n", nil
			}
			err := runInitCommands(tc.commands, initStepPolicy{failClosedFinal: true}, send, func(string, ...interface{}) {})

			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("runInitCommands() = %v, want nil", err)
				}
			} else {
				if err == nil {
					t.Fatalf("runInitCommands() = nil, want error containing %q", tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("runInitCommands() = %q, want substring %q", err, tc.wantErr)
				}
			}
			if got, want := strings.Join(sent, "\n"), strings.Join(tc.wantSent, "\n"); got != want {
				t.Fatalf("commands sent = %#v, want %#v", sent, tc.wantSent)
			}
		})
	}
}

// TestRunInitCommandsManagedPolicy pins the managed default's
// historical per-step policy through the unified runner: required
// steps (reset, echo-off, control-lines) are judged by the LOOSE
// IsSuccessResponse matcher — a nonstandard-but-successful "OKAY"
// passes, an ERROR aborts — while the final auto-answer step stays
// tolerated (no fail-closed final on the managed path). The matcher
// independence here is the contract: a merge with the final-step
// hasDelimitedOK gate would flip one of these cases.
func TestRunInitCommandsManagedPolicy(t *testing.T) {
	seq := DefaultInitSequence(FlowHardware)
	pol := initStepPolicy{requireOK: defaultInitCommandRequiresOK}

	cases := []struct {
		name     string
		script   map[string]string
		wantErr  string
		wantSent int // number of commands that must reach the modem
	}{
		{
			name:     "all_ok_sends_full_sequence",
			wantSent: len(seq),
		},
		{
			// LOOSE matcher on a required step: "OKAY" contains "OK".
			name:     "okay_passes_required_control_lines_step",
			script:   map[string]string{"AT&C1&D2": "\r\nOKAY\r\n"},
			wantSent: len(seq),
		},
		{
			name:     "error_on_required_reset_aborts",
			script:   map[string]string{ATZ: "\r\nERROR\r\n"},
			wantErr:  `init command "ATZ" returned ERROR`,
			wantSent: 1,
		},
		{
			name:     "error_on_required_control_lines_aborts",
			script:   map[string]string{"AT&C1&D2": "\r\nERROR\r\n"},
			wantErr:  `init command "AT&C1&D2" returned ERROR`,
			wantSent: 4,
		},
		{
			// The managed path has NO fail-closed final: a modem that
			// rejects ATS0=0 keeps the historical log-and-continue.
			name:     "error_on_final_auto_answer_tolerated",
			script:   map[string]string{ATS0: "\r\nERROR\r\n"},
			wantSent: len(seq),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var sent []string
			send := func(cmd string) (string, error) {
				sent = append(sent, cmd)
				if resp, ok := tc.script[cmd]; ok {
					return resp, nil
				}
				return "\r\nOK\r\n", nil
			}
			err := runInitCommands(seq, pol, send, func(string, ...interface{}) {})

			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("runInitCommands() = %v, want nil", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("runInitCommands() = %v, want error containing %q", err, tc.wantErr)
			}
			if len(sent) != tc.wantSent {
				t.Fatalf("sent %d commands (%v), want %d", len(sent), sent, tc.wantSent)
			}
		})
	}
}

// TestOperatorInitPolicySafetyStepWarn pins the hardening tweak: a
// tolerated middle-step failure carrying safety tokens (&C/&D/S0) is
// raised to WARN, a plain middle-step failure stays at debug, and the
// sequence continues either way.
func TestOperatorInitPolicySafetyStepWarn(t *testing.T) {
	cases := []struct {
		name     string
		commands []string
		failCmd  string
		wantWarn bool
	}{
		{
			name:     "safety_step_failure_warns",
			commands: []string{"AT&F", "AT&C1&D2S0=0", "ATM0"},
			failCmd:  "AT&C1&D2S0=0",
			wantWarn: true,
		},
		{
			name:     "plain_step_failure_stays_debug",
			commands: []string{"AT&F", "ATX4W2", "ATM0"},
			failCmd:  "ATX4W2",
			wantWarn: false,
		},
		{
			// S10 must not trip the S0 token check.
			name:     "s10_register_is_not_s0",
			commands: []string{"AT&F", "ATS10=200", "ATM0"},
			failCmd:  "ATS10=200",
			wantWarn: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			m := &Modem{config: Config{
				Name:   "LINEA",
				Logger: slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})),
			}}
			var sent []string
			send := func(cmd string) (string, error) {
				sent = append(sent, cmd)
				if cmd == tc.failCmd {
					return "\r\nERROR\r\n", nil
				}
				return "\r\nOK\r\n", nil
			}
			err := runInitCommands(tc.commands, m.operatorInitPolicy(), send, func(string, ...interface{}) {})
			if err != nil {
				t.Fatalf("runInitCommands() = %v, want nil (tolerated middle step)", err)
			}
			if len(sent) != len(tc.commands) {
				t.Fatalf("sent %v, want all of %v", sent, tc.commands)
			}
			gotWarn := strings.Contains(buf.String(), "safety-related step failed")
			if gotWarn != tc.wantWarn {
				t.Fatalf("warn logged = %v, want %v; logs=%q", gotWarn, tc.wantWarn, buf.String())
			}
		})
	}
}

func TestValidateInitStep(t *testing.T) {
	cases := []struct {
		name    string
		cmd     string
		wantErr bool
	}{
		{name: "plain_at_command", cmd: "AT&C1&D2S0=0"},
		{name: "surrounding_space_ok", cmd: "  ATM0  "},
		{name: "empty_rejected", cmd: "", wantErr: true},
		{name: "whitespace_only_rejected", cmd: "   ", wantErr: true},
		{name: "embedded_cr_rejected", cmd: "ATZ\rATM1", wantErr: true},
		{name: "embedded_lf_rejected", cmd: "ATZ\nATM1", wantErr: true},
		{name: "del_rejected", cmd: "ATZ\x7f", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateInitStep(tc.cmd)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateInitStep(%q) = %v, wantErr=%v", tc.cmd, err, tc.wantErr)
			}
		})
	}
}

func TestWarnUnsafeInitCommandsLocked(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	m := &Modem{
		config: Config{
			Name:         "LINEA",
			InitCommands: []string{"AT&F&D2"},
			Logger:       logger,
		},
	}

	m.warnUnsafeInitCommandsLocked()
	m.warnUnsafeInitCommandsLocked()

	logs := buf.String()
	if count := strings.Count(logs, "modem init commands may leave RS232 control lines unsafe"); count != 1 {
		t.Fatalf("warning count = %d, want 1; logs=%q", count, logs)
	}
	if !strings.Contains(logs, "&C1 absent") {
		t.Fatalf("logs = %q, want missing &C1 hazard", logs)
	}
}

func TestWarnUnsafeInitCommandsLockedSkipsSafeAndPTY(t *testing.T) {
	cases := []struct {
		name string
		m    *Modem
	}{
		{
			name: "safe_custom_init",
			m: &Modem{config: Config{
				Name:         "SAFE",
				InitCommands: []string{"AT&C1&D2"},
			}},
		},
		{
			name: "pty_custom_init",
			m: &Modem{
				config: Config{
					Name:         "PTY",
					InitCommands: []string{"ATZ"},
				},
				isPTY: true,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			tc.m.config.Logger = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
			tc.m.warnUnsafeInitCommandsLocked()
			if buf.Len() != 0 {
				t.Fatalf("unexpected warning: %q", buf.String())
			}
		})
	}
}
