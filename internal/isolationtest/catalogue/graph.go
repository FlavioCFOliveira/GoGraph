package catalogue

// graph.go — the graph every permutation runs on, and the dangling-edge count
// the RI and GG rows probe. Recovered from main.go and ladder_rows.go of
// example 37 (removed in commit 678ffd0e) and re-targeted at the current lpg
// constructor (lpg.NewWithBackend over paged.OpenInMemory).

import (
	"context"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/commithold"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// pageCacheBytes is the page-cache arena of each permutation's graph: 16 MiB
// holds every scenario's working set resident.
const pageCacheBytes = 16 << 20

// newGraphWith returns a fresh in-memory paged graph (a private temporary
// directory under TMPDIR, no fsync, deleted at Close) with the commit-path test
// hooks of the commit hold (internal/commithold, D591); nil hooks for none.
func newGraphWith(hooks *commithold.Hooks) (*lpg.Graph[string, float64], error) {
	ctx := context.Background()
	pg, err := paged.OpenInMemory(ctx, paged.Config[string, float64]{
		Codec:       txn.NewStringCodec(),
		WeightCodec: txn.NewFloat64WeightCodec(),
	}, &paged.Options{PageCacheBytes: pageCacheBytes, CommitHooks: hooks})
	if err != nil {
		return nil, fmt.Errorf("open paged graph: %w", err)
	}
	g, err := lpg.NewWithBackend[string, float64](pg)
	if err != nil {
		return nil, errors.Join(err, pg.Close(ctx))
	}
	return g, nil
}

// reclaim is the body of the H1 drain step. The paged engine rolls a
// transaction back synchronously through its undo records, so no aborted
// version remains for a drain to settle: it does nothing. It is kept as a
// method so the drain steps, and the interleavings the goldens pin around
// them, stay as the catalogue declared them.
func (w *world) reclaim() {}

// countDangling counts, at a fresh snapshot, the live relationships and the
// relationships that touch a node not alive at that snapshot.
func countDangling(g *lpg.Graph[string, float64]) (arcs, dead int, err error) {
	pg, ok := g.Backend().(*paged.Graph[string, float64])
	if !ok {
		return 0, 0, errors.New("dangling-edge count: the graph has no paged backend")
	}
	ctx := context.Background()
	snap := g.BeginRead()
	defer g.EndRead(snap)
	s := mvcc.Snapshot{StartTS: snap.StartTS()}
	rc := pg.Kernel().RelCursor()
	defer rc.Close()
	nc := pg.Kernel().NodeCursor()
	defer nc.Close()
	rc.Scan(ctx, s, 0, 0)
	for rc.Next() {
		src, dst := rc.Source(), rc.Target()
		srcLive, err := nc.Single(ctx, s, src)
		if err != nil {
			return 0, 0, fmt.Errorf("dangling-edge count: node %d: %w", src, err)
		}
		dstLive, err := nc.Single(ctx, s, dst)
		if err != nil {
			return 0, 0, fmt.Errorf("dangling-edge count: node %d: %w", dst, err)
		}
		if srcLive && dstLive {
			arcs++
		} else {
			dead++
		}
	}
	if err := rc.Err(); err != nil {
		return 0, 0, fmt.Errorf("dangling-edge count: relationship scan: %w", err)
	}
	return arcs, dead, nil
}
