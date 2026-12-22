package cypher_test

// node_id_carry_test.go — a node carried through WITH, a grouping key, a
// count(CASE … THEN n END) or an expression the scalar-use analysis cannot
// classify is read whole only where a reader needs it, and every value a client
// receives is exactly what the eager materialisation returned (rmp #3326).
//
// Layer: short.

import (
	"context"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// carryRank returns the rank property of the whole node v, failing unless v is
// the whole node ([assertWholeNode]).
func carryRank(t *testing.T, v expr.Value) int {
	t.Helper()
	assertWholeNode(t, v)
	return int(v.(expr.NodeValue).Properties["rank"].(expr.IntegerValue))
}

// carryTarget is the rank of the d-th (1-based) :K target of the node of rank i
// in [nodeRefGraph].
func carryTarget(i, d int) int { return (i + d*nodeRefStride) % nodeRefNodes }

// TestNodeIDCarry_ReturnsWholeNodes pins what a client receives: a node carried
// as an id through one or more WITH clauses, a grouping key, DISTINCT, ORDER BY
// and collect() is the WHOLE node when it is returned.
func TestNodeIDCarry_ReturnsWholeNodes(t *testing.T) {
	t.Parallel()
	eng := cypher.NewEngine(nodeRefGraph(t))

	// One whole node per row, every rank once.
	for _, q := range []string{
		`MATCH (u:P) WITH u RETURN u`,
		`MATCH (u:P) WITH u AS x WITH x RETURN x AS u`,
		`MATCH (u:P)-[:K]->(:P) WITH DISTINCT u RETURN u`,
		`MATCH (u:P)-[:K]->(:P) WITH u, count(*) AS deg WITH u, deg WHERE deg > 0 RETURN u`,
		`MATCH (u:P)-[:K]->(v:P) WITH DISTINCT u, v WITH u, count(v) AS deg RETURN u`,
		`MATCH (u:P) WITH u ORDER BY u.rank DESC WITH u RETURN u`,
		`MATCH (u:P) WITH u, size([(u)-[:K]->(x) | x]) AS deg RETURN u`,
		`MATCH (u:P) OPTIONAL MATCH (u)-[:NONE]->(z) WITH u, z RETURN u`,
	} {
		rows := nodeRefRows(t, eng, q)
		if len(rows) != nodeRefNodes {
			t.Fatalf("%q: %d rows, want %d", q, len(rows), nodeRefNodes)
		}
		seen := make([]bool, nodeRefNodes)
		for _, r := range rows {
			rank := carryRank(t, r["u"])
			if seen[rank] {
				t.Fatalf("%q: node %d returned twice", q, rank)
			}
			seen[rank] = true
		}
	}

	// collect(n) over carried ids: lists of whole nodes, the right members.
	for _, q := range []string{
		`MATCH (u:P)-[:K]->(v:P) WITH u, v WITH u, collect(v) AS vs RETURN u.rank AS r, vs`,
		`MATCH (u:P)-[:K]->(v:P) WITH DISTINCT u, v RETURN u.rank AS r, collect(v) AS vs`,
	} {
		rows := nodeRefRows(t, eng, q)
		if len(rows) != nodeRefNodes {
			t.Fatalf("%q: %d rows, want %d", q, len(rows), nodeRefNodes)
		}
		for _, r := range rows {
			i := int(r["r"].(expr.IntegerValue))
			vs, ok := r["vs"].(expr.ListValue)
			if !ok || len(vs) != nodeRefOutDegree {
				t.Fatalf("%q: rank %d: vs = %v, want %d nodes", q, i, r["vs"], nodeRefOutDegree)
			}
			got := make([]int, 0, len(vs))
			want := make([]int, 0, len(vs))
			for d, v := range vs {
				got = append(got, carryRank(t, v))
				want = append(want, carryTarget(i, d+1))
			}
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("%q: rank %d: targets %v, want %v", q, i, got, want)
			}
		}
	}

	// A grouping key returned after a second aggregation is whole and keyed right.
	rows := nodeRefRows(t, eng, `MATCH (u:P)-[:K]->(v:P) WITH v, count(u) AS indeg WITH indeg, collect(v) AS vs RETURN indeg, vs`)
	if len(rows) != 1 || !expr.Equivalent(rows[0]["indeg"], expr.IntegerValue(nodeRefOutDegree)) {
		t.Fatalf("in-degree groups = %v, want one group of %d", rows, nodeRefOutDegree)
	}
	if vs := rows[0]["vs"].(expr.ListValue); len(vs) != nodeRefNodes {
		t.Fatalf("collected keys = %d, want %d", len(vs), nodeRefNodes)
	} else {
		for _, v := range vs {
			carryRank(t, v)
		}
	}
}

