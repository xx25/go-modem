package modem

import "testing"

// TestLineReadyLockedConservativeWhenUnreadable: a nil/closed port — and,
// by the same GetModemStatusBits error path, a PTY whose status ioctl is
// unsupported — reports known=false, so the DSR gate never refuses a line
// whose DSR it cannot actually read.
func TestLineReadyLockedConservativeWhenUnreadable(t *testing.T) {
	m := &Modem{} // port nil
	ready, known := m.lineReadyLocked()
	if known {
		t.Fatal("known=true on nil port; want false (conservative)")
	}
	if ready {
		t.Fatal("ready=true on nil port; want false")
	}
}

// TestLineReadyPublicWrapperNoDeadlock: the public LineReady wrapper takes
// m.mu and delegates to lineReadyLocked, which must NOT lock — calling it
// here proves the split is correct (a double-lock would deadlock this test)
// and returns the same conservative verdict.
func TestLineReadyPublicWrapperNoDeadlock(t *testing.T) {
	m := &Modem{}
	if _, known := m.LineReady(); known {
		t.Fatal("LineReady known=true on nil port; want false")
	}
}
