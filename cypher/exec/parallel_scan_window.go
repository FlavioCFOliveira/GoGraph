package exec

// parallel_scan_window.go — ParallelScanProject's streaming window (rmp #3228).
//
// A materialised read lets every worker buffer its whole output, joined by the
// first Next. A STREAMED read must not: its result is never held whole
// (rmp #1826), and neither is its input. With the window enabled:
//
//   - a FEEDER goroutine walks the node source and cuts its ids into morsels,
//     handing each one over as soon as it is full — or, for a source scanned
//     by id ranges (task 3451), hands out the range indexes in ascending
//     order, and each worker scans the range it takes with its own cursor;
//   - the workers scan, filter and project morsels in parallel, and post each
//     morsel's rows to a slot of its own;
//   - the consumer reads the slots in morsel order;
//   - a worker may take a morsel only while fewer than `window` morsels are
//     taken and not yet consumed, and the feeder may run at most `window`
//     morsels ahead of the workers.
//
// A worker that panics fills no slot; the leaf's [panicTrap] wakes the consumer.
//
// So, whatever the result's size: memory holds at most about 2×window morsels of
// ids and window+1 morsels of rows; rows come out in the source's walk order, the
// serial scan's order; a consumer that stops pulling stops the workers and then
// the feeder within one window; and Close — and so a streamed Result's release on
// exhaustion, close, revocation or cancellation — cancels the feeder and the
// workers and joins them, before the statement's snapshot is released.
//
// # The worker budget is decided before the walk
//
// A materialised leaf asks the [ParallelGovernor] for its budget after its walk,
// capped by the morsel count it then knows, and abandons the walk for the serial
// plan when peers registered during it push the budget to one (rmp #2125). A
// streamed leaf walks while it emits, so it cannot wait: it decides at Init,
// against the leaves in flight at that moment, capped by the morsel count the
// source's size hint implies. Everything else is the materialised leaf's
// contract: it registers before deciding and leaves on Close; a budget of one
// known before the walk runs the source's serial plan; and once decided, a
// leaf keeps its workers, exactly as a materialised leaf keeps them after its
// walk. A budget of one with no serial plan runs the window with one worker.
//
// # Why the tokens cannot deadlock
//
// A worker takes a token BEFORE it takes the next morsel, morsels are handed out
// in walk order, and the consumer returns tokens in that order as it consumes
// morsels. The morsels taken and not consumed are therefore always the next
// `window` the consumer wants, so the one it waits for always has a worker.

import (
	"context"
	"fmt"
	"runtime/pprof"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/readfail"
)

// windowState is the streaming window of a [ParallelScanProject].
type windowState struct {
	// enabled is set by WithStreamWindow; active once Init started the window.
	enabled, active bool
	// ranges, when the source is scanned by id ranges (task 3451), makes the
	// feeder send range indexes in ascending order instead of walking the
	// source; each worker scans the range it takes with its own cursor.
	ranges *nodeRangeMorsels
	// feed carries the walk's morsels, in order, from the feeder to the workers.
	feed chan feedMorsel
	// fed is closed by the feeder when the walk ended; total is then the number
	// of morsels it produced.
	fed   chan struct{}
	total int
	// slots[k % window] receives morsel k's rows.
	slots []chan windowMorsel
	// tokens bounds the morsels taken and not yet consumed.
	tokens chan struct{}
	// Consumer state: ci is the next morsel to read; cur, bi and pos walk its
	// rows; walked is set once fed was observed closed; done once the stream
	// ended.
	ci     int
	cur    []rowBatch
	bi     int
	pos    int
	walked bool
	done   bool
}

// feedMorsel is one morsel of the walk, with its position in it. On a ranged
// source ids is nil and k is also the range index.
type feedMorsel struct {
	k   int
	ids []graph.NodeID
}

// windowMorsel is one morsel's output.
type windowMorsel struct {
	batches []rowBatch
	err     error
}

// reset clears the per-run state, keeping enabled.
func (w *windowState) reset() {
	*w = windowState{enabled: w.enabled}
}