// TestNodeIDCarry_ScalarAliasStaysANode pins the guard on a WITH item whose
// output name already carries a scalar fact: the forwarded cell would be read as
// an integer, so the node is materialised as before.
func TestNodeIDCarry_ScalarAliasStaysANode(t *testing.T) {
	t.Parallel()
	eng := cypher.NewEngine(nodeRefGraph(t))
	rows := nodeRefRows(t, eng, `MATCH (n:P) WITH count(*) AS c MATCH (m:P) WHERE m.rank = 7 WITH m AS c RETURN c`)
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	if rank := carryRank(t, rows[0]["c"]); rank != 7 {
		t.Fatalf("c.rank = %d, want 7", rank)
	}
	// Integers coinciding with node ids stay integers through a carrier WITH.
	rows = nodeRefRows(t, eng, `UNWIND [0, 1, 2] AS x WITH x WITH x, count(*) AS k RETURN x ORDER BY x`)
	for i, r := range rows {
		if !expr.Equivalent(r["x"], expr.IntegerValue(int64(i))) {
			t.Fatalf("row %d: x = %T %v, want integer %d", i, r["x"], r["x"], i)
		}
		if _, isInt := r["x"].(expr.IntegerValue); !isInt {
			t.Fatalf("row %d: x = %T, want expr.IntegerValue", i, r["x"])
		}
	}
}

