package paged_test

// inmemory_checkpoint_4239_test.go — a checkpoint of a graph in memory writes no page, and still bounds the memory of the
// count deltas (rmp #4239). Layer: short.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// open4239 opens a graph in memory whose checkpoints come after walBytes of log positions.
func open4239(t *testing.T, cache, walBytes int64) *paged.Graph[int, int64] {
	t.Helper()
	g, err := paged.OpenInMemory(t.Context(), intConfig(), &paged.Options{
		PageCacheBytes: cache, CheckpointInterval: 1000 * time.Hour, CheckpointWALBytes: walBytes,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := g.Close(context.WithoutCancel(t.Context())); err != nil {
			t.Error(err)
		}
	})
	return g
}

// TestInMemoryCheckpointWritesNoPage_4239: a million small writes in a graph that fits its page cache, with checkpoints
// all the while: none of them writes a page, and the values are right.
func TestInMemoryCheckpointWritesNoPage_4239(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	const nodes, each = 500, 2000
	writes, walBytes := 1_000_000, int64(32<<20)
	if raceEnabled { // about twenty times as slow
		writes, walBytes = writes/5, walBytes/5
	}
	g := open4239(t, 64<<20, walBytes)
	c := g.Components()
	ids := make([]uint64, nodes)
	if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) (err error) {
		for i := range ids {
			if ids[i], err = tx.CreateNode(ctx, []string{"L"}, nil); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for from := 0; from < writes; from += each {
		if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
			for i := from; i < from+each; i++ {
				if err := tx.SetNodeProperty(ctx, ids[i%nodes], "p", lpg.Int64Value(int64(i))); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Checkpoint.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	st := c.Checkpoint.Stats()
	if st.Checkpoints < 5 || st.Failures != 0 {
		t.Errorf("%d checkpoints, %d failed (%s): the test needs some", st.Checkpoints, st.Failures, st.LastError)
	}
	if st.PagesFlushed != 0 || st.BytesFlushed != 0 {
		t.Errorf("checkpoints wrote %d pages", st.PagesFlushed)
	}
	t.Logf("%d checkpoints; %d pages written by the evictor", st.Checkpoints, c.Pager.Stats().PagesWritten)
	snap := g.BeginRead()
	defer g.EndRead(snap)
	v := g.PagedView(snap).(*paged.ReadView[int, int64])
	for i, id := range ids {
		p, _, err := v.NodePropertyOf(ctx, graph.NodeID(id), "p")
		if n, _ := p.Int64(); err != nil || n != int64(writes-nodes+i) {
			t.Fatalf("node %d has %d, %v, want %d", i, n, err, writes-nodes+i)
		}
	}
}

// TestInMemoryCountMemoryIsBounded_4239: commits that change the same counters, and commits that each bring counters of their own,
// leave no more memory in the count store after a checkpoint than the first of them did. The counters are right.
func TestInMemoryCountMemoryIsBounded_4239(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open4239(t, 32<<20, 1<<40) // the test makes the checkpoints
	c := g.Components()
	round := func(from, n int) int64 {
		t.Helper()
		for i := from; i < from+n; i++ {
			if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
				a, err := tx.CreateNode(ctx, []string{"A"}, nil)
				if err != nil {
					return err
				}
				b, err := tx.CreateNode(ctx, []string{"B"}, nil)
				if err != nil {
					return err
				}
				for range 80 { // a dense node has a counter of its own
					if _, err := tx.CreateRel(ctx, a, b, "T", 1, nil); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		if err := c.Checkpoint.RunOnce(ctx); err != nil {
			t.Fatal(err)
		}
		return c.Counts.Stats().Bytes
	}
	first := round(0, 20)
	folds := c.Counts.Stats().Folds
	const more = 200
	last := round(20, more)
	if st := c.Counts.Stats(); st.Folds <= folds {
		t.Errorf("%d folds after %d: the checkpoint folds nothing", st.Folds, folds)
	}
	if last > 2*first+(16<<10) {
		t.Errorf("the count store holds %d bytes after %d commits, %d after 20", last, 20+more, first)
	}
	nodes, err := g.Order(ctx)
	if err != nil || nodes != 2*(20+more) {
		t.Errorf("%d nodes, %v, want %d", nodes, err, 2*(20+more))
	}
	if rels, err := g.Size(ctx); err != nil || rels != 80*(20+more) {
		t.Errorf("%d relationships, %v, want %d", rels, err, 80*(20+more))
	}
	if n := c.Checkpoint.Stats().PagesFlushed; n != 0 {
		t.Errorf("checkpoints wrote %d pages", n)
	}
}

// TestInMemoryBeyondCacheWithCheckpoints_4239: a graph several times as large as its page cache, with a checkpoint after every
// round. The evictor alone writes pages, and finds frames for every write and read; the values are right.
func TestInMemoryBeyondCacheWithCheckpoints_4239(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open4239(t, paged.MinPageCacheBytes, 1<<40)
	c := g.Components()
	size := 3000
	nodes := int(4*paged.MinPageCacheBytes) / size
	ids := make([]uint64, nodes)
	text := func(i, round int) string { return strings.Repeat(string(rune('a'+(i+round)%26)), size) }
	const rounds = 3
	for round := range rounds {
		for from := 0; from < nodes; from += 20 {
			if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) (err error) {
				for i := from; i < min(from+20, nodes); i++ {
					if round == 0 {
						if ids[i], err = tx.CreateNode(ctx, nil, nil); err != nil {
							return err
						}
					}
					if err := tx.SetNodeProperty(ctx, ids[i], "p", lpg.StringValue(text(i, round))); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		if err := c.Checkpoint.RunOnce(ctx); err != nil {
			t.Fatal(err)
		}
	}
	snap := g.BeginRead()
	defer g.EndRead(snap)
	v := g.PagedView(snap).(*paged.ReadView[int, int64])
	for i, id := range ids {
		p, _, err := v.NodePropertyOf(ctx, graph.NodeID(id), "p")
		if s, _ := p.String(); err != nil || s != text(i, rounds-1) {
			t.Fatalf("node %d has %.4q (%d bytes), %v, want %.4q", i, s, len(s), err, text(i, rounds-1))
		}
	}
	if n := c.Checkpoint.Stats().PagesFlushed; n != 0 {
		t.Errorf("checkpoints wrote %d pages", n)
	}
	if st := c.Pager.Stats(); st.PagesWritten == 0 || st.PagesRead == 0 {
		t.Errorf("%d pages written and %d read: the cache was never short", st.PagesWritten, st.PagesRead)
	}
}
