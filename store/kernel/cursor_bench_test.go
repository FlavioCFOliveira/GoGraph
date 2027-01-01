package kernel_test

import (
	"context"
	"runtime"
	"strconv"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// cursorBenchNodes is the node count of the cursor benchmarks: one ring of
// relationships of two types plus a hub, all pages resident.
const cursorBenchNodes = 256

// openCursorBench loads the benchmark graph and returns it with a read
// snapshot's transaction; both are released with b.
func openCursorBench(b *testing.B) (*pGraph, *pTx, []uint64) {
	b.Helper()
	g := openGraph(b)
	ctx := b.Context()
	ids := make([]uint64, cursorBenchNodes)
	err := g.Update(ctx, func(tx *pTx) error {
		for i := range ids {
			tx.NextStatement()
			id, err := tx.CreateNode(ctx, []string{"A"}, []paged.Property{{Key: "p", Value: value.Int64Value(int64(i))}})
			if err != nil {
				return err
			}
			ids[i] = id
		}
		for i := range ids {
			for k, typ := range []string{"T", "U"} {
				tx.NextStatement()
				if _, err := tx.CreateRel(ctx, ids[i], ids[(i+1+k)%len(ids)], typ, int64(i), nil); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		b.Fatal(err)
	}
	r, err := g.Begin(ctx)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = r.Rollback(context.Background()) }) // read-only
	return g, r, ids
}

// BenchmarkNodeCursorScan measures a full NodeCursor scan with an ID and a
// LabelCount read per node: the per-call cost of Next and two accessors,
// which the gograph_invariants state machine must leave unchanged in a
// default build (rmp #3654).
func BenchmarkNodeCursorScan(b *testing.B) {
	g, r, _ := openCursorBench(b)
	ctx := b.Context()
	s := r.Snapshot()
	nc := g.Kernel().NodeCursor()
	defer nc.Close()
	b.ReportAllocs()
	var sum uint64
	for b.Loop() {
		nc.Scan(ctx, s, 0, 0)
		for nc.Next() {
			sum += nc.ID() + uint64(nc.LabelCount())
		}
		if err := nc.Err(); err != nil {
			b.Fatal(err)
		}
	}
	runtime.KeepAlive(sum)
}

// BenchmarkNodeCursorSingle measures NodeCursor.Single plus HasLabel per id.
func BenchmarkNodeCursorSingle(b *testing.B) {
	g, r, ids := openCursorBench(b)
	ctx := b.Context()
	s := r.Snapshot()
	k := g.Kernel()
	label, ok, err := g.Tokens().Lookup(ctx, record.TokenLabel, "A")
	if err != nil || !ok {
		b.Fatalf("label A: %t, %v", ok, err)
	}
	nc := k.NodeCursor()
	defer nc.Close()
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		id := ids[i%len(ids)]
		i += 7
		if found, err := nc.Single(ctx, s, id); err != nil || !found {
			b.Fatalf("Single(%d) = %t, %v", id, found, err)
		}
		if has, err := nc.HasLabel(label); err != nil || !has {
			b.Fatalf("HasLabel = %t, %v", has, err)
		}
	}
}

// BenchmarkRelTraversal measures ExpandAll of every node in each direction,
// reading RelID, Type, Other and Dir per relationship.
func BenchmarkRelTraversal(b *testing.B) {
	g, r, ids := openCursorBench(b)
	ctx := b.Context()
	s := r.Snapshot()
	tc := g.Kernel().RelTraversalCursor()
	defer tc.Close()
	for _, dir := range []record.Direction{record.Outgoing, record.Incoming, record.Both} {
		b.Run("dir="+strconv.Itoa(int(dir)), func(b *testing.B) {
			b.ReportAllocs()
			var sum uint64
			for b.Loop() {
				for _, id := range ids {
					tc.Init(ctx, s, id, dir, nil)
					for tc.Next() {
						sum += tc.RelID() + uint64(tc.Type()) + tc.Other() + uint64(tc.Dir())
					}
				}
				if err := tc.Err(); err != nil {
					b.Fatal(err)
				}
			}
			runtime.KeepAlive(sum)
		})
	}
}
