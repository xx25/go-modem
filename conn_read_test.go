package modem

import (
	"bufio"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xx25/go-serial/v2"
)

// These tests exercise readPolled's CONTROL FLOW + error classification
// with fakes, mirroring conn_write_test.go. The load-bearing property is
// the io.Reader contract: readPolled NEVER returns (0, nil) for a
// non-empty buffer — bufio-based consumers (go-hydra, go-zmodem) turn
// 100 consecutive (0, nil) reads into io.ErrNoProgress, which kills
// any long transfer that has a quiet gap in it.

func noDeadline() time.Time { return time.Time{} }

// tickAttempt returns an attempt func that yields empty ticks (0, nil)
// for the first n calls, then hands over one data byte.
func tickAttempt(emptyTicks int, calls *int) func(int, []byte) (int, error) {
	return func(_ int, p []byte) (int, error) {
		*calls++
		if *calls <= emptyTicks {
			return 0, nil
		}
		p[0] = 0xA5
		return 1, nil
	}
}

// TestReadPolledNeverReturnsZeroNil: empty ticks are looped over, never
// surfaced; the first real byte comes back.
func TestReadPolledNeverReturnsZeroNil(t *testing.T) {
	b := make([]byte, 16)
	calls := 0
	n, err := readPolled(b, noDeadline, tickAttempt(120, &calls), neverCarrierLost)
	if err != nil || n != 1 {
		t.Fatalf("got n=%d err=%v, want n=1 err=nil", n, err)
	}
	if calls != 121 {
		t.Fatalf("attempt called %d times, want 121 (120 empty ticks + data)", calls)
	}
	if b[0] != 0xA5 {
		t.Fatal("data byte not delivered")
	}
}

// TestReadPolledConcurrentDeadlineUnblocks: with no deadline the loop
// blocks — until another goroutine's expired-deadline store (the Hydra
// shim's teardown poke) is observed on the next tick and the loop exits
// with a timeout error, not (0, nil).
func TestReadPolledConcurrentDeadlineUnblocks(t *testing.T) {
	var dl atomic.Pointer[time.Time]
	load := func() time.Time {
		if p := dl.Load(); p != nil {
			return *p
		}
		return time.Time{}
	}
	calls := 0
	attempt := func(_ int, _ []byte) (int, error) {
		calls++
		if calls == 5 {
			// The "other goroutine" pokes an already-expired deadline
			// mid-read (modelled synchronously for determinism; the
			// real cross-goroutine visibility is the atomic's job and
			// is exercised under -race by the driver-level test).
			past := time.Now().Add(-time.Second)
			dl.Store(&past)
		}
		return 0, nil // quiet line, forever
	}
	n, err := readPolled(make([]byte, 4), load, attempt, neverCarrierLost)
	if n != 0 {
		t.Fatalf("n=%d, want 0", n)
	}
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("err=%v, want a net timeout error", err)
	}
	if calls != 5 {
		t.Fatalf("attempt called %d times, want 5 (deadline observed on the next tick)", calls)
	}
}

// TestReadPolledDeadlineAlreadyExpired: a past deadline fails immediately
// with a timeout error and zero attempts.
func TestReadPolledDeadlineAlreadyExpired(t *testing.T) {
	past := time.Now().Add(-time.Minute)
	calls := 0
	n, err := readPolled(make([]byte, 4),
		func() time.Time { return past },
		func(_ int, _ []byte) (int, error) { calls++; return 0, nil },
		neverCarrierLost)
	if n != 0 || calls != 0 {
		t.Fatalf("n=%d calls=%d, want 0/0", n, calls)
	}
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("err=%v, want a net timeout error", err)
	}
}

