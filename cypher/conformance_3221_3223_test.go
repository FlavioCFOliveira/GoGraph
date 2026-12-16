package cypher_test

// conformance_3221_3223_test.go — regression tests for:
//
//   - rmp #3221: `REMOVE l[0].q` did not parse (openCypher 677cbafa
//     <remove property item> is a postfix expression).
//   - rmp #3222: a node nested in a list or a map in the row kept a stale
//     snapshot after a write in the same statement.
//   - rmp #3223: dynamic property keys in SET and REMOVE targets, the Neo4j
//     5.24 extension (`SET n['k'] = 1`, `REMOVE n['k']`).

import (
	"context"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

func TestRemoveSubscriptedPropertyTarget_3221(t *testing.T) {
	t.Parallel()
	eng := newEngine3040(t)
	mustRun3040(t, eng, "CREATE ({i: 1, a: 1, b: 2, c: 3, d: 4})")
	for _, tc := range []struct{ q, key string }{
		{"MATCH (n {i: 1}) WITH n, [n] AS l REMOVE l[0].a", "a"},
		{"MATCH (n {i: 1}) WITH n, {k: n} AS m REMOVE m.k.b", "b"},
		{"MATCH (n {i: 1}) WITH n, [[n]] AS l REMOVE l[0][0].c", "c"},
		{"MATCH (n {i: 1}) WITH n, [n, n] AS l REMOVE l[0..2][1].d", "d"},
	} {
		mustRun3040(t, eng, tc.q)
		if got := singleValue3040(t, eng, "MATCH (n {i: 1}) RETURN n."+tc.key+" AS v", "v"); !expr.IsNull(got) {
			t.Errorf("%s: n.%s = %v, want null", tc.q, tc.key, got)
		}
	}
	if got := singleValue3040(t, eng, "WITH [null] AS l REMOVE l[0].q RETURN 1 AS v", "v"); !sameValue3040(got, expr.IntegerValue(1)) {
		t.Errorf("REMOVE through a null receiver = %v, want 1", got)
	}
	for _, q := range []string{"WITH [1] AS l REMOVE l[0].q", "WITH [{a: 1}] AS l REMOVE l[0].a.q"} {
		if _, _, err := run3040(t, eng, q); err == nil || !strings.Contains(err.Error(), "InvalidArgumentType") {
			t.Errorf("%s: error %v, want InvalidArgumentType", q, err)
		}
	}
}

func TestNestedEntityReadsAreFresh_3222(t *testing.T) {
	t.Parallel()
	cases := []struct {
		q    string
		want string
	}{
		{"MATCH (n {i: 1}) WITH n, [n] AS l SET l[0].q = 1 RETURN l[0].q AS v", "1"},
		{"MATCH (n {i: 1}) WITH n, {k: n} AS m SET m.k.q = 2 RETURN m.k.q AS v", "2"},
		{"MATCH (n {i: 1}) WITH n, [n] AS l SET n.q = 3 RETURN [x IN l | x.q] AS v", "[3]"},
		{"MATCH (n {i: 1}) WITH n, [[n]] AS l SET n.q = 4 RETURN l[0][0].q AS v", "4"},
		{"MATCH (n {i: 1}) WITH n, {a: {b: n}} AS m SET n.q = 5 RETURN m.a.b.q AS v", "5"},
		{"MATCH (n {i: 1}) WITH n, [n] AS l SET n.q = 6 RETURN [x IN l WHERE x.q = 6 | x.i] AS v", "[1]"},
		{"MATCH (n {i: 1}) WITH n, [n] AS l SET n.q = 7 RETURN reduce(s = 0, x IN l | s + x.q) AS v", "7"},
		{"MATCH (n) WITH collect(n) AS l UNWIND l AS x SET x.w = x.i * 10 WITH collect(x) AS xs, l RETURN [x IN l | x.w] AS v", "[10, 20]"},
	}
	for _, tc := range cases {
		eng := newEngine3040(t)
		mustRun3040(t, eng, "CREATE ({i: 1}), ({i: 2})")
		if got := singleValue3040(t, eng, tc.q, "v").String(); got != tc.want {
			t.Errorf("%s = %s, want %s", tc.q, got, tc.want)
		}
	}
	// A read-only statement and reads before the first write are unchanged.
	eng := newEngine3040(t)
	mustRun3040(t, eng, "CREATE ({i: 1})")
	if got := singleValue3040(t, eng, "MATCH (n) WITH [n] AS l RETURN l[0].i AS v", "v"); !sameValue3040(got, expr.IntegerValue(1)) {
		t.Errorf("read-only nested read = %v, want 1", got)
	}
}

func TestDynamicPropertyKeys_3223(t *testing.T) {
	t.Parallel()
	eng := newEngine3040(t)
	mustRun3040(t, eng, "CREATE ({i: 1, gone: 1, old: 2})")
	for _, tc := range []struct {
		q    string
		want expr.Value
	}{
		{"MATCH (n {i: 1}) SET n['k'] = 1 RETURN n.k AS v", expr.IntegerValue(1)},
		{"MATCH (n {i: 1}) SET n['k' + 'x'] = 'y' RETURN n.kx AS v", expr.StringValue("y")},
		{"MATCH (n {i: 1}) REMOVE n['gone'] RETURN n.gone AS v", expr.Null},
		{"MATCH (n {i: 1}) SET n['old'] = null RETURN n.old AS v", expr.Null},
		{"MATCH (n {i: 1}) WITH n, [n] AS l SET l[0]['deep'] = 3 RETURN n.deep AS v", expr.IntegerValue(3)},
		{"WITH null AS n SET n['k'] = 1 RETURN 1 AS v", expr.IntegerValue(1)},
		{"WITH null AS n REMOVE n['k'] RETURN 1 AS v", expr.IntegerValue(1)},
		{"CREATE ()-[r:T]->() SET r['w'] = 4 RETURN r.w AS v", expr.IntegerValue(4)},
	} {
		if got := singleValue3040(t, eng, tc.q, "v"); !sameValue3040(got, tc.want) {
			t.Errorf("%s = %v, want %v", tc.q, got, tc.want)
		}
	}
	// A parameter key and value.
	res, err := eng.RunInTxAny(context.Background(), "MATCH (n {i: 1}) SET n[$key] = $v RETURN n.p AS v", map[string]any{"key": "p", "v": 9})
	if err != nil {
		t.Fatal(err)
	}
	var got any
	for res.Next() {
		got = res.Record()["v"]
	}
	if err := res.Err(); err != nil {
		t.Fatal(err)
	}
	_ = res.Close() // the assertions are on the rows read
	if v, ok := got.(expr.Value); !ok || !sameValue3040(v, expr.IntegerValue(9)) {
		t.Errorf("SET n[$key] = $v: n.p = %v, want 9", got)
	}
	// A key that is not a STRING, null included, is an InvalidArgumentType
	// (Neo4j Cypher Manual 5, SET / REMOVE: "the dynamically calculated key
	// must evaluate to a STRING value"); a non-entity target too.
	for _, q := range []string{
		"MATCH (n {i: 1}) SET n[1] = 1",
		"MATCH (n {i: 1}) SET n[['k']] = 1",
		"MATCH (n {i: 1}) SET n[null] = 1",
		"MATCH (n {i: 1}) REMOVE n[2]",
		"WITH [1] AS l SET l[0]['k'] = 1",
	} {
		if _, _, err := run3040(t, eng, q); err == nil || !strings.Contains(err.Error(), "InvalidArgumentType") {
			t.Errorf("%s: error %v, want InvalidArgumentType", q, err)
		}
	}
	// A slice is not a property target.
	if _, _, err := run3040(t, eng, "MATCH (n) WITH [n] AS l SET l[0..1] = 1"); err == nil {
		t.Errorf("SET on a slice target succeeded")
	}
	// The internal entry function the translator emits is not callable.
	if _, _, err := run3040(t, eng, "RETURN __dynamic_property_entry('k', 1) AS v"); err == nil {
		t.Errorf("the internal dynamic-key function is callable from a query")
	}
}
