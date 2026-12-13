package cypher_test

// paged_d575_bench_test.go — D575 item 5: the columnar Expand/Filter chain and
// the fused cyclic expand on the paged engine, each against the row-mode plan
// it replaces on the same store. Compare the arms with
// `benchstat -col /arm`; run with GOGRAPH_FSYNC_LATENCY=off.

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// benchPagedD575 opens a paged store under b's temp dir, seeds it and returns
// the default engine and one with the fused cyclic expand enabled.
func benchPagedD575(b *testing.B, seed ...string) (def, fused *cypher.Engine) {
	b.Helper()
	o, err := store.OpenPaged(filepath.Join(b.TempDir(), "db"),
		store.Options[string, float64]{Codec: txn.NewStringCodec()}, &paged.Options{NoSync: true})
	if err != nil {
		b.Fatalf("open paged store: %v", err)
	}
	b.Cleanup(func() { _ = o.CloseCtx(context.Background()) })
	def = cypher.NewEngineWithOpened(o)
	for _, q := range seed {
		benchDrain(b, def, q)
	}
	return def, cypher.NewEngineWithOptions(o.Paged().LPG(), cypher.EngineOptions{EnableCyclicIntersect: true})
}

// benchDrain runs q and drains its rows, returning how many there were.
func benchDrain(b *testing.B, eng *cypher.Engine, q string) int {
	res, err := eng.RunAny(context.Background(), q, nil)
	if err != nil {
		b.Fatalf("%s: %v", q, err)
	}
	n := 0
	for res.Next() {
		n++
	}
	if err := res.Err(); err != nil {
		b.Fatalf("%s: %v", q, err)
	}
	if err := res.Close(); err != nil {
		b.Fatalf("%s: close: %v", q, err)
	}
	return n
}

// benchSocialSeed is 2000 users with 8 out-FRIEND relationships each to
// pseudo-random users, so cycles exist without a ring's regularity.
var benchSocialSeed = []string{
	`UNWIND range(0, 1999) AS i CREATE (:U {id: i, v: toString(i % 10)})`,
	`MATCH (a:U) UNWIND range(1, 8) AS k MATCH (b:U {id: (a.id * 31 + k * 97) % 2000}) CREATE (a)-[:FRIEND]->(b)`,
	`CREATE INDEX FOR (n:U) ON (n.id)`,
}

func BenchmarkPagedD575_ExpandFilter(b *testing.B) {
	eng, _ := benchPagedD575(b, benchSocialSeed...)
	for _, arm := range []struct{ name, q string }{
		{"arm=columnar", `MATCH (u)-[r]->(p) WHERE p.v >= '8' RETURN p.v AS v`},
		{"arm=row", `MATCH (u)-[r]->(p) WHERE coalesce(p.v) >= '8' RETURN coalesce(p.v) AS v`},
	} {
		b.Run(arm.name, func(b *testing.B) {
			want := benchDrain(b, eng, arm.q)
			b.ReportAllocs()
			for b.Loop() {
				if got := benchDrain(b, eng, arm.q); got != want {
					b.Fatalf("rows %d, want %d", got, want)
				}
			}
		})
	}
}

func BenchmarkPagedD575_Cyclic(b *testing.B) {
	def, fused := benchPagedD575(b, benchSocialSeed...)
	const q = `MATCH (a:U)-[:FRIEND]->(b)-[:FRIEND]->(c)-[:FRIEND]->(a) RETURN a.id`
	want := benchDrain(b, def, q)
	if got := benchDrain(b, fused, q); got != want {
		b.Fatalf("fused rows %d, two-Expand rows %d", got, want)
	}
	for _, arm := range []struct {
		name string
		eng  *cypher.Engine
	}{{"arm=fused", fused}, {"arm=twoexpand", def}} {
		b.Run(arm.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				benchDrain(b, arm.eng, q)
			}
		})
	}
}
