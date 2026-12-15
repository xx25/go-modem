package modem

import (
	"bufio"
	"fmt"
	"io"
	"log/slog"
	"sync/atomic"
	"time"
)

// wireTracer decouples the per-byte data-phase wire trace (RX/TX %q dumps)
// from the serial read/write goroutines that produce it. It is the fix for
// a corruption seen on real lines: the old trace
// did a synchronous, unbuffered fmt.Fprintf under a shared log
// mutex on the same goroutine that must keep draining the FTDI RX FIFO, so
// any hiccup in the log subsystem (lock contention, a write() to a busy
// disk, an in-line rotation, a full journald pipe) parked the read loop,
// backed up the serial buffer stack, and dropped bytes mid-transfer
// (spurious CRC re-gets, ~10-100x more errors with the trace on).
//
// The contract here is one-directional: under load we lose TRACE detail,
// never transfer bytes. The producing goroutine (the one calling
// port.Read / port.Write) does a bounded, allocation-free, non-blocking
// enqueue and NOTHING else before its next port operation:
//
//   - Reserve a ring slot, then copy only into that slot's PREALLOCATED
//     slab. No per-record allocation, no string(p)/%q, no channel send of
//     fresh memory — even on the drop path.
//   - If no slot is free, bump an atomic counter and return immediately.
//     emit never waits on a full ring, a contended lock, or a slow write.
//
// A single dedicated drain goroutine owns ALL formatting (%q) and the
// (possibly blocking) write to the trace sink. It also owns every
// writer-error / ENOSPC concern: a failed write is counted and warned
// once, it never propagates back to the producer and never fails a
// session.
//
// The ring is a bounded multi-producer/single-consumer queue using
// per-slot sequence numbers (the Vyukov bounded-queue scheme). Multiple
// producers are real: RX (read goroutine) and TX (write goroutine) can
// emit concurrently for one full-duplex line, and the command-mode AT
// paths emit too. The per-slot seq both serialises the reservation
// (producers CAS the head) and publishes the slot to the drainer (the
// drainer never formats a half-written record). The seq Store/Load pairs
// are the happens-before edges that order each slab's plain byte copy
// before the drainer reads it, so the whole thing is race-clean.
type wireTracer struct {
	mask    uint64
	ring    []traceRec
	enqueue atomic.Uint64 // next producer reservation position
	dequeue uint64        // consumer position (drain goroutine only)
	dropped atomic.Uint64 // bytes dropped while the ring was full (incl. slab overflow)

	w      io.Writer
	prefix string
	logger *slog.Logger

	quit chan struct{}
	done chan struct{}
}

const (
	// traceSlots is the ring depth (must be a power of two for the mask).
	// At a 115200 DTE rate with V.42bis bursts the data path produces on
	// the order of hundreds of port.Read records per second per line; 512
	// slots is one-to-two seconds of buffering, enough to ride out a log
	// rotation or a disk write stall on the dedicated trace writer before
	// drop-on-full kicks in.
	traceSlots = 512
	// traceSlabSize is the preallocated per-slot buffer. It matches the
	// go-zmodem 4 KiB bufio refill ceiling, so a single data-phase read
	// never exceeds one slab in practice; an oversized read is copied up
	// to this bound and the excess counted as dropped (truncated, never
	// grown — growing would allocate on the producer goroutine). Ring
	// footprint is traceSlots*traceSlabSize = 2 MiB per traced line,
	// allocated only when the trace is enabled.
	traceSlabSize = 4096

	// traceFlushInterval bounds how long a record can sit in the ring
	// before the drain goroutine flushes it to the sink — short enough for
	// a near-live tail, long enough that an idle line costs almost nothing.
	traceFlushInterval = 25 * time.Millisecond
	// traceWriteErrWarnThreshold is how many consecutive sink-write
	// failures the drainer tolerates before it logs one warning on the
	// main logger. The trace keeps draining (and discarding) regardless —
	// a wedged trace sink must never back the ring up into a transfer.
	traceWriteErrWarnThreshold = 8
)

type traceRec struct {
	// seq publishes the slot. A producer that has reserved position p
	// stores p+1 once its copy is complete; the drainer waits for that
	// before reading the slot, then stores p+traceSlots to free it for the
	// producer that will reserve the same index one lap later.
	seq      atomic.Uint64
	ts       time.Time
	n        int  // valid bytes in buf
	overflow int  // bytes of this record that did not fit the slab
	dir      byte // 'R' (RX) or 'T' (TX)
	buf      [traceSlabSize]byte
}

