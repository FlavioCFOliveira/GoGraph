package execution

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
)

// BenchmarkReadBody (rmp #3277 F5) compares what one measured CypherQuery
// execution runs with the bare query: "bare" runs the query and reads every
// value of every row, discarding it; "body" is the task's measured drain
// (the same, keeping the values in the reused row buffer); "old" is the
// pre-#3277 body, which also rendered and hashed every row inside the
// measured region and built the parameter map there. Compare with benchstat:
// body must match bare within noise.
func BenchmarkReadBody(b *testing.B) {
	ctx := context.Background()
	f, err := fixture.Open(ctx, "", fixture.Spec{Generator: fixture.GenLDBCSNB, Nodes: 300, Degree: 4, Seed: 20261207, Target: fixture.Memory}, fixture.OpenOptions{})
	if err != nil {
		b.Fatal(err)
	}
	// Registered before the engine's cleanup, so it runs after it (LIFO):
	// closes the store and deletes its temporary directory.
	b.Cleanup(func() { _ = f.Close() })
	e := cypher.NewEngine(f.Graph())
	b.Cleanup(func() { _ = e.Close() })
	qs, err := loadQueries(DefaultReadQueryDir, "ic2,ic9")
	if err != nil {
		b.Fatal(err)
	}
	tup, err := paramTuples(20261207, 300, 1)
	if err != nil {
		b.Fatal(err)
	}
	for _, q := range qs {
		params := readParams(tup[0])
		b.Run(q.Name+"/bare", func(b *testing.B) {
			for b.Loop() {
				res, err := e.Run(ctx, q.Text, params)
				if err != nil {
					b.Fatal(err)
				}
				n := len(res.Columns())
				for res.Next() {
					for i := range n {
						_ = res.ValueAt(i)
					}
				}
				if err := errors.Join(res.Err(), res.Close()); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(q.Name+"/body", func(b *testing.B) {
			var rows rowBuf
			for b.Loop() {
				if err := rows.drain(ctx, e, q.Text, params); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(q.Name+"/old", func(b *testing.B) {
			r := renderer{g: f.Graph()}
			for b.Loop() {
				if _, err := readRows(ctx, e, &r, q.Text, readParams(tup[0])); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
