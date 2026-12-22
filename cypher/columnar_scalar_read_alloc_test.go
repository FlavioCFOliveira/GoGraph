//go:build !race

package cypher_test

// columnar_scalar_read_alloc_test.go — allocation gate for rmp #3149.
//
// Since the byte-stream property bag (#2408, commit 8a84f83b) every node-property
// read decoded the stream into a boxed lpg.PropertyValue, and boxing an int64
// outside Go's static 0..255 table, or any float64, heap-allocates. The columnar
// filter and projection read each row's property through that route, so
// BenchmarkEngReadProject (bench/mtaudit) rose from 67 to ~3,529 allocs/op. Both
// now read through the unboxed lpg.ReadView.NodePropertyScalarByID.
//
// The fixture stores only values the boxed route must allocate for (int64 >= 1000,
// non-integral float64), over scalarGateRows nodes, and runs the benchmark's own
// query shape — a pushed-down comparison plus a projection, two reads per row. The
// boxed route costs >= 2*scalarGateRows allocations per query (4,000); the unboxed
// route measured 41 on BenchmarkEngReadProject. The ceiling of 400 sits inside the
// #1704 target ("low hundreds") and an order of magnitude below the boxed cost, so
// one boxed read per row in either operator fails it.
//
// Gated !race because the race detector inflates heap accounting. Layer: short.

import (
	"context"
	"strconv"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

const (
	scalarGateRows      = 2000
	maxScalarGateAllocs = 400
)

func TestColumnarScalarRead_AllocationGate(t *testing.T) {
	g := lpgtest.StringFloat64(t)
	var wantInt int64
	var wantFloat float64
	for i := 0; i < scalarGateRows; i++ {
		k := "n" + strconv.Itoa(i)
		if err := g.AddNode(k); err != nil {
			t.Fatalf("AddNode: %v", err)
		}
		iv := int64(1000 + i)
		fv := float64(i) + 0.5
		wantInt += iv
		wantFloat += fv
		if err := g.SetNodeProperty(k, "v", lpg.Int64Value(iv)); err != nil {
			t.Fatalf("SetNodeProperty v: %v", err)
		}
		if err := g.SetNodeProperty(k, "f", lpg.Float64Value(fv)); err != nil {
			t.Fatalf("SetNodeProperty f: %v", err)
		}
	}
	eng := cypher.NewEngine(g)

	for _, tc := range []struct {
		name, query string
		check       func(t *testing.T, rows []expr.Value)
	}{
		{"int64", "MATCH (n) WHERE n.v >= 0 RETURN n.v AS x", func(t *testing.T, rows []expr.Value) {
			var sum int64
			for _, r := range rows {
				sum += int64(r.(expr.IntegerValue))
			}
			if sum != wantInt {
				t.Fatalf("sum = %d, want %d", sum, wantInt)
			}
		}},
		{"float64", "MATCH (n) WHERE n.f >= 0.0 RETURN n.f AS x", func(t *testing.T, rows []expr.Value) {
			var sum float64
			for _, r := range rows {
				sum += float64(r.(expr.FloatValue))
			}
			if sum != wantFloat {
				t.Fatalf("sum = %v, want %v", sum, wantFloat)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := eng.Run(context.Background(), tc.query, nil)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			rows := collectScalarGateRows(t, res)
			if len(rows) != scalarGateRows {
				t.Fatalf("rows = %d, want %d", len(rows), scalarGateRows)
			}
			tc.check(t, rows)

			skipAllocationGate(t)
			drainOnce(t, eng, tc.query) // warm the plan cache and pools
			if n := testing.AllocsPerRun(5, func() { drainOnce(t, eng, tc.query) }); n > maxScalarGateAllocs {
				t.Fatalf("%s: %.0f allocs per query over %d rows, want <= %d (a boxed per-row read costs >= %d)",
					tc.query, n, scalarGateRows, maxScalarGateAllocs, 2*scalarGateRows)
			}
		})
	}
}

func collectScalarGateRows(t *testing.T, res *cypher.Result) []expr.Value {
	t.Helper()
	defer func() {
		if err := res.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()
	var rows []expr.Value
	for res.Next() {
		rows = append(rows, res.ValueAt(0))
	}
	if err := res.Err(); err != nil {
		t.Fatalf("Err: %v", err)
	}
	return rows
}