// newWireTracer builds a tracer over sink (the dedicated, bounded trace
// writer) and starts its drain goroutine. prefix identifies the line in
// each trace line (the modem name or device). logger receives the
// single warning if the sink wedges. Call stop to flush and shut down.
func newWireTracer(sink io.Writer, prefix string, logger *slog.Logger) *wireTracer {
	if logger == nil {
		logger = slog.Default()
	}
	t := &wireTracer{
		mask:   traceSlots - 1,
		ring:   make([]traceRec, traceSlots),
		w:      sink,
		prefix: prefix,
		logger: logger,
		quit:   make(chan struct{}),
		done:   make(chan struct{}),
	}
	// Seed each slot's sequence to its index so the first lap reserves
	// cleanly: producer at position i sees seq==i (diff 0) and may claim it.
	for i := range t.ring {
		t.ring[i].seq.Store(uint64(i))
	}
	go t.run()
	return t
}

// emit enqueues one RX/TX record. It runs on the serial read/write
// goroutine and is the hot path, so it is allocation-free and never
// blocks: it reserves a slot, copies into preallocated memory, and
// publishes — or, if the ring is full, counts the bytes as dropped and
// returns. dir is 'R' for RX or 'T' for TX.
func (t *wireTracer) emit(dir byte, p []byte) {
	for {
		pos := t.enqueue.Load()
		slot := &t.ring[pos&t.mask]
		seq := slot.seq.Load()
		switch diff := int64(seq) - int64(pos); {
		case diff == 0:
			// Slot is free at this lap; try to claim it.
			if t.enqueue.CompareAndSwap(pos, pos+1) {
				n := copy(slot.buf[:], p)
				slot.dir = dir
				slot.ts = time.Now()
				slot.n = n
				slot.overflow = len(p) - n
				if over := len(p) - n; over > 0 {
					t.dropped.Add(uint64(over))
				}
				slot.seq.Store(pos + 1) // publish to the drainer
				return
			}
			// Lost the race to another producer; reload and retry.
		case diff < 0:
			// The slot the drainer has not yet freed: the ring is full.
			// Drop this record rather than wait — losing trace, not bytes.
			t.dropped.Add(uint64(len(p)))
			return
		default:
			// Another producer reserved this position but has not
			// published yet; reload head and retry. Bounded by that
			// producer's in-flight memcpy (sub-microsecond).
		}
	}
}

// run is the drain goroutine: it owns the bufio writer, all %q formatting,
// every (possibly blocking) sink write, and the writer-error policy. The
// producer goroutines never touch any of this.
func (t *wireTracer) run() {
	defer close(t.done)
	bw := bufio.NewWriterSize(t.w, 64*1024)
	ticker := time.NewTicker(traceFlushInterval)
	defer ticker.Stop()

	var writeErrs int
	var warned bool
	flush := func() {
		if err := bw.Flush(); err != nil {
			writeErrs++
			if writeErrs >= traceWriteErrWarnThreshold && !warned {
				warned = true
				t.logger.Warn("modem wire trace sink write failing; trace records are being discarded",
					"modem", t.prefix, "error", err)
			}
			// Drop whatever is buffered so a persistently failing sink
			// does not retry the same bytes forever and wedge the drain.
			bw.Reset(t.w)
			return
		}
		if writeErrs > 0 {
			writeErrs = 0
			warned = false
		}
	}

	for {
		select {
		case <-t.quit:
			t.drainAvailable(bw)
			flush()
			return
		case <-ticker.C:
			if t.drainAvailable(bw) {
				flush()
			}
		}
	}
}

// drainAvailable formats and writes every published-but-unread record,
// plus a single marker for any bytes dropped since the last pass. Returns
// true if it wrote anything (so the caller can skip the flush on an idle
// tick). Runs only on the drain goroutine.
func (t *wireTracer) drainAvailable(bw *bufio.Writer) bool {
	wrote := false
	if d := t.dropped.Swap(0); d > 0 {
		fmt.Fprintf(bw, "[%s] [%s] TRACE  ... wire trace dropped %d bytes (sink too slow) ...\n",
			debugTimestamp(), t.prefix, d)
		wrote = true
	}
	for {
		pos := t.dequeue
		slot := &t.ring[pos&t.mask]
		// The slot is ready once its producer published seq == pos+1.
		if slot.seq.Load() != pos+1 {
			break
		}
		label := "RX"
		if slot.dir == 'T' {
			label = "TX"
		}
		fmt.Fprintf(bw, "[%s] [%s] %s     %q",
			slot.ts.Format("15:04:05.000"), t.prefix, label, slot.buf[:slot.n])
		if slot.overflow > 0 {
			fmt.Fprintf(bw, " ...+%d truncated...", slot.overflow)
		}
		bw.WriteByte('\n')
		wrote = true
		// Free the slot for the producer one lap ahead.
		slot.seq.Store(pos + traceSlots)
		t.dequeue = pos + 1
	}
	return wrote
}

// stop signals the drain goroutine to flush remaining records and exit,
// then waits for it. Idempotent-safe only once; intended for test teardown
// and a clean shutdown. After stop, emit still enqueues (records
// accumulate or drop) but nothing drains them.
func (t *wireTracer) stop() {
	close(t.quit)
	<-t.done
}
