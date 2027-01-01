package index_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
)

// BenchmarkTokenRecheckHot measures the token-index recheck (lookup.hasToken)
// on resident pages (task 3604): one op scans label L over 64 committed nodes
// labelled L and M whose bodies live in dynamic runs, so each hit rechecks the
// slot, the version chain and the run's label prefix. The scan runs under a
// cancellable context, as a statement's scan does. ns/hit is the cost per
// rechecked candidate.
func BenchmarkTokenRecheckHot(b *testing.B) {
	const nodes = 64
	ctx := b.Context()
	g := openGraph(b)
	update(ctx, b, g, func(tx *paged.Tx[int, float64]) error {
		for range nodes {
			if _, err := tx.CreateNode(ctx, []string{"L", "M"}, bulky("d")); err != nil {
				return err
			}
		}
		return nil
	})
	lt := labelToken(ctx, b, g, "L")
	x := g.Components().Indexes.Labels()
	v := view(ctx, b, g)
	defer v.Close()
	s := v.PagedSnapshot()
	b.ReportAllocs()
	hits := 0
	for b.Loop() {
		c := x.Scan(ctx, lt, 0, ^uint64(0), s)
		n := 0
		for c.Next() {
			n++
		}
		if err := c.Err(); err != nil || n != nodes {
			b.Fatalf("scan: %d hits, %v; want %d", n, err, nodes)
		}
		c.Close()
		hits += n
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(hits), "ns/hit")
}
