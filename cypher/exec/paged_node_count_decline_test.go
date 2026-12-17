package exec

// paged_node_count_decline_test.go — the declined path of PagedNodeCount (rmp
// #3573, open item of rmp #3564 DECISION 6035).
//
// The durable counter answers a snapshot exactly while its RAM delta log still
// holds every delta above that snapshot (D24). A counter whose log reaches
// count.CountDeltaLogMaxEntries is force-trimmed above even a registered
// snapshot, which then declines, and PagedNodeCount counts through a scan at the
// same snapshot: the serial node or label cursor scan, or the installed
// parallel walk for a whole-graph count. This test drives a real counter into
// that state — later commits until it declines for a held snapshot — and checks
// each fallback's count and its storage-access charge (one counter read plus
// the nodes scanned).
//
// Layer: short.

import (
	"context"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// declineIDWalker yields a fixed id list: the parallel walk's source.
type declineIDWalker struct{ ids []graph.NodeID }

func (w *declineIDWalker) WalkNodeIDs(fn func(graph.NodeID) bool) {
	for _, id := range w.ids {
		if !fn(id) {
			return
		}
	}
}

func TestPagedNodeCount_DeclinedCounterCountsByScan(t *testing.T) {
	ctx := context.Background()
	g := lpgtest.StringFloat64(t)
	const labelled, unlabelled = 5, 3
	for i := range labelled + unlabelled {
		key := fmt.Sprintf("base%d", i)
		if err := g.AddNode(key); err != nil {
			t.Fatalf("AddNode: %v", err)
		}
		if i < labelled {
			if err := g.SetNodeLabel(key, "L"); err != nil {
				t.Fatalf("SetNodeLabel: %v", err)
			}
		}
	}
	snap := g.BeginRead()
	t.Cleanup(func() { g.EndRead(snap) })
	ps, ok := g.ReadAt(snap).Paged().(PagedSource)
	if !ok {
		t.Fatal("the paged view does not implement PagedSource")
	}
	k := ps.PagedKernel()
	tok, found, err := ps.PagedTokens().Lookup(ctx, record.TokenLabel, "L")
	if err != nil || !found {
		t.Fatalf("label token: found=%v err=%v", found, err)
	}
	declined := func(label uint32) bool {
		_, exact, err := k.Counts(ps.PagedSnapshot(), nil).Nodes(ctx, label)
		if err != nil {
			t.Fatalf("Nodes: %v", err)
		}
		return !exact
	}

	// Later commits, each one delta on the all-nodes counter and one on L's,
	// until both decline for snap. The bound is twice the log's capacity: past
	// it the forced trim the decline depends on did not happen.
	commits := 0
	for ; !declined(count.AnyLabel) || !declined(tok); commits++ {
		if commits == 2*count.CountDeltaLogMaxEntries {
			t.Fatalf("the counters still answer snap exactly after %d commits", commits)
		}
		key := fmt.Sprintf("later%d", commits)
		if err := g.ApplyVersioned(func(tx lpg.WriteTx) error {
			w := g.Writer(tx)
			if err := w.AddNode(key); err != nil {
				return err
			}
			return w.SetNodeLabel(key, "L")
		}); err != nil {
			t.Fatalf("commit %d: %v", commits, err)
		}
	}
	t.Logf("the counters declined for snap after %d later commits", commits)

	var ids []graph.NodeID
	nc := k.NodeCursor()
	nc.Scan(ctx, ps.PagedSnapshot(), 0, 0)
	for nc.Next() {
		ids = append(ids, graph.NodeID(nc.ID()))
	}
	if err := nc.Err(); err != nil {
		t.Fatalf("scan: %v", err)
	}
	nc.Close()
	if len(ids) != labelled+unlabelled {
		t.Fatalf("snap sees %d nodes, want %d", len(ids), labelled+unlabelled)
	}

	parallel := NewPagedAllNodesCount(ps)
	parallel.SetParallelWalk(func() *ParallelCountScan {
		return NewParallelCountScan(&declineIDWalker{ids: ids}, 2, nil)
	})
	for _, tc := range []struct {
		name string
		op   *PagedNodeCount
		want int64
	}{
		{"label scan", NewPagedLabelCount(ps, "L"), labelled},
		{"node scan", NewPagedAllNodesCount(ps), labelled + unlabelled},
		{"parallel walk", parallel, labelled + unlabelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.op.Init(ctx); err != nil {
				t.Fatalf("Init: %v", err)
			}
			var row Row
			more, err := tc.op.Next(&row)
			if err != nil || !more || len(row) != 1 {
				t.Fatalf("Next = %v, %v, row %v", more, err, row)
			}
			if got := row[0]; got != expr.IntegerValue(tc.want) {
				t.Fatalf("count = %v, want %d", got, tc.want)
			}
			if got, want := tc.op.storageAccesses(), 1+tc.want; got != want {
				t.Fatalf("storage accesses = %d, want %d (one counter read plus the nodes scanned)", got, want)
			}
			if err := tc.op.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
		})
	}
}