// WithStreamWindow makes the operator stream: its node source is walked one
// morsel at a time and its rows reach the consumer through a bounded, in-order
// window of morsels, so neither its input nor its output is ever held whole
// (rmp #3228). The engine sets it for a streamed read. It returns op.
func (op *ParallelScanProject) WithStreamWindow() *ParallelScanProject {
	op.win.enabled = true
	return op
}

// startWindowed decides the worker budget and starts the feeder and the
// workers; see the file comment. rm, when non-nil, is the source's id ranges:
// the budget is capped by their count and the feeder hands them out in order.
func (op *ParallelScanProject) startWindowed(ctx context.Context, rm *nodeRangeMorsels) error {
	estimate := 0
	if rm != nil {
		estimate = rm.count()
	} else if h, ok := op.g.(interface{ LiveOrderHint() int }); ok {
		if n := h.LiveOrderHint(); n > 0 {
			estimate = (n + op.morselSize - 1) / op.morselSize
		}
	}
	nWorkers := op.gov.budget(estimate)
	metrics.IncCounter(metricParallelScanProjectEngage, 1)
	if nWorkers == 1 {
		metrics.IncCounter(metricParallelScanProjectSerial, 1)
		if done, err := op.runSerialPlan(ctx, false); done {
			return err
		}
	}
	w := &op.win
	w.active = true
	w.ranges = rm
	window := 2 * nWorkers
	w.feed = make(chan feedMorsel, window)
	w.fed = make(chan struct{})
	w.slots = make([]chan windowMorsel, window)
	for i := range w.slots {
		w.slots[i] = make(chan windowMorsel, 1)
	}
	w.tokens = make(chan struct{}, window)
	wCtx, cancel := readfail.WithCancel(ctx)
	op.cancel = cancel
	trap := newPanicTrap(cancel)
	op.trap = trap
	op.wg.Add(nWorkers + 1)
	go func() {
		defer op.wg.Done()
		trap.run(wCtx, pprof.Labels("component", "cypher-parallel-scan-project", "worker", "feeder"), func(ctx context.Context) {
			op.feedMorsels(ctx)
		})
	}()
	for i := range nWorkers {
		go func() {
			defer op.wg.Done()
			trap.run(wCtx, pprof.Labels("component", "cypher-parallel-scan-project", "worker", fmt.Sprintf("%d", i), "mode", "window"), func(ctx context.Context) {
				op.runWindowWorker(ctx)
			})
		}()
	}
	return nil
}

// feedMorsels walks the node source and sends its ids, cut into morsels, to the
// workers. It stops early when ctx ends. On return it records how many morsels
// it sent and closes both the feed and fed. When the walk panics it closes
// neither, so that the morsels sent are not taken for all there are: the
// [panicTrap] wakes the workers and the consumer.
func (op *ParallelScanProject) feedMorsels(ctx context.Context) {
	w := &op.win
	w.total = op.sendMorsels(ctx)
	close(w.feed)
	close(w.fed)
}

// sendMorsels is the walk of [ParallelScanProject.feedMorsels]. It returns how
// many morsels it sent.
func (op *ParallelScanProject) sendMorsels(ctx context.Context) (k int) {
	w := &op.win
	send := func(ids []graph.NodeID) bool {
		select {
		case w.feed <- feedMorsel{k: k, ids: ids}:
			k++
			return true
		case <-ctx.Done():
			return false
		}
	}
	if rm := w.ranges; rm != nil {
		// The ranges are known: send their indexes in ascending (= walk) order.
		for i := uint64(0); i < rm.n; i++ {
			if !send(nil) {
				return k
			}
		}
		return k
	}
	morsel := make([]graph.NodeID, 0, op.morselSize)
	stopped := false
	op.g.WalkNodeIDs(func(id graph.NodeID) bool {
		morsel = append(morsel, id)
		if len(morsel) < op.morselSize {
			return true
		}
		if !send(morsel) {
			stopped = true
			return false
		}
		// A fresh slice: the one just sent belongs to the worker that takes it.
		morsel = make([]graph.NodeID, 0, op.morselSize)
		return true
	})
	if !stopped && len(morsel) > 0 {
		send(morsel)
	}
	return k
}

