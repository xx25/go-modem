package modem

import (
	"errors"
	"net"
	"testing"
)

// Once a low DCD has been latched, every Read/Write must short-circuit to
// ErrCarrierLost without touching the port — this is what turns a dropped
// call into a fast, fatal abort instead of a ~90s spin on the modem's
// command-mode local echo.
func TestModemConnCarrierLostShortCircuits(t *testing.T) {
	m := &Modem{} // port nil — proves the short-circuit precedes any port use
	c := m.GetConn()
	c.lostCarrier.Store(true)

	if _, err := c.Read(make([]byte, 8)); !errors.Is(err, ErrCarrierLost) {
		t.Fatalf("Read after carrier loss = %v, want ErrCarrierLost", err)
	}
	if _, err := c.Write([]byte("ZRINIT")); !errors.Is(err, ErrCarrierLost) {
		t.Fatalf("Write after carrier loss = %v, want ErrCarrierLost", err)
	}
}

// When DCD cannot be determined we must NOT infer a hangup: PTY/tcpser rig
// fds have no carrier line and a transient ioctl failure is inconclusive.
// dcdDropped models that as "still connected" so the test rigs and a
// momentarily-busy modem are never aborted.
func TestDcdDroppedConservativeWhenUndetermined(t *testing.T) {
	// port nil → cannot read status → not a carrier loss.
	if (&Modem{inDataMode: true}).dcdDropped() {
		t.Fatal("dcdDropped with nil port should be false (cannot determine)")
	}
	// not in data mode → no call up → DCD being low is expected, not a drop.
	if (&Modem{}).dcdDropped() {
		t.Fatal("dcdDropped outside data mode should be false")
	}
}

// With no carrier latched and DCD unreadable, carrierLost() stays false and
// Read falls through to its normal closed-port error rather than masquerading
// the closed fd as a carrier loss.
func TestModemConnNoFalsePositiveCarrierLoss(t *testing.T) {
	m := &Modem{inDataMode: true} // port nil → dcdDropped() false
	c := m.GetConn()

	if c.carrierLost() {
		t.Fatal("carrierLost should be false when DCD is unreadable")
	}
	if _, err := c.Read(make([]byte, 8)); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Read with nil port = %v, want net.ErrClosed (not a carrier loss)", err)
	}
	if c.lostCarrier.Load() {
		t.Fatal("lostCarrier must not latch when DCD could not be read")
	}
}

// Abort ends the data phase locally: every Read and Write fails from
// then on, without touching the port and without a hang-up — the line
// is still the session's until its owner closes it.
func TestModemConnAbortFailsIOWithoutTouchingTheLine(t *testing.T) {
	m := &Modem{inDataMode: true} // port nil — any port use would be net.ErrClosed
	c := m.GetConn()
	c.Abort()
	c.Abort() // idempotent

	if _, err := c.Read(make([]byte, 8)); !errors.Is(err, ErrAborted) {
		t.Fatalf("Read after Abort = %v, want ErrAborted", err)
	}
	if _, err := c.Write([]byte("RPOS")); !errors.Is(err, ErrAborted) {
		t.Fatalf("Write after Abort = %v, want ErrAborted", err)
	}
	if !m.inDataMode {
		t.Fatal("Abort must not hang up: the modem leaves data mode only on the session's close")
	}
	if c.lostCarrier.Load() {
		t.Fatal("an abort is not a carrier loss")
	}
}

// An I/O the latch ends in the MIDDLE of its poll is reported as an
// abort, not as a carrier loss: the session record must not blame the
// line for a call we ended ourselves.
func TestModemConnAbortMidPollIsNotACarrierLoss(t *testing.T) {
	c := (&Modem{inDataMode: true}).GetConn()
	c.Abort()
	err := ErrCarrierLost // what the polling loops return when carrierLost() turns true
	c.nameAbort(&err)
	if !errors.Is(err, ErrAborted) {
		t.Fatalf("mid-poll abort reported as %v, want ErrAborted", err)
	}

	real := (&Modem{inDataMode: true}).GetConn()
	real.lostCarrier.Store(true)
	real.Abort()
	err = ErrCarrierLost
	real.nameAbort(&err)
	if !errors.Is(err, ErrCarrierLost) {
		t.Fatalf("a real carrier loss must keep its name, got %v", err)
	}
}
