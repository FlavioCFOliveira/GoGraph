package cypher_test

// engines_b2_wal_close_3095_test.go — regression gate for rmp #3095.
//
// The WAL-backed engine of the enginesB2 harness opened a wal.Writer and never
// closed it unless the test called recover. wal.Open starts a background
// segment preparer that creates the next segment file in dir/wal.d; only
// wal.Writer.Close waits for it. Under CPU load the preparer of a finished
// test was still inside createSegment when t.TempDir's RemoveAll emptied
// wal.d, so RemoveAll failed with "wal.d: directory not empty".
//
// The gate is deterministic: once a subtest that built the durable engine has
// returned (its cleanups have run), its store must already be closed, so a
// further write to its graph is refused with lpg.ErrClosed.
//
// Layer: short. goleak-clean (the writer is closed by the harness cleanup).

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

func TestEnginesB2WALClosedWhenTestEnds_3095(t *testing.T) {
	t.Parallel()
	var o *store.Opened[string, float64]
	t.Run("wal", func(t *testing.T) {
		e := enginesB2()["wal"](t)
		if e.opened == nil {
			t.Fatal("durable engine exposes no store")
		}
		o = e.opened
		if _, err := e.eng.RunAny(context.Background(), "CREATE (:N {v: 1})", nil); err != nil {
			t.Fatalf("CREATE: %v", err)
		}
	})
	if o == nil {
		t.Fatal("subtest did not build the durable engine")
	}
	if err := o.Graph().AddNode("late"); !errors.Is(err, lpg.ErrClosed) {
		t.Fatalf("store still open after its test ended: AddNode = %v, want %v", err, lpg.ErrClosed)
	}
}
