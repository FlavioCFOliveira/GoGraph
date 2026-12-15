package paged_test

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// TestSynthKeyBlocks_ConcurrentWritersDisjoint proves D599 (sprint 382, task
// 3484): concurrent writer transactions mint synthetic-key values from
// disjoint blocks — each writer's values are one consecutive run inside its
// own block of record.SynthKeyBlock values, no two writers' runs overlap, and
// no value is handed out twice.
func TestSynthKeyBlocks_ConcurrentWritersDisjoint(t *testing.T) {
	const (
		writers = 8
		draws   = 200
	)
	ctx := context.Background()
	cfg := paged.Config[int, float64]{Codec: txn.NewIntCodec(), Weightless: true}
	g, err := paged.OpenInMemory(ctx, cfg, &paged.Options{PageCacheBytes: 8 << 20, Streams: writers})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := g.Close(ctx); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	seq := g.LPG().KeySequence()
	txs := make([]*paged.Tx[int, float64], writers)
	for i := range txs {
		if txs[i], err = g.Begin(ctx); err != nil {
			t.Fatal(err)
		}
	}
	got := make([][]uint64, writers)
	errs := make([]error, writers)
	var wg sync.WaitGroup
	for i := range writers {
		wg.Go(func() {
			for range draws {
				v, err := txs[i].NextSynthKeyValue(ctx, seq)
				if err != nil {
					errs[i] = err
					return
				}
				got[i] = append(got[i], v)
			}
		})
	}
	wg.Wait()
	for _, tx := range txs {
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
	type span struct{ lo, hi uint64 }
	spans := make([]span, 0, writers)
	for i, vs := range got {
		if errs[i] != nil {
			t.Fatalf("writer %d: %v", i, errs[i])
		}
		for j := 1; j < len(vs); j++ {
			if vs[j] != vs[j-1]+1 {
				t.Fatalf("writer %d: values %d then %d are not one run of its block", i, vs[j-1], vs[j])
			}
		}
		if vs[len(vs)-1]-vs[0] >= record.SynthKeyBlock {
			t.Fatalf("writer %d: run %d..%d exceeds one block", i, vs[0], vs[len(vs)-1])
		}
		spans = append(spans, span{vs[0], vs[len(vs)-1]})
	}
	slices.SortFunc(spans, func(a, b span) int {
		switch {
		case a.lo < b.lo:
			return -1
		case a.lo > b.lo:
			return 1
		}
		return 0
	})
	for i := 1; i < len(spans); i++ {
		if spans[i].lo <= spans[i-1].hi {
			t.Fatalf("writers' runs overlap: %v and %v", spans[i-1], spans[i])
		}
		if spans[i].lo-spans[i-1].lo < record.SynthKeyBlock {
			t.Fatalf("writers' runs %v and %v share a block of %d values", spans[i-1], spans[i], record.SynthKeyBlock)
		}
	}
}