// TestReadPolledCarrierLostMidWait: a dropped call aborts the wait
// fatally on the tick after DCD drops.
func TestReadPolledCarrierLostMidWait(t *testing.T) {
	calls := 0
	lost := func() bool { return calls >= 3 }
	n, err := readPolled(make([]byte, 4), noDeadline,
		func(_ int, _ []byte) (int, error) { calls++; return 0, nil },
		lost)
	if n != 0 || !errors.Is(err, ErrCarrierLost) {
		t.Fatalf("got n=%d err=%v, want 0/ErrCarrierLost", n, err)
	}
	if calls != 3 {
		t.Fatalf("attempt called %d times, want 3", calls)
	}
}

// TestReadPolledPortClosedMapsToErrClosed: PortClosed becomes the
// canonical net.ErrClosed (parity with writeChunked) so the Hydra
// driver's isPeerClosed classifies a concurrently-closed port as a
// clean transport-closed exit.
func TestReadPolledPortClosedMapsToErrClosed(t *testing.T) {
	n, err := readPolled(make([]byte, 4), noDeadline,
		func(_ int, _ []byte) (int, error) {
			return 0, serial.NewPortError(serial.PortClosed, nil)
		},
		neverCarrierLost)
	if n != 0 || !errors.Is(err, net.ErrClosed) {
		t.Fatalf("got n=%d err=%v, want 0/net.ErrClosed", n, err)
	}
}

// TestReadPolledOtherErrorsVerbatim: non-PortClosed errors pass through
// untouched.
func TestReadPolledOtherErrorsVerbatim(t *testing.T) {
	boom := errors.New("boom")
	_, err := readPolled(make([]byte, 4), noDeadline,
		func(_ int, _ []byte) (int, error) { return 0, boom },
		neverCarrierLost)
	if !errors.Is(err, boom) {
		t.Fatalf("err=%v, want boom verbatim", err)
	}
}

// TestReadPolledZeroLengthBuffer: io.Reader permits (0, nil) for an
// empty buffer, and go-serial returns instantly for size 0 — the guard
// must short-circuit with zero attempts instead of busy-spinning.
func TestReadPolledZeroLengthBuffer(t *testing.T) {
	calls := 0
	n, err := readPolled(nil, noDeadline,
		func(_ int, _ []byte) (int, error) { calls++; return 0, nil },
		neverCarrierLost)
	if n != 0 || err != nil || calls != 0 {
		t.Fatalf("got n=%d err=%v calls=%d, want 0/nil/0", n, err, calls)
	}
}

// pollingReader adapts readPolled to io.Reader the way ModemConn.Read
// does, backed by an attempt that yields many empty ticks between bytes.
type pollingReader struct {
	calls int
	sent  int
	data  []byte
}

func (r *pollingReader) Read(p []byte) (int, error) {
	return readPolled(p, noDeadline,
		func(_ int, q []byte) (int, error) {
			r.calls++
			// 150 empty ticks between every delivered byte — well past
			// bufio's 100-empty-reads no-progress budget, if they leaked.
			if r.calls%150 != 0 {
				return 0, nil
			}
			if r.sent >= len(r.data) {
				return 0, io.EOF
			}
			q[0] = r.data[r.sent]
			r.sent++
			return 1, nil
		},
		neverCarrierLost)
}

// TestReadPolledNeverTripsBufioNoProgress pins the production failure:
// go-hydra reads the modem through bufio.Reader.ReadByte with no
// deadline. 150 quiet ticks per byte must never surface as
// io.ErrNoProgress ("multiple Read calls return no data or error").
func TestReadPolledNeverTripsBufioNoProgress(t *testing.T) {
	want := []byte{0x1B, 0x02, 0xFF}
	br := bufio.NewReaderSize(&pollingReader{data: want}, 8192) // go-hydra's size
	for i, w := range want {
		got, err := br.ReadByte()
		if errors.Is(err, io.ErrNoProgress) {
			t.Fatalf("byte %d: bufio no-progress leaked through: %v", i, err)
		}
		if err != nil {
			t.Fatalf("byte %d: %v", i, err)
		}
		if got != w {
			t.Fatalf("byte %d: got %#x want %#x", i, got, w)
		}
	}
	if _, err := br.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatal("want EOF after data drained")
	}
}
