package paged_test

import (
	"context"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestCreateIndexUnderSmallBudget is the regression test of task 3486 FINDING
// 5585: a property index build on a store whose shared budget has less than
// the sorter's 32 MiB chunk free must still build — the external sort takes a
// smaller chunk — instead of waiting out its admission and failing with
// memtrack.ErrPoolExhausted. The budget passes validation and holds every
// fixed reservation; only its free remainder is below 32 MiB.
func TestCreateIndexUnderSmallBudget(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	pg, err := paged.OpenInMemory(ctx, intConfig(), &paged.Options{
		PageCacheBytes:     paged.MinPageCacheBytes,
		WALBufferBytes:     wal.MinBufferBytes,
		MemoryBudgetBytes:  paged.MinPageCacheBytes + 24<<20,
		Streams:            4,
		CheckpointInterval: 1000 * time.Hour,
		CheckpointWALBytes: 1 << 40,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeGraph(t, lpgOf(pg)) })
	if free := pg.SharedMemoryBudget().Pool().Limit() - pg.SharedMemoryBudget().Pool().Used(); free >= 32<<20 {
		t.Fatalf("free shared memory %d bytes: the test needs less than 32 MiB", free)
	}
	const nodes = 200
	err = pg.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		for k := range nodes {
			props := []paged.Property{{Key: "k", Value: lpg.Int64Value(int64(k))}}
			if _, _, err := tx.CreateKeyedNode(ctx, k, []string{"P"}, props); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = pg.CreateIndex(ctx, paged.IndexSpec{Name: "p_k", Token: "P", PropKey: "k", Entity: record.SchemaNodes, Kind: 2})
	if err != nil {
		t.Fatalf("CreateIndex after %v: %v", time.Since(start), err)
	}
	if used := pg.SharedMemoryBudget().QueryUsed(); used != 0 {
		t.Fatalf("query memory after the build = %d bytes, want 0", used)
	}
}
