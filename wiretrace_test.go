package modem

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// discardLogger drops everything.
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// TestWireTracerRoundTrip is the happy path: records emitted on the
// (would-be) hot path come back out of the drain goroutine formatted as the
// historical "RX/TX %q" lines, tagged with the line prefix. stop() flushes,
// so reading the sink after it is race-free and complete.
func TestWireTracerRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	tr := newWireTracer(&buf, "LINEA", discardLogger())
	tr.emit('R', []byte("ABC"))
	tr.emit('T', []byte("xyz\r"))
	tr.stop()

	out := buf.String()
	if !strings.Contains(out, `[LINEA] RX     "ABC"`) {
		t.Errorf("missing RX line in:\n%s", out)
	}
	if !strings.Contains(out, `[LINEA] TX     "xyz\r"`) {
		t.Errorf("missing TX line in:\n%s", out)
	}
}

// blockingSink blocks every Write until release is closed. It models a wedged
// trace sink (a stalled disk, an in-line rotation, a full pipe) so we can
// prove the producer's emit never inherits that latency.
type blockingSink struct {
	release <-chan struct{}
	mu      sync.Mutex
	buf     bytes.Buffer
}

func (s *blockingSink) Write(p []byte) (int, error) {
	<-s.release
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *blockingSink) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// TestWireTracerEmitNeverBlocksOnSlowSink pins R3: emit must drop, never wait.
// With the drain goroutine wedged on a blocking sink, a burst far larger than
// the ring must still complete near-instantly (proving emit is non-blocking)
// and the overflow must be dropped, not buffered unboundedly. The burst of
// 4096 emits finishes in well under one flush tick, so the drainer never gets
// to consume a slot before the ring fills — every record past traceSlots drops.
func TestWireTracerEmitNeverBlocksOnSlowSink(t *testing.T) {
	release := make(chan struct{})
	sink := &blockingSink{release: release}
	tr := newWireTracer(sink, "LINEB", discardLogger())

	const burst = 4096
	payload := []byte("0123456789") // 10 bytes/record
	start := time.Now()
	for i := 0; i < burst; i++ {
		tr.emit('R', payload)
	}
	elapsed := time.Since(start)

	// If even one emit had blocked on the sink, the burst could not finish
	// this fast. The bound is deliberately generous for CI noise.
	if elapsed > 500*time.Millisecond {
		t.Fatalf("burst of %d emits took %v; emit is blocking on the sink", burst, elapsed)
	}

	// Drop-on-full must have engaged: the ring holds at most traceSlots
	// records, so the rest are dropped.
	if dropped := tr.dropped.Load(); dropped == 0 {
		t.Fatalf("expected dropped > 0 with a wedged sink and a %d-record burst into a %d-slot ring", burst, traceSlots)
	}

	// Release the sink BEFORE stop so the final flush can complete; then the
	// drain goroutine emits the dropped-bytes marker and the retained records.
	close(release)
	tr.stop()

	out := sink.String()
	if !strings.Contains(out, "wire trace dropped") {
		t.Errorf("expected a dropped-bytes marker in the trace output:\n%s", out)
	}
}

// TestWireTracerEmitZeroAlloc pins R2: emit allocates nothing on the producer
// goroutine, on BOTH the success path and the drop path. The drain goroutine
// is stopped first so its (expected) formatting allocations cannot pollute the
// per-call measurement; the ring then fills during the run, so the measured
// calls exercise the reserve-and-copy path and, once full, the drop path.
func TestWireTracerEmitZeroAlloc(t *testing.T) {
	tr := newWireTracer(io.Discard, "LINEC", discardLogger())
	tr.stop() // no concurrent drainer allocations during measurement
	payload := []byte("0123456789abcdef")

	got := testing.AllocsPerRun(2000, func() {
		tr.emit('R', payload)
	})
	if got != 0 {
		t.Errorf("emit allocated %.0f per call (success+drop paths); want 0", got)
	}
}

// TestWireTracerConcurrentEmit exercises the multi-producer ring under -race:
// RX and TX producers emit concurrently while the single drain goroutine
// consumes. The reservation CAS + per-slot publish/free sequence must keep the
// ring race-clean and never format a torn record. stop() establishes the
// happens-before for reading the sink.
func TestWireTracerConcurrentEmit(t *testing.T) {
	var buf bytes.Buffer
	tr := newWireTracer(&buf, "LINED", discardLogger())

	const producers = 4
	const perProducer = 3000
	var wg sync.WaitGroup
	for g := 0; g < producers; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			payload := []byte(fmt.Sprintf("p%d-data", g))
			for i := 0; i < perProducer; i++ {
				dir := byte('R')
				if i%2 == 0 {
					dir = 'T'
				}
				tr.emit(dir, payload)
			}
		}(g)
	}
	wg.Wait()
	tr.stop()

	// Every line the drainer produced must be one of the well-formed shapes
	// (RX, TX, or a TRACE drop marker) — proving no torn/partial records.
	for _, line := range strings.Split(strings.TrimRight(buf.String(), "\n"), "\n") {
		if line == "" {
			continue
		}
		if !strings.Contains(line, "] RX     ") &&
			!strings.Contains(line, "] TX     ") &&
			!strings.Contains(line, "] TRACE  ") {
			t.Fatalf("malformed trace line: %q", line)
		}
	}
}

// TestWireTracerSlabTruncation pins the oversized-read policy: a payload larger
// than one slab is copied up to the slab bound and the excess counted as
// dropped (truncated, never grown — growing would allocate on the producer).
// The retained prefix is still emitted, tagged with a truncation marker.
func TestWireTracerSlabTruncation(t *testing.T) {
	var buf bytes.Buffer
	tr := newWireTracer(&buf, "LINEE", discardLogger())

	big := make([]byte, traceSlabSize+100)
	for i := range big {
		big[i] = 'a'
	}
	tr.emit('R', big)
	tr.stop()

	// Assert on the drained output, not the live counter: stop() drains,
	// which Swaps the dropped counter to zero and emits its marker, so
	// reading tr.dropped afterwards would always see 0.
	out := buf.String()
	if !strings.Contains(out, "...+100 truncated...") {
		t.Errorf("expected a per-record truncation marker for an oversized read:\n%s", out[:min(len(out), 200)])
	}
	if !strings.Contains(out, "dropped 100 bytes") {
		t.Errorf("expected the 100 over-slab bytes to be counted as dropped:\n%s", out[:min(len(out), 200)])
	}
}
