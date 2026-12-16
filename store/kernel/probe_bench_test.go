package kernel_test

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// BenchmarkNodeProbeHot measures the in-memory CPU of the node probes of the
// Cypher row pipeline on resident pages (task 3604): 64 committed nodes
// labelled A and B, bodies in dynamic runs, read at one snapshot with a prime
// stride. op=Exists and op=ExistsWithLabel reuse one cursor; op=SeamExists is
// the call cypher's pagedRead.nodeExists makes per row (acquire a cursor,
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
