package modem

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/xx25/go-serial/v2"
)

// These tests exercise writeChunked's CONTROL FLOW + error classification
// with fakes. They deliberately do NOT prove the real kernel-block case —
// that a write parked under a wedged line is breakable is proven by the
// fork's TestWriteBreaksOnClose (a pty buffer-full + Close integration
// test), which the pure fakes here cannot model.

// noCTS is the conservative ctsLow used by most cases: CTS unreadable, so
// the gate never fires and every attempt runs.
func noCTS() (bool, bool) { return false, false }

func neverCarrierLost() bool { return false }

// TestWriteChunkedSuccess: a single attempt that takes everything returns
// the full count and no error.
func TestWriteChunkedSuccess(t *testing.T) {
	b := make([]byte, 100)
	calls := 0
	n, err := writeChunked(b, time.Time{},
		func(p []byte) (int, error) { calls++; return len(p), nil },
		noCTS, neverCarrierLost)
	if err != nil || n != len(b) {
		t.Fatalf("got n=%d err=%v, want n=%d err=nil", n, err, len(b))
	}
	if calls == 0 {
		t.Fatal("attempt was never called")
	}
}

// TestWriteChunkedPartialProgress: attempts that each take part of the
// buffer accumulate to the full length.
func TestWriteChunkedPartialProgress(t *testing.T) {
	b := make([]byte, 10000) // > writeChunkSize, so >1 chunk regardless
	n, err := writeChunked(b, time.Time{},
		func(p []byte) (int, error) {
			// Take half of whatever is offered (at least 1 byte).
			take := len(p) / 2
			if take == 0 {
				take = len(p)
			}
			return take, nil
		},
		noCTS, neverCarrierLost)
	if err != nil || n != len(b) {
		t.Fatalf("got n=%d err=%v, want n=%d err=nil", n, err, len(b))
	}
}

// TestWriteChunkedCarrierLost: a dropped call aborts fatally with the
// partial count, and stops feeding bytes to the dead line.
func TestWriteChunkedCarrierLost(t *testing.T) {
	b := make([]byte, 10000)
	calls := 0
	carrier := false
	n, err := writeChunked(b, time.Time{},
		func(p []byte) (int, error) {
			calls++
			carrier = true // drop the carrier after the first write
			return 100, nil
		},
		noCTS,
		func() bool { return carrier })
	if !errors.Is(err, ErrCarrierLost) {
		t.Fatalf("got err=%v, want ErrCarrierLost", err)
	}
	if n != 100 {
		t.Fatalf("got partial n=%d, want 100", n)
	}
	if calls != 1 {
		t.Fatalf("attempt called %d times, want 1 (must stop after carrier loss)", calls)
	}
}

// TestWriteChunkedWriteFailedPollTick: a serial.WriteFailed is a poll tick,
// not a failure — the loop retries and eventually completes.
func TestWriteChunkedWriteFailedPollTick(t *testing.T) {
	b := make([]byte, 100)
	calls := 0
	n, err := writeChunked(b, time.Time{},
		func(p []byte) (int, error) {
			calls++
			if calls < 3 {
				// No progress, timed-out attempt (backpressure).
				return 0, serial.NewPortError(serial.WriteFailed, nil)
			}
			return len(p), nil
		},
		noCTS, neverCarrierLost)
	if err != nil || n != len(b) {
		t.Fatalf("got n=%d err=%v, want n=%d err=nil", n, err, len(b))
	}
	if calls != 3 {
		t.Fatalf("attempt called %d times, want 3 (two poll ticks then success)", calls)
	}
}

// TestWriteChunkedPortClosed: a serial.PortClosed (Close/ForceClose) is
// fatal and maps to net.ErrClosed.
func TestWriteChunkedPortClosed(t *testing.T) {
	b := make([]byte, 100)
	n, err := writeChunked(b, time.Time{},
		func(p []byte) (int, error) {
			return 40, serial.NewPortError(serial.PortClosed, nil)
		},
		noCTS, neverCarrierLost)
	if !errors.Is(err, net.ErrClosed) {
		t.Fatalf("got err=%v, want net.ErrClosed", err)
	}
	if n != 40 {
		t.Fatalf("got partial n=%d, want 40", n)
	}
}

// TestWriteChunkedDeadline: an exceeded write deadline aborts with a
// net timeout error.
func TestWriteChunkedDeadline(t *testing.T) {
	b := make([]byte, 100)
	past := time.Now().Add(-time.Second)
	calls := 0
	n, err := writeChunked(b, past,
		func(p []byte) (int, error) { calls++; return len(p), nil },
		noCTS, neverCarrierLost)
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("got err=%v, want net timeout error", err)
	}
	if n != 0 || calls != 0 {
		t.Fatalf("got n=%d calls=%d, want 0/0 (deadline checked before first write)", n, calls)
	}
}

// TestWriteChunkedCTSGateSkipsWrite: when CTS is positively low the gate
// must NOT issue a write attempt; it polls until carrier/deadline resolve.
func TestWriteChunkedCTSGateSkipsWrite(t *testing.T) {
	b := make([]byte, 100)
	calls := 0
	carrier := false
	n, err := writeChunked(b, time.Time{},
		func(p []byte) (int, error) { calls++; return len(p), nil },
		func() (bool, bool) {
			// CTS known-low; after the first gate poll, drop the carrier so
			// the loop terminates without ever writing.
			carrier = true
			return true, true
		},
		func() bool { return carrier })
	if !errors.Is(err, ErrCarrierLost) {
		t.Fatalf("got err=%v, want ErrCarrierLost", err)
	}
	if calls != 0 {
		t.Fatalf("attempt called %d times, want 0 (CTS gate must skip the write)", calls)
	}
	if n != 0 {
		t.Fatalf("got n=%d, want 0", n)
	}
}
