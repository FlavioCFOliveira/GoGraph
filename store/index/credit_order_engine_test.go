package index_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestTokenIndex_1024WritersStripeBeforeCredits is the regression test of the
// writer hang at 1024 concurrent writers (sprint 382 task 3484, FINDINGs 5344
// and 5362). An index write took its WAL credits before the entity's stripe:
// with the pre-acquirable share of the WAL buffer held by writers waiting for
// a stripe, the stripe's holder — splitting a leaf, which asks for the SMO's
// credits — waited for credits nobody would return.
//
// 1024 writers each create one node carrying the same 32 labels. Nodes created
// together share id>>6, so each group of 64 writers queues on one stripe, and
// every first (label, id>>6) entry is a token-index insert that splits leaves
// under that stripe. The 4 MiB WAL buffer (the minimum) caps pre-acquired
// credits at 2 MiB, about 84 index records: far fewer than the writers
// queued. On the old order the writers hang until the deadline; with the
// stripe taken first every write completes.
func TestTokenIndex_1024WritersStripeBeforeCredits(t *testing.T) {
	const (
		writers = 1024
		labels  = 32
	)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cfg := paged.Config[int, float64]{Codec: txn.NewIntCodec(), Weightless: true}
	g, err := paged.OpenInMemory(ctx, cfg, &paged.Options{
		PageCacheBytes: 32 << 20,
		WALBufferBytes: wal.MinBufferBytes,
		Streams:        writers,
	})
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	defer func() {
		if err := g.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	names := make([]string, labels)
	for i := range names {
		names[i] = fmt.Sprintf("L%02d", i)
	}
	// The label tokens exist before the writers start: they contend only on
	// the token index.
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
		_, err := tx.CreateNode(ctx, names, nil)
		return err
	})
	start := make(chan struct{})
	errs := make([]error, writers)
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			<-start
			errs[w] = g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
				_, err := tx.CreateNode(ctx, names, nil)
				return err
			})
		})
	}
	close(start)
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatalf("writers did not complete (a deadline error is the stripe/credit hang): %v", err)
	}
	v := view(ctx, t, g)
	defer v.Close()
	if n, err := v.Order(ctx); err != nil || n != writers+1 {
		t.Fatalf("Order = %d, %v; want %d", n, err, writers+1)
	}
}
