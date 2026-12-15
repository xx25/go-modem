package modem

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// chunkReader replays a scripted sequence of (bytes, error) reads.
type chunkReader struct {
	steps []struct {
		data []byte
		err  error
	}
	i int
	// after is returned once the script runs out. nil means "behave like
	// a clean, quiet port"; a non-nil error keeps the window unreadable
	// for its whole duration, which is what a yanked device looks like.
	after error
}

func (c *chunkReader) add(data string, err error) *chunkReader {
	c.steps = append(c.steps, struct {
		data []byte
		err  error
	}{[]byte(data), err})
	return c
}

func (c *chunkReader) read(_ int, p []byte) (int, error) {
	if c.i >= len(c.steps) {
		time.Sleep(time.Millisecond)
		return 0, c.after
	}
	s := c.steps[c.i]
	c.i++
	n := copy(p, s.data)
	return n, s.err
}

func collect(out *[]string) func(string, string) {
	return func(_, text string) { *out = append(*out, text) }
}

// The RING return value must be byte-for-byte what it was before the
// sink existed, on ALL THREE exits — not just the one an implementer
// happens to reach for. The notification traffic is asserted alongside
// it, because the failure this guards against is one exit quietly
// dropping what the others deliver.

func TestScanForRingReturnsRingOnTheEarlyExit(t *testing.T) {
	r := (&chunkReader{}).add("+CMTI: \"SM\",3\r\nRING\r\n", nil)
	var got []string
	m := &Modem{config: Config{Name: "wavecom", Unsolicited: collect(&got)}}

	rings, err := scanForRing(2*time.Second, r.read, m.feedUnsolicitedLocked)
	if err != nil || rings != 1 {
		t.Fatalf("got rings=%d err=%v, want rings=1 err=nil", rings, err)
	}
	if len(got) != 1 || got[0] != `+CMTI: "SM",3` {
		t.Fatalf("notification lost on the RING-seen exit: %q", got)
	}
}

func TestScanForRingReturnsTimeoutAndStillDelivers(t *testing.T) {
	r := (&chunkReader{}).add("+CMTI: \"SM\",1\r\n", nil)
	var got []string
	m := &Modem{config: Config{Name: "wavecom", Unsolicited: collect(&got)}}

	rings, err := scanForRing(250*time.Millisecond, r.read, m.feedUnsolicitedLocked)
	if rings != 0 || err == nil || !strings.Contains(err.Error(), "timeout waiting for RING") {
		t.Fatalf("got rings=%d err=%v, want the plain timeout", rings, err)
	}
	if len(got) != 1 {
		t.Fatalf("notification lost on the timeout exit: %q", got)
	}
}

func TestScanForRingReportsUnreadablePortAndStillDelivers(t *testing.T) {
	boom := errors.New("EIO")
	r := (&chunkReader{after: boom}).add("+CUSD: 2,\"0411\",72\r\n", boom)
	var got []string
	m := &Modem{config: Config{Name: "wavecom", Unsolicited: collect(&got)}}

	// EVERY read in the window fails and not one comes back clean: that
	// is the signature of a device that has been unplugged, and it must
	// be distinguishable from a merely-quiet line.
	rings, err := scanForRing(250*time.Millisecond, r.read, m.feedUnsolicitedLocked)
	if rings != 0 || !errors.Is(err, ErrPortUnreadable) {
		t.Fatalf("got rings=%d err=%v, want ErrPortUnreadable", rings, err)
	}
	if len(got) != 1 || !strings.HasPrefix(got[0], "+CUSD:") {
		t.Fatalf("notification lost on the unreadable-port exit: %q", got)
	}
}

// A record split across two poll windows is the case a naive
// implementation gets wrong: each waitForRingLocked call opens a fresh
// RING buffer, so without a tail that outlives the call the consumer
// receives two unparseable fragments and no error anywhere.
func TestUnsolicitedRecordSurvivesAPollWindowBoundary(t *testing.T) {
	var got []string
	m := &Modem{config: Config{Name: "wavecom", Unsolicited: collect(&got)}}

	first := (&chunkReader{}).add("+CMTI: \"SM\"", nil)
	if _, err := scanForRing(150*time.Millisecond, first.read, m.feedUnsolicitedLocked); err == nil {
		t.Fatal("expected the first window to time out")
	}
	if len(got) != 0 {
		t.Fatalf("a partial line was emitted as if complete: %q", got)
	}

	second := (&chunkReader{}).add(",3\r\nRING\r\n", nil)
	if _, err := scanForRing(2*time.Second, second.read, m.feedUnsolicitedLocked); err != nil {
		t.Fatalf("second window: %v", err)
	}
	if len(got) != 1 || got[0] != `+CMTI: "SM",3` {
		t.Fatalf("the split record did not rejoin: %q", got)
	}
}

