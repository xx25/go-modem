package modem

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// The fixtures below are ABRIDGED VERBATIM excerpts of a real capture taken
// from a Motorola Codex 3266.
// They are kept byte-shaped rather than idealised because every bug this
// file pins came from the real output's exact wording:
//
//   - the pager prompt is "Hit any key to continue", not the
//     "Press any key to continue" the pagination table used to know;
//   - the same prompt repeats identically on every page;
//   - the body contains the line "ERROR PROBABILITY     10 %".
const (
	motorolaPage1 = "AT*ST0\r\r\nSTATUS:            Codex 3266  \r\n" +
		"CONNECT MODE       DISCONNECTED\r\nDTE RATE           115200\r\n" +
		"SYMBOL RATE        2400\r\nDCD SIGNAL         LOW \r\n" +
		"DEVICE SERIAL      000000000\r\n\r\nHit any key to continue  ( Q to QUIT )\n\r\n"
	motorolaPage2 = "SOFTWARE PART #    72615081\r\nPHASE JITTER           0 deg\r\n" +
		"TRANSMIT LEVEL        -9 dBm\r\nRECEIVE LEVEL        -11 dBm\r\n" +
		"RETRAIN COUNT          0\r\nSIGNAL/NOISE RATIO    32 dB\r\n" +
		"SIGNAL QUALITY         7\r\nERROR PROBABILITY     10 %\r\n" +
		"DISCONNECT REASON  DTR DROP\r\n\r\nHit any key to continue  ( Q to QUIT )\n\r\n"
	motorolaPage3 = "ACTION COMMANDS:   Codex 3266  \r\nMANUAL ANSWER                     A\r\n" +
		"HANG UP                           H\r\n\r\nOK\r\n"
)

// TestFindPaginationPromptRepeats is the regression for the prompt scanner.
// strings.Index returns the LEFTMOST match, so tracking an absolute
// "position of the last prompt handled" can never advance past the first
// occurrence of a byte-identical repeated prompt — which is every page of a
// real dump. Callers must scan the unconsumed TAIL, and this pins that the
// helper supports it by returning the match length.
func TestFindPaginationPromptRepeats(t *testing.T) {
	body := motorolaPage1 + motorolaPage2 + motorolaPage3
	scanned, found := 0, 0
	for {
		pos, length := findPaginationPrompt(body[scanned:])
		if pos < 0 {
			break
		}
		if length == 0 {
			t.Fatal("prompt match reported zero length; the tail scan cannot advance")
		}
		scanned += pos + length
		found++
	}
	if found != 2 {
		t.Fatalf("found %d pagination prompts, want 2 (one per non-final page)", found)
	}
}

func TestFindPaginationPromptVendorWordings(t *testing.T) {
	for _, tc := range []struct {
		name string
		text string
		want bool
	}{
		{"motorola_codex", "Hit any key to continue  ( Q to QUIT )", true},
		{"multitech", "Press any key to continue; ESC to quit.", true},
		{"more_marker", "-- More --", true},
		{"more_marker_tight", "--more--", true},
		{"ordinary_output", "RETRAIN COUNT          0", false},
		// "key" alone must not trip it — plenty of register tables mention
		// keys without waiting for one.
		{"mentions_key_only", "SECURITY GROUP PW  key", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pos, _ := findPaginationPrompt(tc.text)
			if got := pos >= 0; got != tc.want {
				t.Fatalf("findPaginationPrompt(%q) matched=%v, want %v", tc.text, got, tc.want)
			}
		})
	}
}

