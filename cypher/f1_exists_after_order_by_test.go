package cypher

// f1_exists_after_order_by_test.go — regression for rmp #3532 FINDING 5773: a
// subquery correlated on a SCALAR outer variable read that variable as the node
// whose id its integer value happened to equal, so
// `EXISTS { MATCH (h)-[:R]->(t) WHERE t.v > k }` compared t.v with a node and
// answered false.
//
// Every case binds k to 1, and the fixture proves a node with id 1 exists, so a
// scalar mistaken for a node id is always caught. The cases cover the
// projection-position lift (subqueryApply) and the expression evaluator, whose
// outer contexts are a plan layout's slots or an overflow binding.
//
// Layer: short.

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// f1Column runs q on eng in its own transaction and returns its first column,
// failing the test on any error.
func f1Column(t *testing.T, eng *Engine, q string) []expr.Value {
	t.Helper()
	return f1ColumnAt(t, eng, q, 0)
}

// f1ColumnAt is [f1Column] for column col.
func f1ColumnAt(t *testing.T, eng *Engine, q string, col int) []expr.Value {
	t.Helper()
	r, err := eng.RunInTx(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer func() { _ = r.Close() }() // Err is checked below; Close adds nothing for a drained result
	var got []expr.Value
	for r.Next() {
		got = append(got, r.ValueAt(col))
	}
	if err := r.Err(); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return got
}

func TestF1SubqueryKeepsAScalarOuterVariableAScalar(t *testing.T) {
	t.Parallel()
	eng := NewEngine(lpgtest.StringFloat64(t))
	f1Column(t, eng, `CREATE (h:H {k: 1})-[:R]->(:T {v: 10}), (h)-[:R]->(:T {v: 20}), (:H {k: 2})`)
	// The precondition every case relies on: the integer 1 is a live node id.
	if got := f1Column(t, eng, `MATCH (n) WHERE id(n) = 1 RETURN count(n)`); len(got) != 1 || !expr.Equivalent(got[0], expr.IntegerValue(1)) {
		t.Fatalf("no node has id 1 (%v): the fixture no longer makes k collide with a node id", got)
	}
	b := func(v bool) expr.Value { return expr.BoolValue(v) }
	i := func(v int64) expr.Value { return expr.IntegerValue(v) }
	cases := []struct {
		name, q string
		col     int // the column read
		want    []expr.Value
	}{
		// The finding's query: the projection-position lift.
		{"lifted EXISTS after ORDER BY",
			`MATCH (h:H) WITH h, h.k AS k ORDER BY k RETURN EXISTS { MATCH (h)-[:R]->(t) WHERE t.v > k } AS out`,
			0, []expr.Value{b(true), b(false)}},
		{"lifted EXISTS without ORDER BY",
			`MATCH (h:H) WITH h, h.k AS k RETURN h.k AS hk, EXISTS { MATCH (h)-[:R]->(t) WHERE t.v > k } AS out ORDER BY hk`,
			1, []expr.Value{b(true), b(false)}},
		{"lifted COUNT reading k",
			`MATCH (h:H) WITH h, h.k AS k ORDER BY k RETURN COUNT { MATCH (h)-[:R]->(t) WHERE t.v > k * 15 } AS out`,
			0, []expr.Value{i(1), i(0)}},
		// The expression evaluator: a nested occurrence, over plan slots.
		{"evaluated EXISTS under NOT",
			`MATCH (h:H) WITH h, h.k AS k ORDER BY k RETURN NOT EXISTS { MATCH (h)-[:R]->(t) WHERE t.v > k } AS out`,
			0, []expr.Value{b(false), b(true)}},
		{"evaluated COLLECT returning k",
			`MATCH (h:H) WITH h, h.k AS k ORDER BY k RETURN COLLECT { MATCH (h)-[:R]->(t) RETURN k AS kk } AS out`,
			0, []expr.Value{expr.ListValue{i(1), i(1)}, expr.ListValue{}}},
		{"evaluated COLLECT returning k, sorted after the projection",
			`MATCH (h:H) WITH h, h.k AS k RETURN COLLECT { MATCH (h)-[:R]->(t) RETURN k AS kk } AS out ORDER BY size(out) DESC`,
			0, []expr.Value{expr.ListValue{i(1), i(1)}, expr.ListValue{}}},
		{"evaluated COLLECT returning an UNWIND scalar",
			`MATCH (h:H) UNWIND [h.k] AS k RETURN COLLECT { MATCH (h)-[:R]->(t) RETURN k AS kk } AS out ORDER BY size(out) DESC`,
			0, []expr.Value{expr.ListValue{i(1), i(1)}, expr.ListValue{}}},
		// An overflow binding: a list-comprehension variable.
		{"evaluated COUNT over a comprehension variable",
			`MATCH (h:H) WITH h ORDER BY h.k RETURN [x IN [1] | COUNT { MATCH (h)-[:R]->(t) WHERE t.v > x * 15 }] AS out`,
			0, []expr.Value{expr.ListValue{i(1)}, expr.ListValue{i(0)}}},
		// The other direction: a node read bare in the body is still a node.
		{"evaluated COLLECT returning the outer node",
			`MATCH (h:H) WITH h ORDER BY h.k RETURN COLLECT { MATCH (h)-[:R]->(t) RETURN h.k AS hk } AS out`,
			0, []expr.Value{expr.ListValue{i(1), i(1)}, expr.ListValue{}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := f1ColumnAt(t, eng, c.q, c.col)
			if len(got) != len(c.want) {
				t.Fatalf("%d rows %v, want %v", len(got), got, c.want)
			}
			for r := range got {
				if !expr.Equivalent(got[r], c.want[r]) || got[r].Kind() != c.want[r].Kind() {
					t.Errorf("row %d = %v, want %v", r, got[r], c.want[r])
				}
			}
		})
	}
}
