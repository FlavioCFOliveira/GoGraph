package exec

// expand_into_seek_count_test.go — the expand-into seek counters are kept per
// operator and added to the process-wide ones on Close (rmp #3345).
//
// Layer: short.
//
// Not parallel: the two process-wide counters are asserted by exact delta, and
// a top-level test that does not call t.Parallel runs while no parallel test of
// the package does.

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// drainSeekExpand runs every row of input through a DirBoth expand-into hop over
// the seek fixture and returns the operator, still open.
func drainSeekExpand(t *testing.T, seek bool, input []Row) *Expand {
	t.Helper()
	op := newSeekExpand(DirBoth, seek)
	op.input = &sliceInput{rows: input}
	if err := op.Init(context.Background()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	var r Row
	for {
		ok, err := op.Next(&r)
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if !ok {
			return op
		}
	}
}

func seekCounts() (fwd, rev uint64) { return ExpandIntoSeekCount(), ExpandIntoSeekReverseCount() }

func TestExpandIntoSeekCount_CountedPerOperatorFlushedOnClose(t *testing.T) {
	rows := []Row{
		{expr.IntegerValue(0), expr.IntegerValue(1)},
		{expr.IntegerValue(0), expr.IntegerValue(2)},
		{expr.IntegerValue(1), expr.IntegerValue(2)},
	}
	for _, tc := range []struct {
		name string
		seek bool
		want uint64
	}{{"seek", true, uint64(len(rows))}, {"no_seek", false, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			f0, r0 := seekCounts()
			op := drainSeekExpand(t, tc.seek, rows)
			// No shared write while the operator runs: every seek is held by it.
			if f, r := seekCounts(); f != f0 || r != r0 {
				t.Fatalf("process-wide counters moved before Close: fwd +%d, rev +%d", f-f0, r-r0)
			}
			if uint64(op.intoSeeks) != tc.want || uint64(op.intoSeeksRev) != tc.want {
				t.Fatalf("operator counted fwd %d, rev %d, want %d each", op.intoSeeks, op.intoSeeksRev, tc.want)
			}
			if err := op.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if f, r := seekCounts(); f-f0 != tc.want || r-r0 != tc.want {
				t.Fatalf("after Close: fwd +%d, rev +%d, want +%d each", f-f0, r-r0, tc.want)
			}
			// A second Close adds nothing: the operator's counts were reset.
			if err := op.Close(); err != nil {
				t.Fatalf("second Close: %v", err)
			}
			if f, r := seekCounts(); f-f0 != tc.want || r-r0 != tc.want {
				t.Fatalf("after second Close: fwd +%d, rev +%d, want +%d each", f-f0, r-r0, tc.want)
			}
		})
	}
}

func TestExpandIntoSeekCount_WrapCarriesToTheSharedCounter(t *testing.T) {
	f0, r0 := seekCounts()
	op := newSeekExpand(DirBoth, true)
	// 0xFFFF seeks already counted: the next one wraps the uint16 and must carry
	// all 1<<16 of them at once.
	op.intoSeeks, op.intoSeeksRev = 0xFFFF, 0xFFFF
	op.input = &sliceInput{rows: []Row{{expr.IntegerValue(0), expr.IntegerValue(1)}}}
	if err := op.Init(context.Background()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	var r Row
	for {
		ok, err := op.Next(&r)
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if !ok {
			break
		}
	}
	if f, r := seekCounts(); f-f0 != 1<<16 || r-r0 != 1<<16 {
		t.Fatalf("after the wrap: fwd +%d, rev +%d, want +%d each", f-f0, r-r0, 1<<16)
	}
	if op.intoSeeks != 0 || op.intoSeeksRev != 0 {
		t.Fatalf("operator counts after the wrap: fwd %d, rev %d, want 0", op.intoSeeks, op.intoSeeksRev)
	}
	if err := op.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if f, r := seekCounts(); f-f0 != 1<<16 || r-r0 != 1<<16 {
		t.Fatalf("after Close: fwd +%d, rev +%d, want +%d each", f-f0, r-r0, 1<<16)
	}
}