// TestTerminalResultLineIsLineAnchored pins the reason stats reads cannot
// use IsSuccessResponse/IsFailureResponse: a Motorola statistics dump
// contains the line "ERROR PROBABILITY     10 %", and a substring test
// reports that as a failed command halfway through the capture.
func TestTerminalResultLineIsLineAnchored(t *testing.T) {
	if got := terminalResultLine("ERROR PROBABILITY     10 %"); got != "" {
		t.Fatalf("terminalResultLine(stats body line) = %q, want \"\"", got)
	}
	if failed, _ := IsFailureResponse("ERROR PROBABILITY     10 %"); !failed {
		t.Fatal("precondition changed: IsFailureResponse no longer false-positives; " +
			"the line-anchored path may no longer be needed")
	}
	for _, tc := range []struct{ line, want string }{
		{"OK", ResponseOK},
		{"  OK  ", ResponseOK},
		{"ERROR", ResponseError},
		{"NO CARRIER", ResponseNoCarrier},
		{"NOK", ""},
		{"SIGNAL QUALITY         7", ""},
	} {
		if got := terminalResultLine(strings.TrimSpace(tc.line)); got != tc.want {
			t.Fatalf("terminalResultLine(%q) = %q, want %q", tc.line, got, tc.want)
		}
	}
}

// scriptedIO fakes the wire for runStatsCapture: pages come out one
// capture at a time, and the modem reports itself out of command mode
// until the quit key arrives (or forever, for the unrecoverable case).
type scriptedIO struct {
	responses  map[string]readOutcome
	captureErr map[string]error
	// paging simulates a modem stuck mid-dump: inCommandMode answers
	// false until sendQuit runs. When quitWorks is false it never
	// recovers, modelling a wedged line.
	paging    bool
	quitWorks bool

	captured []string
	probes   int
	quits    int
	clock    time.Time
}

func (s *scriptedIO) io() statsIO {
	return statsIO{
		capture: func(cmd string, _ time.Duration) (readOutcome, error) {
			s.captured = append(s.captured, cmd)
			s.clock = s.clock.Add(500 * time.Millisecond)
			if err, ok := s.captureErr[cmd]; ok {
				return readOutcome{}, err
			}
			return s.responses[cmd], nil
		},
		inCommandMode: func() bool {
			s.probes++
			return !s.paging
		},
		sendQuit: func() error {
			s.quits++
			if s.quitWorks {
				s.paging = false
			}
			return nil
		},
		now: func() time.Time { return s.clock },
	}
}

func noDebug(string, ...any) {}

func TestRunStatsCaptureHappyPath(t *testing.T) {
	body := motorolaPage1 + motorolaPage2 + motorolaPage3
	sc := &scriptedIO{
		responses: map[string]readOutcome{
			"AT*ST0": {Response: body, Terminal: ResponseOK, Pages: 2},
		},
		clock: time.Unix(0, 0),
	}
	caps, err := runStatsCapture([]string{"AT*ST0"}, statsTuning{timeout: 20 * time.Second, quitKey: "Q"},
		sc.clock.Add(45*time.Second), sc.io(), noDebug, "line1")
	if err != nil {
		t.Fatalf("runStatsCapture: %v", err)
	}
	if len(caps) != 1 {
		t.Fatalf("captures = %d, want 1", len(caps))
	}
	c := caps[0]
	if c.Command != "AT*ST0" || c.Terminal != ResponseOK || c.Pages != 2 {
		t.Fatalf("capture = %+v, want AT*ST0/OK/2 pages", c)
	}
	if !strings.Contains(c.Response, "SIGNAL/NOISE RATIO") ||
		!strings.Contains(c.Response, "ERROR PROBABILITY") {
		t.Fatal("capture must keep the whole dump verbatim, including the page past ERROR PROBABILITY")
	}
	if c.Err != "" {
		t.Fatalf("capture Err = %q, want empty", c.Err)
	}
	if sc.quits != 0 {
		t.Fatalf("sent %d quit keys on a clean capture, want 0", sc.quits)
	}
}