// runWindowWorker takes a token, then the next morsel of the feed, runs it, and
// posts its rows to the morsel's slot, until the feed ends, the context ends or
// a morsel fails.
func (op *ParallelScanProject) runWindowWorker(ctx context.Context) {
	w := &op.win
	// No result budget: the fleet-wide budget stops each worker at a point of
	// its own, and with the morsels consumed in order that would end the stream
	// on a prefix SHORTER than the budget, a silent truncation. A streamed read's
	// Result enforces the caps row by row, and the window bounds memory.
	var tally budgetTally
	var (
		sub  Operator
		rb   morselRebinder
		slab []expr.Value
		ids  []graph.NodeID // this worker's range buffer, on a ranged source
	)
	defer func() {
		if sub != nil {
			_ = sub.Close()
		}
	}()
	for {
		select {
		case w.tokens <- struct{}{}:
		case <-ctx.Done():
			return
		}
		var fm feedMorsel
		var ok bool
		select {
		case fm, ok = <-w.feed:
		case <-ctx.Done():
			return
		}
		if !ok {
			<-w.tokens // a token for no morsel: give it back
			return
		}
		slot := w.slots[fm.k%len(w.slots)]
		if w.ranges != nil {
			// Scan the range into this worker's buffer. The previous morsel's
			// rows are already copied into their own slab, and the sub-plan is
			// rebound before its next Init, so the buffer is free to refill.
			if ids == nil {
				ids = make([]graph.NodeID, 0, w.ranges.span)
			}
			var err error
			if ids, err = w.ranges.fill(ctx, uint64(fm.k), ids); err != nil {
				slot <- windowMorsel{err: err}
				return
			}
			if len(ids) == 0 {
				slot <- windowMorsel{} // an empty range: no rows, consumed in order
				continue
			}
			fm.ids = ids
		}
		var err error
		if sub, rb, err = op.subFor(sub, rb, fm.ids); err != nil {
			slot <- windowMorsel{err: err}
			return
		}
		// Each morsel starts a fresh slab: its rows must stay intact while the
		// consumer emits them and this worker fills the next morsel.
		slab = nil
		out, err := op.runMorsel(ctx, sub, fm.ids, &tally, nil, &slab)
		slot <- windowMorsel{batches: out, err: err}
		if err != nil {
			return
		}
	}
}

// nextWindowed emits the next row in walk order.
func (op *ParallelScanProject) nextWindowed(out *Row) (bool, error) {
	w := &op.win
	for {
		for w.bi < len(w.cur) && w.pos >= w.cur[w.bi].n {
			w.bi++
			w.pos = 0
		}
		if w.bi < len(w.cur) {
			*out = w.cur[w.bi].row(w.pos)
			w.pos++
			return true, nil
		}
		if w.done || (w.walked && w.ci >= w.total) {
			w.done = true
			return false, op.ctx.Err() // which has cut the walk short, if it ended
		}
		slot := w.slots[w.ci%len(w.slots)]
		var m windowMorsel
		if w.walked {
			select {
			case m = <-slot:
			case <-op.trap.died:
				op.trap.rethrow()
			case <-op.ctx.Done():
				w.done = true
				return false, op.ctx.Err()
			}
		} else {
			select {
			case m = <-slot:
			case <-w.fed:
				// The walk ended; total is now final. Re-check before waiting.
				w.walked = true
				continue
			case <-op.trap.died:
				op.trap.rethrow()
			case <-op.ctx.Done():
				w.done = true
				return false, op.ctx.Err()
			}
		}
		w.ci++
		<-w.tokens // the morsel is consumed: a worker may take another
		if m.err != nil {
			w.done = true
			op.trap.rethrow() // the error may be the effect of the stop
			return false, m.err
		}
		w.cur, w.bi, w.pos = m.batches, 0, 0
	}
}
