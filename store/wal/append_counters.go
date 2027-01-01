package wal

import (
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// Counters of a paged writer's append path (sprint 382 D658). That path runs
// under the callers' page latches — [Writer.AppendRecordFPIWith] is called
// with every changed page exclusively latched, and a credit wait or a direct
// frame writes and rolls the log over on the caller's goroutine — so it calls
// no metrics backend: a backend that panics or blocks there would leave the
// latches held. The events are counted in atomics and reported by
// [Writer.PublishAppendCounters], which the store's metrics publisher runs on
// its own goroutine; a series therefore lags its events by up to one
// publication interval.
const (
	ctrReassembled = iota
	ctrDirectFrames
	ctrEncodeErrors
	ctrRollover
	ctrSyncPrepared
	ctrSegmentCreated
	numAppendCounters
)

// appendCounterNames are the metric names of the append-path counters, in
// ctr order.
var appendCounterNames = [numAppendCounters]string{
	"store.wal.AppendRecordFPI.reassembled",
	"store.wal.paged.directFrames",
	"store.wal.Encode.errors",
	"store.wal.segment.rollover",
	"store.wal.segment.syncPrepared",
	"store.wal.segment.created",
}

// appendCounters holds the append-path counts of one writer and what was
// published of them.
type appendCounters struct {
	n [numAppendCounters]atomic.Uint64

	pubMu sync.Mutex
	last  [numAppendCounters]uint64 // guarded by pubMu
}

// count records one event of counter i. On a paged writer it is an atomic
// increment, reported later by [Writer.PublishAppendCounters]; a writer of an
// older frame version, whose appends run under no page latch, reports it to
// the metrics backend at once, as before.
func (w *Writer) count(i int) {
	if w.pl != nil {
		w.appendCtr.n[i].Add(1)
		return
	}
	metrics.IncCounter(appendCounterNames[i], 1)
}

// PublishAppendCounters reports to the metrics backend the append-path
// counts accumulated since its previous call: store.wal.AppendRecordFPI.reassembled,
// store.wal.paged.directFrames, store.wal.Encode.errors,
// store.wal.segment.rollover, store.wal.segment.syncPrepared and
// store.wal.segment.created. The store's metrics publisher calls it on every
// tick and once at Close. Calls are serialised; one publisher per writer is
// expected, since two would split the deltas between them. It holds no lock
// the append path takes. Safe for concurrent use.
func (w *Writer) PublishAppendCounters() {
	c := &w.appendCtr
	c.pubMu.Lock()
	defer c.pubMu.Unlock()
	for i := range c.n {
		if cur := c.n[i].Load(); cur > c.last[i] {
			metrics.IncCounter(appendCounterNames[i], cur-c.last[i])
			c.last[i] = cur
		}
	}
}
