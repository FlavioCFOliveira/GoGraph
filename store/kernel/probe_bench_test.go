package kernel_test

import (
	"context"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// BenchmarkNodeProbeHot measures the in-memory CPU of the node probes of the
// Cypher row pipeline on resident pages (task 3604): 64 committed nodes
// labelled A and B, bodies in dynamic runs, read at one snapshot with a prime
// stride. op=Exists and op=ExistsWithLabel reuse one cursor; op=SeamExists is
// the call cypher's per-row existence probe makes (pagedNodeExists since task
// 3610, pagedRead.nodeExists before it: acquire a cursor,
// Exists, Close before task 3604; Kernel.NodeExists after it), and
// op=SeamExistsWithLabel the call of pagedRead.nodeHasLabel.
func BenchmarkNodeProbeHot(b *testing.B) {
	const nodes = 64
	g := openGraph(b)
	ctx := b.Context()
	tx, err := g.Begin(ctx)
	if err != nil {
		b.Fatal(err)
	}
	ids := make([]uint64, 0, nodes)
	for range nodes {
		id, err := tx.CreateNode(ctx, []string{"A", "B"}, bigBody("x"))
		if err != nil {
			b.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := tx.Commit(ctx); err != nil {
		b.Fatal(err)
	}
	label, ok, err := g.Tokens().Lookup(ctx, record.TokenLabel, "B")
	if err != nil || !ok {
		b.Fatalf("label B: %v, %v", ok, err)
	}
	r, err := g.Begin(ctx)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = r.Rollback(context.Background()) }() // read-only
	s := r.Snapshot()
	k := g.Kernel()
	nc := k.NodeCursor()
	defer nc.Close()
	for _, bc := range []struct {
		op string
		fn func(id uint64) (bool, error)
	}{
		{"Exists", func(id uint64) (bool, error) { return nc.Exists(ctx, s, id) }},
		{"ExistsWithLabel", func(id uint64) (bool, error) {
			_, has, err := nc.ExistsWithLabel(ctx, s, id, label)
			return has, err
		}},
		{"SeamExists", func(id uint64) (bool, error) { return k.NodeExists(ctx, s, id) }},
		{"SeamExistsWithLabel", func(id uint64) (bool, error) {
			c := k.NodeCursor()
			defer c.Close()
			_, has, err := c.ExistsWithLabel(ctx, s, id, label)
			return has, err
		}},
	} {
		b.Run("op="+bc.op, func(b *testing.B) {
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				ok, err := bc.fn(ids[(i*7919)%nodes])
				if err != nil || !ok {
					b.Fatalf("%s = %v, %v", bc.op, ok, err)
				}
				i++
			}
		})
	}
}

// BenchmarkNodeProbeCold measures the per-row node existence probe of the
// Cypher row pipeline (Kernel.NodeExists, the call of cypher's
// pagedNodeExists) on resident pages whose slots are not in the CPU caches,
// the access pattern of Portal BASE Q079 (task 3610): 1<<18 committed nodes
// with inline bodies (32 MiB of node pages, above the last-level cache) read
// at one snapshot in a stride that defeats the hardware prefetcher.
func BenchmarkNodeProbeCold(b *testing.B) {
	const nodes = 1 << 18
	g, err := paged.OpenInMemory[string, int64](b.Context(), paged.Config[string, int64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec(),
	}, &paged.Options{
		PageCacheBytes: 256 << 20, Streams: 16,
		CheckpointInterval: 1000 * time.Hour, CheckpointWALBytes: 1 << 40,
	})
	if err != nil {
		b.Fatalf("paged.OpenInMemory: %v", err)
	}
	b.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := g.Close(ctx); err != nil {
			b.Errorf("Close: %v", err)
		}
	})
	ctx := b.Context()
	ids := make([]uint64, 0, nodes)
	for len(ids) < nodes {
		tx, err := g.Begin(ctx)
		if err != nil {
			b.Fatal(err)
		}
		for range 1 << 14 {
			id, err := tx.CreateNode(ctx, []string{"A"}, nil)
			if err != nil {
				b.Fatal(err)
			}
			ids = append(ids, id)
		}
		if err := tx.Commit(ctx); err != nil {
			b.Fatal(err)
		}
	}
	r, err := g.Begin(ctx)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = r.Rollback(context.Background()) }() // read-only
	s := r.Snapshot()
	k := g.Kernel()
	for _, id := range ids { // make every node page resident
		if ok, err := k.NodeExists(ctx, s, id); err != nil || !ok {
			b.Fatalf("NodeExists(%d) = %v, %v", id, ok, err)
		}
	}
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		ok, err := k.NodeExists(ctx, s, ids[(i*7919)&(nodes-1)])
		if err != nil || !ok {
			b.Fatalf("NodeExists = %v, %v", ok, err)
		}
		i++
	}
}
