package modem

import (
	"testing"
)

// A GSM device answers a failed command with "+CMS ERROR: 302", not with
// the Hayes "ERROR", and BOTH readers used to get that wrong in opposite
// directions. These tests pin the fix at the level where the bug lived.

// The line-anchored reader compared the whole line for equality, so an
// extended error was not terminal AT ALL and every GSM failure burned a
// full read timeout.
func TestTerminalResultLineRecognisesExtendedErrors(t *testing.T) {
	for _, tc := range []struct{ line, want string }{
		{"+CMS ERROR: 302", "+CMS ERROR: 302"},
		{"+CME ERROR: 3", "+CME ERROR: 3"},
		{"  +cms error: 322  ", "+cms error: 322"},
		{"OK", ResponseOK},
		{"ERROR", ResponseError},
		// Not terminal: an ordinary output line that merely mentions the
		// word, which is exactly why this matcher is line-anchored in
		// the first place.
		{"ERROR PROBABILITY     10 %", ""},
		{"+CMGL: 1,0,,26", ""},
	} {
		if got := terminalResultLine(tc.line); got != tc.want {
			t.Errorf("terminalResultLine(%q) = %q, want %q", tc.line, got, tc.want)
		}
	}
}

// The substring reader declared the response finished the instant the
// bytes "+CMS ERROR" arrived — before the ": 302" that carries the whole
// diagnosis. The reason code was left in the port buffer and surfaced at
// the head of the NEXT command's output; three independent live
// reproductions on a Wavecom Q2403A.
func TestExtendedErrorTerminalWaitsForTheReasonCode(t *testing.T) {
	// Prefix present, line not ended: NOT terminal yet.
	term, pending := extendedErrorTerminal("AT+CPMS=\"SM\"\r\n+CMS ERROR")
	if term != "" || !pending {
		t.Fatalf("partial error line: got (%q, %v), want (\"\", true) — "+
			"declaring this terminal is what throws the reason code away", term, pending)
	}

	// Line ended: terminal, WITH the reason.
	term, pending = extendedErrorTerminal("AT+CPMS=\"SM\"\r\n+CMS ERROR: 302\r\n")
	if pending {
		t.Fatal("a complete error line is not pending")
	}
	if term != "+CMS ERROR: 302" {
		t.Fatalf("got %q, want the whole line including the reason code", term)
	}

	// No extended error at all.
	if term, pending = extendedErrorTerminal("+CPMS: 0,5,0,5\r\nOK\r\n"); term != "" || pending {
		t.Fatalf("clean response misread as an error: (%q, %v)", term, pending)
	}

	// The equipment flavour is recognised too — it is what an idle
	// AT+CUSD=2 answers, and misreading it as a transport failure would
	// take a healthy line out of service.
	if term, _ = extendedErrorTerminal("+CME ERROR: 3\r\n"); term != "+CME ERROR: 3" {
		t.Fatalf("got %q", term)
	}
}

// The reason code must survive the whole way to the caller of a
// SUBSTRING-mode read, which is where it used to be lost: the bare word
// ERROR is a match, and returning it drops the number.
func TestIsExtendedErrorLine(t *testing.T) {
	if _, ok := IsExtendedErrorLine("ERROR"); ok {
		t.Fatal("the plain Hayes ERROR is not an extended error")
	}
	got, ok := IsExtendedErrorLine("  +CMS ERROR: 322 ")
	if !ok || got != "+CMS ERROR: 322" {
		t.Fatalf("got (%q, %v)", got, ok)
	}
}
