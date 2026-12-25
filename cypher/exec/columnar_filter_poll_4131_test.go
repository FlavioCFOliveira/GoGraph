package exec

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestColumnarFilterPollsContext_4131: a predicate can take long for one row, such as one over a
// hundred thousand labels, so the filter looks at its context within a batch too.
func TestColumnarFilterPollsContext_4131(t *testing.T) {
	testfw.Begin(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rows := 0
	op := NewColumnarFilter(NewAllNodesScan(poolWalker(DefaultChunkCapacity)), poolKeepEvenBoxed, func(*Chunk, int) (keep, decided bool) {
		rows++
		cancel()
		return false, true
	})
	if err := op.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := op.FillChunk(op.NewOutputChunk(DefaultChunkCapacity), DefaultChunkCapacity); !errors.Is(err, context.Canceled) {
		t.Errorf("FillChunk: %v, want %v", err, context.Canceled)
	}
	if rows > filterPoll {
		t.Errorf("%d rows after the context ended, want at most %d", rows, filterPoll)
	}
	if err := op.Close(); err != nil {
		t.Fatal(err)
	}
}
