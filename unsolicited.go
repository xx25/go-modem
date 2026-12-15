package modem

// Unsolicited result codes seen while waiting for RING.
//
// The ring watch (waitForRingLocked, answer.go) is the only thing reading
// an idle line, which makes it the only place
// an unsolicited notification can be observed at all. Without a sink it
// counts RINGs and throws the rest of the bytes away: a "+CMTI: \"SM\",3"
// telling us an SMS had just landed, an unsolicited "+CUSD:" carrying a
// network-initiated notice, a "+WIND:" hardware indication — all gone,
// with no trace and no error.
//
// This file is the seam that keeps them, and it is deliberately small.
// It does NOT parse: recognising a notification is 27.007's business and
// belongs one layer up. What it owns is the two properties a
// consumer cannot supply for itself:
//
//   - FRAMING ACROSS POLL WINDOWS. Each waitForRingLocked call opens a
//     fresh buffer and returns the instant it sees a RING, so a record
//     split across two windows would reach a consumer as two
//     unparseable fragments — "+CMTI: \"SM\"" in one and ",3\r\n" in the
//     next — with nothing anywhere to rejoin them. The tail below is
//     per-line and survives between calls.
//   - A BOUND. The tail is capped and drops rather than growing: this
//     buffer is fed by whatever the peer's modem chooses to emit.
//
// # What is deliberately lost
//
// Answer() calls ResetInputBuffer after a RING-seen return, which erases
// bytes that arrived microseconds later. That loss is accepted and not
// worked around. A notification is a HINT — the SIM's message store is
// the authority, and a consumer that lists it on a schedule finds the
// message regardless — so the worst case of a dropped hint is that a
// message waits for the next scheduled listing.

import (
	"bytes"
	"strings"
)

// UnsolicitedSink receives one complete unsolicited result-code line
// from an idle line.
//
// THREE HARD RULES, because this runs inside the call-answering path:
//
//   - It MUST return immediately. It is called from WaitForRing's
//     read loop with the modem's own lock held, and that loop is how
//     a line notices an incoming call. A
//     sink that blocks does not merely delay a notification, it misses
//     phone calls. Hand off to a buffered channel and return.
//   - It MUST NOT touch the port. No AT command, no read, no write, not
//     even indirectly — the lock is held and the line is not the sink's.
//     A consumer may only SCHEDULE work.
//   - It MUST NOT panic. There is no recover between here and the
//     watcher goroutine.
type UnsolicitedSink func(line, text string)

// maxUnsolicitedTail bounds the per-line partial-line buffer. A 27.007
// result code is tens of bytes; a few hundred is generous for the
// longest realistic one while keeping the buffer irrelevant next to a
// modem that emits garbage forever.
const maxUnsolicitedTail = 512

// feedUnsolicitedLocked accumulates freshly-read bytes and emits every
// COMPLETE line to the configured sink. Caller holds m.mu.
//
// Only lines beginning with '+' are forwarded, and that filter is a
// framing decision rather than parsing: in 27.007 an unsolicited result
// code is "+XXXX: …", while everything else the watcher sees (RING,
// CONNECT, NO CARRIER, OK, the modem's own echo) belongs to the ring
// primitive and to the AT layer. Forwarding those instead would push
// one line per RING through the consumer's queue on every call, on every
// line, forever — noise that would eventually drop the one message that
// mattered.
func (m *Modem) feedUnsolicitedLocked(chunk []byte) {
	if m.config.Unsolicited == nil || len(chunk) == 0 {
		return
	}

	m.unsolTail = append(m.unsolTail, chunk...)

	// Emit every complete line, keeping the remainder. Both CR and LF
	// terminate: modems emit "\r\n" but a read can land between the two,
	// and the empty piece that produces is simply skipped below.
	rest := m.unsolTail
	for {
		i := bytes.IndexAny(rest, "\r\n")
		if i < 0 {
			break
		}
		line := strings.TrimSpace(string(rest[:i]))
		rest = rest[i+1:]
		if strings.HasPrefix(line, "+") {
			m.config.Unsolicited(m.config.Name, line)
		}
	}
	// Compact rather than re-slicing forward, so the buffer does not
	// carry the whole window's dead bytes along under a live tail.
	m.unsolTail = append(m.unsolTail[:0], rest...)

	// A partial line that ALREADY cannot be a result code is discarded
	// now rather than kept for a terminator that changes nothing. This
	// is not tidiness: scanForRing returns the instant the token "RING"
	// appears in its buffer, which can be before that line's own CR has
	// been read — a plausible split, since the terminator follows a
	// character-time later. The bare "RING" would then sit here across
	// the poll window (Answer's ResetInputBuffer clears the DEVICE's
	// buffer, not this one), and the next genuine notification would
	// arrive glued to it as "RING+CMTI: ...", no longer start with '+',
	// and be dropped by the filter above — silently losing exactly the
	// hint this file exists to deliver.
	if t := bytes.TrimLeft(m.unsolTail, " \t\x00"); len(t) > 0 && t[0] != '+' {
		m.unsolTail = m.unsolTail[:0]
		return
	}

	// An unterminated run longer than the cap is not a line we are ever
	// going to complete — it is a wedged or babbling device. Drop it and
	// count, rather than growing a buffer on the call-answering path.
	if len(m.unsolTail) > maxUnsolicitedTail {
		m.unsolDropped++
		m.unsolTail = m.unsolTail[:0]
		m.debugLog("unsolicited: partial line exceeded %d bytes with no terminator, dropped (total drops: %d)",
			maxUnsolicitedTail, m.unsolDropped)
	}
}

// UnsolicitedDrops reports how many over-long partial lines this line has
// discarded. Diagnostics only.
func (m *Modem) UnsolicitedDrops() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.unsolDropped
}