// RING, CONNECT, OK and the modem's own echo are the ring primitive's
// business. Forwarding them would push one queued notice per RING on
// every line on every call — noise that eventually drops the one message
// that mattered.
func TestUnsolicitedForwardsOnlyResultCodes(t *testing.T) {
	var got []string
	m := &Modem{config: Config{Name: "l", Unsolicited: collect(&got)}}
	m.feedUnsolicitedLocked([]byte("RING\r\nOK\r\nNO CARRIER\r\nATZ\r\n+CREG: 1\r\n"))
	if len(got) != 1 || got[0] != "+CREG: 1" {
		t.Fatalf("got %q, want only the +CREG line", got)
	}
}

func TestUnsolicitedDropsAnUnterminatedRun(t *testing.T) {
	var got []string
	m := &Modem{config: Config{Name: "l", Unsolicited: collect(&got)}}
	// It must START with '+', or the cheaper "this can never be a result
	// code" discard catches it first and the cap is never reached. The
	// cap exists for the other case: a babbling device emitting an
	// unterminated line that does look like one.
	m.feedUnsolicitedLocked([]byte("+" + strings.Repeat("x", maxUnsolicitedTail+10)))
	if m.unsolDropped != 1 {
		t.Fatalf("drops=%d, want 1", m.unsolDropped)
	}
	if len(m.unsolTail) != 0 {
		t.Fatalf("tail kept %d bytes after the drop", len(m.unsolTail))
	}
	// The buffer must still work afterwards.
	m.feedUnsolicitedLocked([]byte("+CMTI: \"SM\",2\r\n"))
	if len(got) != 1 {
		t.Fatalf("the framer did not recover after a drop: %q", got)
	}
}

// A nil sink is the common case — most lines are plain FTN answerers —
// and it must cost nothing, in particular not an unbounded buffer.
func TestUnsolicitedWithNoSinkBuffersNothing(t *testing.T) {
	m := &Modem{config: Config{Name: "l"}}
	m.feedUnsolicitedLocked([]byte(strings.Repeat("+CMTI: \"SM\",1\r\n", 100)))
	if len(m.unsolTail) != 0 {
		t.Fatalf("buffered %d bytes with no sink installed", len(m.unsolTail))
	}
}

// scanForRing returns the instant the token "RING" appears in its
// buffer, which can be BEFORE that line's own CR has been read. The bare
// token would otherwise sit in the tail across the poll window — Answer's
// ResetInputBuffer clears the device's buffer, not this one — and glue
// itself to the front of the next genuine notification, which would then
// no longer start with '+' and be dropped by the filter.
func TestUnsolicitedDiscardsAFragmentThatCannotBeAResultCode(t *testing.T) {
	var got []string
	m := &Modem{config: Config{Name: "wavecom", Unsolicited: collect(&got)}}

	// The RING arrives with no terminator; the watcher counts it and
	// returns immediately, mid-line.
	first := (&chunkReader{}).add("RING", nil)
	rings, err := scanForRing(2*time.Second, first.read, m.feedUnsolicitedLocked)
	if err != nil || rings != 1 {
		t.Fatalf("got rings=%d err=%v, want the ordinary RING-seen return", rings, err)
	}
	if len(m.unsolTail) != 0 {
		t.Fatalf("the bare RING was kept and will poison the next line: %q", m.unsolTail)
	}

	second := (&chunkReader{}).add("\r\n+CMTI: \"SM\",4\r\nRING\r\n", nil)
	if _, err := scanForRing(2*time.Second, second.read, m.feedUnsolicitedLocked); err != nil {
		t.Fatalf("second window: %v", err)
	}
	if len(got) != 1 || got[0] != `+CMTI: "SM",4` {
		t.Fatalf("the notification after a bare RING was lost: %q", got)
	}
}