// TestNodeIDCarry_ReadsThroughCarriedIDs pins the readers of a carried id:
// properties, labels, identity, DISTINCT and grouping, ORDER BY, pattern
// predicates and comprehensions, expands, count(DISTINCT CASE … THEN n END).
func TestNodeIDCarry_ReadsThroughCarriedIDs(t *testing.T) {
	t.Parallel()
	eng := cypher.NewEngine(nodeRefGraph(t))
	one := func(q string) map[string]expr.Value {
		t.Helper()
		rows := nodeRefRows(t, eng, q)
		if len(rows) != 1 {
			t.Fatalf("%q: rows = %d, want 1", q, len(rows))
		}
		return rows[0]
	}
	want := func(q, col string, w expr.Value) {
		t.Helper()
		if got := one(q)[col]; !expr.Equivalent(got, w) {
			t.Fatalf("%q: %s = %v, want %v", q, col, got, w)
		}
	}
	const edges = nodeRefNodes * nodeRefOutDegree
	sumRank := int64(nodeRefNodes * (nodeRefNodes - 1) / 2)

	want(`MATCH (u:P) WITH u RETURN sum(u.rank) AS s`, "s", expr.IntegerValue(sumRank))
	want(`MATCH (u:P) WITH u WHERE u:P RETURN count(u) AS c`, "c", expr.IntegerValue(nodeRefNodes))
	want(`MATCH (u:P) WITH u RETURN count(DISTINCT u) AS c`, "c", expr.IntegerValue(nodeRefNodes))
	want(`MATCH (u:P)-[:K]->(v:P) WITH u, v WHERE u <> v RETURN count(*) AS c`, "c", expr.IntegerValue(edges))
	want(`MATCH (u:P)-[:K]->(v:P) WITH u, v MATCH (v)-[:K]->(w) RETURN count(w) AS c`, "c", expr.IntegerValue(edges*nodeRefOutDegree))
	want(`MATCH (u:P)-[:K]->(v:P) WITH u, v WHERE (v)-[:K]->(u) RETURN count(*) AS c`, "c", expr.IntegerValue(0))
	want(`MATCH (u:P)-[:K]->(v:P) WITH u, v RETURN sum(size([(v)-[:K]->(x) | x.rank])) AS c`, "c", expr.IntegerValue(edges*nodeRefOutDegree))
	want(`MATCH (u:P)-[:K]->(:P) WITH u, count(*) AS deg RETURN sum(u.rank) AS s, sum(deg) AS d`, "s", expr.IntegerValue(sumRank))
	want(`MATCH (u:P)-[:K]->(v:P) WITH u, v ORDER BY v.rank, u.rank LIMIT 1 RETURN v.rank AS r`, "r", expr.IntegerValue(0))
	want(`MATCH (u:P)-[:K]->(v:P) WITH u, v, keys(u) AS k RETURN count(DISTINCT size(k)) AS c`, "c", expr.IntegerValue(1))

	// count(DISTINCT CASE … THEN n END): node identity, nulls skipped.
	want(`MATCH (u:P)-[r:K]->(v:P) RETURN count(DISTINCT CASE WHEN r.w = 1 THEN v END) AS c`, "c", expr.IntegerValue(nodeRefNodes))
	want(`MATCH (u:P)-[r:K]->(v:P) RETURN count(CASE WHEN r.w = 1 THEN v END) AS c`, "c", expr.IntegerValue(nodeRefNodes))
	want(`MATCH (u:P)-[r:K]->(v:P) WITH u, v, r RETURN count(DISTINCT CASE WHEN u.rank < 10 THEN v ELSE null END) AS c`, "c", expr.IntegerValue(10*nodeRefOutDegree))
	// The result variable also read by a condition: bound whole, same answer.
	want(`MATCH (u:P)-[r:K]->(v:P) RETURN count(DISTINCT CASE WHEN v.rank < 5 THEN v END) AS c`, "c", expr.IntegerValue(5))

	// Grouped by a carried key, per-group values exact.
	rows := nodeRefRows(t, eng, `MATCH (u:P)-[:K]->(v:P) WITH u, collect(v.rank) AS vr RETURN u.rank AS r, vr ORDER BY r`)
	if len(rows) != nodeRefNodes {
		t.Fatalf("groups = %d, want %d", len(rows), nodeRefNodes)
	}
	for i, r := range rows {
		got := make([]int, 0, nodeRefOutDegree)
		for _, x := range r["vr"].(expr.ListValue) {
			got = append(got, int(x.(expr.IntegerValue)))
		}
		w := make([]int, 0, nodeRefOutDegree)
		for d := 1; d <= nodeRefOutDegree; d++ {
			w = append(w, carryTarget(i, d))
		}
		slices.Sort(got)
		slices.Sort(w)
		if !slices.Equal(got, w) {
			t.Fatalf("rank %d: targets %v, want %v", i, got, w)
		}
	}

	// A CASE item that returns a node: the selected node is whole, the other
	// branch null, the unnamed node of the row irrelevant.
	rows = nodeRefRows(t, eng, `MATCH (u:P)-[:K]->(v:P) WHERE u.rank < 3 WITH CASE WHEN v.rank % 2 = 0 THEN v END AS d, v.rank AS vr RETURN d, vr`)
	if len(rows) != 3*nodeRefOutDegree {
		t.Fatalf("CASE rows = %d, want %d", len(rows), 3*nodeRefOutDegree)
	}
	for _, r := range rows {
		vr := int(r["vr"].(expr.IntegerValue))
		if vr%2 != 0 {
			if !expr.IsNull(r["d"]) {
				t.Fatalf("vr=%d: d = %v, want null", vr, r["d"])
			}
			continue
		}
		if rank := carryRank(t, r["d"]); rank != vr {
			t.Fatalf("d.rank = %d, want %d", rank, vr)
		}
	}
}