// TestRunStatsCaptureRecoversWedgedPager is the measured hazard: a capture
// that stops mid-dump leaves the modem eating AT commands as keypresses.
// The quit key must bring it back, and the capture must NOT be reported as
// a line failure once it does.
func TestRunStatsCaptureRecoversWedgedPager(t *testing.T) {
	sc := &scriptedIO{
		responses: map[string]readOutcome{
			"AT*ST0": {Response: motorolaPage1, Truncated: true, Pages: 30},
		},
		paging:    true,
		quitWorks: true,
		clock:     time.Unix(0, 0),
	}
	caps, err := runStatsCapture([]string{"AT*ST0"}, statsTuning{timeout: time.Second, quitKey: "Q"},
		sc.clock.Add(45*time.Second), sc.io(), noDebug, "line1")
	if err != nil {
		t.Fatalf("a recovered line must not be reported as failed: %v", err)
	}
	if sc.quits == 0 {
		t.Fatal("no quit key sent for a modem stuck at its pager")
	}
	if !caps[0].Truncated {
		t.Fatal("capture should be marked truncated")
	}
	if caps[0].Err != "" {
		t.Fatalf("recovered capture Err = %q, want empty", caps[0].Err)
	}
}

// TestRunStatsCaptureUnrecoverableFailsLine pins the contract the pool
// depends on: a modem that will not come back is an ERROR, because
// returning that line to service means its next call dies.
func TestRunStatsCaptureUnrecoverableFailsLine(t *testing.T) {
	sc := &scriptedIO{
		responses: map[string]readOutcome{"AT*ST0": {Response: motorolaPage1}},
		paging:    true,
		quitWorks: false,
		clock:     time.Unix(0, 0),
	}
	caps, err := runStatsCapture([]string{"AT*ST0"}, statsTuning{timeout: time.Second, quitKey: "Q"},
		sc.clock.Add(45*time.Second), sc.io(), noDebug, "line1")
	if !errors.Is(err, ErrStatsResyncFailed) {
		t.Fatalf("err = %v, want ErrStatsResyncFailed", err)
	}
	if len(caps) != 1 {
		t.Fatalf("captures = %d, want the partial capture returned alongside the error", len(caps))
	}
	if sc.quits < statsResyncProbes {
		t.Fatalf("quit attempts = %d, want the full ladder (%d) per resync", sc.quits, statsResyncProbes)
	}
}

// TestRunStatsCaptureBudgetStopsRunaway pins the aggregate bound: the
// per-command timeout does not cap the total, and the line is held
// for the whole capture, so a line configured with many slow commands must
// not hold its modem out of service for minutes.
func TestRunStatsCaptureBudgetStopsRunaway(t *testing.T) {
	sc := &scriptedIO{
		responses: map[string]readOutcome{},
		clock:     time.Unix(0, 0),
	}
	cmds := []string{"AT&V1", "ATI6", "ATI11", "AT*ST0"}
	for _, c := range cmds {
		sc.responses[c] = readOutcome{Response: "x", Terminal: ResponseOK}
	}
	// Budget allows two commands' worth of the fake's 500ms-per-capture clock.
	caps, err := runStatsCapture(cmds, statsTuning{timeout: 20 * time.Second, quitKey: "Q"},
		sc.clock.Add(time.Second), sc.io(), noDebug, "line1")
	if err != nil {
		t.Fatalf("runStatsCapture: %v", err)
	}
	if len(caps) != len(cmds) {
		t.Fatalf("captures = %d, want one row per configured command", len(caps))
	}
	if len(sc.captured) != 2 {
		t.Fatalf("ran %d commands (%v), want 2 before the budget stopped it", len(sc.captured), sc.captured)
	}
	for _, c := range caps[2:] {
		if !strings.Contains(c.Err, "budget") {
			t.Fatalf("skipped capture %q Err = %q, want a budget note", c.Command, c.Err)
		}
	}
}

func TestRunStatsCaptureSkipsBlankCommands(t *testing.T) {
	sc := &scriptedIO{
		responses: map[string]readOutcome{"AT&V1": {Response: "x", Terminal: ResponseOK}},
		clock:     time.Unix(0, 0),
	}
	caps, err := runStatsCapture([]string{"", "   ", "AT&V1"}, statsTuning{timeout: time.Second, quitKey: "Q"},
		sc.clock.Add(45*time.Second), sc.io(), noDebug, "line1")
	if err != nil {
		t.Fatalf("runStatsCapture: %v", err)
	}
	if len(caps) != 1 || caps[0].Command != "AT&V1" {
		t.Fatalf("captures = %+v, want only the non-blank command", caps)
	}
}

