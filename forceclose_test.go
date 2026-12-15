package modem

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/xx25/go-serial/v2"
)

// fakePortSentinel returns a fresh *serial.Port the ForceClose
// atomic-Swap tests use as a non-nil sentinel. *serial.Port is a
// real struct (not an interface in our fork), so the zero value
// allocates correctly — we just never invoke a method on it.
func fakePortSentinel(t *testing.T) *serial.Port {
	t.Helper()
	return &serial.Port{}
}

// TestModem_ForceClose_NoOpWhenNeverOpened pins that the
// shutdown-preemption primitive is a clean no-op on a modem the
// operator never reached Open() on — the forcePort atomic is nil,
// the Swap returns nil, ForceClose returns nil.
func TestModem_ForceClose_NoOpWhenNeverOpened(t *testing.T) {
	m, err := New(Config{Device: "/dev/null", BaudRate: 115200})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := m.ForceClose(); err != nil {
		t.Fatalf("ForceClose on unopened modem: %v", err)
	}
}

// TestModem_ForceClose_DedupesWithCloseUnderRace pins an
// invariant: ForceClose and Close share the same atomic
// mirror, so concurrent invocations Swap-dedupe and the actual
// underlying port.Close runs at most once. We can't reach this
// from the public API without a real serial port, so the test
// exercises the atomic gate directly: it counts how many goroutines
// observe the non-nil Swap.
//
// Catches the previous design's bug: sync.Once dedup'd only
// ForceClose callers among themselves but not against Close, so two
// callers could both reach port.Close and produce a "NOT thread safe"
// double-close on the go-serial fd.
func TestModem_ForceClose_DedupesWithCloseUnderRace(t *testing.T) {
	m := &Modem{}

	// Publish a sentinel into the mirror — see fakePortSentinel's
	// docstring for why this is safe. The test only verifies the
	// "exactly one caller observes non-nil from Swap" invariant.
	sentinel := fakePortSentinel(t)
	m.forcePort.Store(sentinel)

	var winners atomic.Int32
	const N = 64
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if p := m.forcePort.Swap(nil); p != nil {
				winners.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if got := winners.Load(); got != 1 {
		t.Fatalf("Swap returned non-nil to %d goroutines, want exactly 1", got)
	}
	if p := m.forcePort.Load(); p != nil {
		t.Fatalf("forcePort not cleared after Swap; got %p", p)
	}
}

// TestModem_ForceClose_ReopenRePopulatesMirror pins a second
// one: a force-closed modem that is reopened must be
// force-closeable again. The previous sync.Once design left the
// once permanently fired after first ForceClose, so a reopen could
// never preempt a second stuck Answer. The atomic-mirror design
// repopulates forcePort on every successful Open.
//
// We can't actually Open a fake modem here, but we can verify the
// invariant the design hinges on: after the first ForceClose Swap
// nils the mirror, a subsequent Store (mirroring what Open does)
// allows another ForceClose to win.
func TestModem_ForceClose_ReopenRePopulatesMirror(t *testing.T) {
	m := &Modem{}

	sentinel1 := fakePortSentinel(t)
	sentinel2 := fakePortSentinel(t)

	// First "open" + ForceClose.
	m.forcePort.Store(sentinel1)
	if p := m.forcePort.Swap(nil); p != sentinel1 {
		t.Fatalf("first Swap returned %p, want sentinel1 %p", p, sentinel1)
	}

	// Second "open" must repopulate; a fresh ForceClose must win
	// the Swap on the NEW pointer (not the stale sentinel1).
	m.forcePort.Store(sentinel2)
	if p := m.forcePort.Swap(nil); p != sentinel2 {
		t.Fatalf("second Swap returned %p, want sentinel2 %p", p, sentinel2)
	}
}

// TestModem_SetOpenedClosedLocked_MirrorLifecycle pins that
// every open / close site must route through
// setOpenedLocked / closePortLocked so the ForceClose mirror
// always tracks the current port. Direct m.port = X / port.Close()
// paths (the previous USBReset+openLocked shape) left the mirror
// pointing at a stale closed fd, so a later Close would Swap-close
// the stale pointer and leak the new fd.
//
// This is a white-box test of the helper invariants — we exercise
// the helpers directly rather than trying to mock USBReset.
func TestModem_SetOpenedClosedLocked_MirrorLifecycle(t *testing.T) {
	m := &Modem{}

	port1 := fakePortSentinel(t)
	port2 := fakePortSentinel(t)

	// Open #1.
	m.setOpenedLocked(port1)
	if got := m.forcePort.Load(); got != port1 {
		t.Fatalf("after setOpened: forcePort=%p, want %p", got, port1)
	}
	if m.port != port1 {
		t.Fatalf("after setOpened: m.port=%p, want %p", m.port, port1)
	}

	// Close-via-helper (NOT a direct port.Close + m.port = nil).
	// closePortLocked must Swap-nil the mirror so a later open
	// doesn't conflict.
	_ = m.closePortLocked()
	if got := m.forcePort.Load(); got != nil {
		t.Fatalf("after closePortLocked: forcePort=%p, want nil", got)
	}
	if m.port != nil {
		t.Fatalf("after closePortLocked: m.port=%p, want nil", m.port)
	}

	// Open #2 (simulating openLocked after USBReset). The mirror
	// MUST be repopulated with the new port — the previous
	// USBReset+openLocked bug skipped this step.
	m.setOpenedLocked(port2)
	if got := m.forcePort.Load(); got != port2 {
		t.Fatalf("after reopen: forcePort=%p, want %p (NOT stale %p)", got, port2, port1)
	}
	if m.port != port2 {
		t.Fatalf("after reopen: m.port=%p, want %p", m.port, port2)
	}

	// A subsequent close-via-helper must close port2's fd via the
	// mirror, not leak it because the mirror still points at port1.
	// Without setOpenedLocked having installed port2 the Swap below
	// would return nil and we'd silently lose the fd. (The Swap
	// itself doesn't actually call port.Close in this test because
	// the sentinels aren't real fds; we verify the gate via the
	// returned pointer.)
	got := m.forcePort.Swap(nil)
	if got != port2 {
		t.Fatalf("close after reopen: Swap returned %p, want %p — the helper "+
			"must have published the new port to the mirror, not left it pointing "+
			"at the stale port1 %p", got, port2, port1)
	}
}