// TestNodeIDCarry_AllocationBound pins the WORK rmp #3326 removes. Every shape is
// result-identical to the eager materialisation, so only allocation can tell
// them apart. Bounds and their measurements are in the table.
func TestNodeIDCarry_AllocationBound(t *testing.T) {
	eng := cypher.NewEngine(nodeRefGraph(t))
	ctx := context.Background()
	const rows = nodeRefNodes * nodeRefOutDegree
	for _, tc := range []struct {
		q        string
		maxPerRw float64
	}{
		// Measured on this fixture (darwin/arm64), allocations per input row,
		// before (e020e87) → after. The bound sits between them.
		// Grouping key built once per run → carried as its id: 4.81 → 3.37.
		{`MATCH (u:P)-[:K]->(:P) WITH u, count(*) AS deg RETURN max(deg) AS m`, 4.1},
		// The same key under count(v), which the count(v) → count(*) rewrite
		// copies (rmp #2657): the copy must still carry the key as its id.
		{`MATCH (u:P)-[:K]->(v:P) WITH u, count(v) AS deg RETURN max(deg) AS m`, 4.1},
		// A sort key reading one property of a carried node: 22.20 → 6.20.
		{`MATCH (u:P)-[:K]->(v:P) WITH u, v ORDER BY v.rank, u.rank WITH u, v RETURN count(v) AS c`, 14},
		// An UNWIND list reading one property of a carried node: 24.18 → 9.19.
		{`MATCH (u:P)-[:K]->(v:P) WITH u, v UNWIND [v.rank, u.rank] AS x RETURN sum(x) AS s`, 16},
		// WITH DISTINCT of two nodes, then one property and a count: 23.46 → 9.02.
		{`MATCH (u:P)-[:K]->(v:P) WITH DISTINCT u, v RETURN u.name AS n, count(v) AS c`, 16},
		// A CASE item naming one node; the other node of the row is not named:
		// 34.90 → 10.46.
		{`MATCH (u:P)-[:K]->(v:P) WITH CASE WHEN v.rank >= 0 THEN v END AS d RETURN count(d) AS c`, 22},
		// A pattern comprehension: was unclassified, loaded both nodes whole:
		// 44.63 → 2.75.
		{`MATCH (u:P)-[:K]->(v:P) WITH u, size([(v)-[:K]->(x) | x]) AS d RETURN sum(d) AS s`, 20},
		// count(DISTINCT CASE … THEN v END): v built whole per row → its id:
		// 12.71 → 3.99.
		{`MATCH (u:P)-[r:K]->(v:P) RETURN count(DISTINCT CASE WHEN r.w > 0 THEN v END) AS c`, 8},
	} {
		t.Run(tc.q, func(t *testing.T) {
			run := func() {
				res, err := eng.Run(ctx, tc.q, nil)
				if err != nil {
					t.Fatalf("Run %q: %v", tc.q, err)
				}
				for res.Next() {
				}
				if err := res.Err(); err != nil {
					t.Fatalf("Err %q: %v", tc.q, err)
				}
				_ = res.Close()
			}
			run()
			skipAllocationGate(t)
			perRow := testing.AllocsPerRun(5, run) / rows
			t.Logf("%q: %.2f allocs per input row", tc.q, perRow)
			if perRow > tc.maxPerRw {
				t.Errorf("%q: %.2f allocs per input row, want <= %.1f (whole-node materialisation is back)", tc.q, perRow, tc.maxPerRw)
			}
		})
	}
}

// BenchmarkNodeIDCarry measures the shapes of [TestNodeIDCarry_AllocationBound],
// a carried grouping key returned to the client, and one control that carries
// no node (rmp #3326).
func BenchmarkNodeIDCarry(b *testing.B) {
	eng := cypher.NewEngine(nodeRefGraph(b))
	ctx := context.Background()
	for _, bc := range []struct{ name, q string }{
		{"GroupKey", `MATCH (u:P)-[:K]->(:P) WITH u, count(*) AS deg RETURN max(deg) AS m`},
		{"WithDistinct", `MATCH (u:P)-[:K]->(v:P) WITH DISTINCT u, v RETURN u.name AS n, count(v) AS c`},
		{"CaseItem", `MATCH (u:P)-[:K]->(v:P) WITH CASE WHEN v.rank >= 0 THEN v END AS d RETURN count(d) AS c`},
		{"PatternComp", `MATCH (u:P)-[:K]->(v:P) WITH u, size([(v)-[:K]->(x) | x]) AS d RETURN sum(d) AS s`},
		{"CountDistinctCase", `MATCH (u:P)-[r:K]->(v:P) RETURN count(DISTINCT CASE WHEN r.w > 0 THEN v END) AS c`},
		{"ReturnNode", `MATCH (u:P)-[:K]->(v:P) WITH u, count(v) AS c RETURN u, c`},
		{"Control", `MATCH (u:P)-[:K]->(v:P) RETURN count(*) AS c`},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				res, err := eng.Run(ctx, bc.q, nil)
				if err != nil {
					b.Fatal(err)
				}
				for res.Next() {
				}
				if err := res.Err(); err != nil {
					b.Fatal(err)
				}
				_ = res.Close()
			}
		})
	}
}