// TestPostCallStatsNoOpWithoutCall pins that the capture is once per CALL,
// not once per use of the line: a maintenance session that never went
// off-hook must not send AT commands (nor return stale captures) at its end.
func TestPostCallStatsNoOpWithoutCall(t *testing.T) {
	m := &Modem{config: Config{StatsCommands: []string{"AT&V1"}, Name: "line1"}}
	caps, err := m.PostCallStats()
	if err != nil || caps != nil {
		t.Fatalf("PostCallStats with no call = (%v, %v), want (nil, nil)", caps, err)
	}
}

// TestPostCallStatsDisarmsWithoutCommands pins that a call on a line with
// NO configured commands still clears the pending flag — otherwise the next
// user of the line would collect statistics belonging to the previous call.
func TestPostCallStatsDisarmsWithoutCommands(t *testing.T) {
	m := &Modem{config: Config{Name: "line1"}}
	m.callPending = true
	if _, err := m.PostCallStats(); err != nil {
		t.Fatalf("PostCallStats: %v", err)
	}
	if m.callPending {
		t.Fatal("callPending still armed after a capture-less call")
	}
}

func TestStatsTuningDefaults(t *testing.T) {
	tune := (&Modem{}).statsTuning()
	if tune.pageKey != defaultStatsPageKey || tune.quitKey != defaultStatsQuitKey {
		t.Fatalf("keys = %q/%q, want %q/%q", tune.pageKey, tune.quitKey,
			defaultStatsPageKey, defaultStatsQuitKey)
	}
	if tune.pageIdle != defaultStatsPageIdle || tune.timeout != defaultStatsTimeout ||
		tune.maxPages != defaultStatsMaxPages || tune.maxBytes != defaultStatsMaxBytes {
		t.Fatalf("tuning defaults not applied: %+v", tune)
	}
}

// TestRunStatsCaptureAbortsRemainingOnWedge pins the aggregate bound the
// budget alone cannot give. Recovery runs OUTSIDE the budget by design (a
// modem left at its pager is worse than a slow release), so the guarantee
// has to come from running at most one failed ladder per capture: a wedged
// modem aborts the remaining commands instead of dragging each one's own
// recovery behind it.
func TestRunStatsCaptureAbortsRemainingOnWedge(t *testing.T) {
	sc := &scriptedIO{
		responses: map[string]readOutcome{},
		paging:    true,
		quitWorks: false,
		clock:     time.Unix(0, 0),
	}
	cmds := []string{"AT*ST0", "ATI6", "ATI11", "AT&V1"}
	for _, c := range cmds {
		sc.responses[c] = readOutcome{Response: "partial"}
	}
	caps, err := runStatsCapture(cmds, statsTuning{timeout: time.Second, quitKey: "Q"},
		sc.clock.Add(time.Hour), sc.io(), noDebug, "line1") // budget deliberately huge
	if !errors.Is(err, ErrStatsResyncFailed) {
		t.Fatalf("err = %v, want ErrStatsResyncFailed", err)
	}
	if len(sc.captured) != 1 {
		t.Fatalf("ran %d commands (%v), want 1 — the rest must be skipped once the line wedges",
			len(sc.captured), sc.captured)
	}
	// Two full ladders total: the failed per-command one, then the shared
	// final proof. Not one per command.
	if sc.quits != 2*statsResyncProbes {
		t.Fatalf("quit attempts = %d, want %d (one failed ladder + the final proof)",
			sc.quits, 2*statsResyncProbes)
	}
	if len(caps) != len(cmds) {
		t.Fatalf("captures = %d, want one row per configured command", len(caps))
	}
	for _, c := range caps[1:] {
		if !strings.Contains(c.Err, "skipped") {
			t.Fatalf("capture %q Err = %q, want a skipped note", c.Command, c.Err)
		}
	}
}
