package cyphergen

import (
	"errors"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/model"
)

// tNode and tRel describe a fixture graph; node i gets id i.
type (
	tNode struct {
		labels []string
		props  map[string]value.PropertyValue
	}
	tRel struct {
		src, dst uint64
		typ      string
		props    map[string]value.PropertyValue
	}
)

func propsOf(m map[string]value.PropertyValue) []paged.Property {
	out := make([]paged.Property, 0, len(m))
	for k, v := range m {
		out = append(out, paged.Property{Key: k, Value: v})
	}
	slices.SortFunc(out, func(a, b paged.Property) int { return strings.Compare(a.Key, b.Key) })
	return out
}

func fixture(t *testing.T, nodes []tNode, rels []tRel) *model.Graph[string, float64] {
	t.Helper()
	m := model.New[string, float64]()
	tx := m.Begin()
	for i, n := range nodes {
		if err := tx.CreateNode(uint64(i), n.labels, propsOf(n.props)); err != nil {
			t.Fatalf("fixture node %d: %v", i, err)
		}
	}
	for i, r := range rels {
		if err := tx.CreateRel(uint64(i), r.src, r.dst, r.typ, 0, propsOf(r.props)); err != nil {
			t.Fatalf("fixture rel %d: %v", i, err)
		}
	}
	tx.Commit()
	return m
}

func iv(i int64) value.PropertyValue   { return value.Int64Value(i) }
func fv(f float64) value.PropertyValue { return value.Float64Value(f) }
func sv(s string) value.PropertyValue  { return value.StringValue(s) }

// rendered returns the rows of r rendered cell by cell, one string per row.
func rendered(r *Rows) []string {
	out := make([]string, len(r.Data))
	for i, row := range r.Data {
		out[i] = renderRow(row)
	}
	return out
}

// TestEvaluateTCK checks the evaluator against expectations of the openCypher
// TCK (cypher/tck/features) and CIP2016-06-14; each case names its source.
func TestEvaluateTCK(t *testing.T) {
	testfw.Begin(t)
	loop := []tNode{{labels: []string{"A"}}}
	loopRel := []tRel{{src: 0, dst: 0, typ: "LOOP"}}
	pair := []tNode{{labels: []string{"A"}}, {labels: []string{"B"}}}
	pairRel := []tRel{{src: 0, dst: 1, typ: "LOOP"}}
	chain := []tNode{{}, {}, {}}
	chainRels := []tRel{{src: 0, dst: 1, typ: "T"}, {src: 1, dst: 2, typ: "T"}}
	mixed := []tNode{
		{props: map[string]value.PropertyValue{"v": iv(1)}},
		{props: map[string]value.PropertyValue{"v": sv("a")}},
		{},
		{props: map[string]value.PropertyValue{"v": value.ListValue([]value.PropertyValue{iv(1), iv(2)})}},
		{props: map[string]value.PropertyValue{"v": fv(0.2)}},
		{props: map[string]value.PropertyValue{"v": sv("b")}},
	}
	cases := []struct {
		name   string
		nodes  []tNode
		rels   []tRel
		q      string
		params map[string]any
		want   []string // rendered rows; sorted unless ordered
		order  bool
	}{
		{name: "CountingSubgraphMatches1 [1] undirected self-loop matches once", nodes: loop, rels: loopRel,
			q: "MATCH ()--() RETURN count(*) AS c", want: []string{"1"}},
		{name: "CountingSubgraphMatches1 [2] (n)--(n) on a self-loop", nodes: loop, rels: loopRel,
			q: "MATCH (n)--(n) RETURN count(*) AS c", want: []string{"1"}},
		{name: "CountingSubgraphMatches1 [3] undirected edge matches twice", nodes: pair, rels: pairRel,
			q: "MATCH ()--() RETURN count(*) AS c", want: []string{"2"}},
		{name: "CountingSubgraphMatches1 [5] (n)-->(n) on a self-loop", nodes: loop, rels: loopRel,
			q: "MATCH (n)-->(n) RETURN count(*) AS c", want: []string{"1"}},
		{name: "relationship isomorphism within one MATCH (openCypher 9 §3.1)", nodes: pair, rels: pairRel,
			q: "MATCH (a)-[r1]-(b)-[r2]-(c) RETURN count(*) AS c", want: []string{"0"}},
		{name: "variable length 1..2 on a chain", nodes: chain, rels: chainRels,
			q: "MATCH (a)-[*1..2]->(b) RETURN count(*) AS c", want: []string{"3"}},
		{name: "variable length 0..1 includes the empty path", nodes: chain, rels: chainRels,
			q: "MATCH (a)-[*0..1]->(b) RETURN count(*) AS c", want: []string{"5"}},
		{name: "Comparison2 [4] lists", q: "RETURN [1, 0] >= [1] AS a, [1, null] >= [1] AS b, [1, 2] >= [1, null] AS c, [1, 'a'] >= [1, null] AS d, [1, 2] >= [3, null] AS e",
			want: []string{"true | true | null | null | false"}},
		{name: "Comparison2 [5] NaN", q: "RETURN $nan > 1 AS a, $nan >= 1.0 AS b, $nan < $nan AS c, $nan <= 'a' AS d",
			params: map[string]any{"nan": math.NaN()}, want: []string{"false | false | false | null"}},
		{name: "Comparison2 [6] numbers and strings", q: "RETURN 1 < 1.0 AS a, '1' < 1 AS b, 1.0 < 1.0 AS c",
			want: []string{"false | null | false"}},
		{name: "Comparison1 [6] list equality", q: "RETURN [1, 2] = [1] AS a, [null] = [1] AS b, ['a'] = [1] AS c, [[1]] = [[1], [null]] AS d, [[1], [2]] = [[1], [null]] AS e, [[1], [2, 3]] = [[1], [null]] AS f",
			want: []string{"false | null | false | false | null | false"}},
		{name: "Comparison1 [8] NaN equality", q: "RETURN $nan = $nan AS a, $nan <> $nan AS b, $nan = 'a' AS c",
			params: map[string]any{"nan": math.NaN()}, want: []string{"false | true | false"}},
		{name: "Comparison1 [9] numbers and strings", q: "RETURN 1 = 1.0 AS a, '1' = 1 AS b", want: []string{"true | false"}},
		{name: "CIP 3VL truth tables", q: "RETURN null AND false AS a, null OR true AS b, null XOR true AS c, NOT null AS d, null AND true AS e",
			want: []string{"false | true | null | null | null"}},
		{name: "IN with null elements", q: "RETURN 1 IN [null, 1] AS a, 2 IN [null, 1] AS b, null IN [] AS c, null IN [1] AS d",
			want: []string{"true | null | false | null"}},
		{name: "Aggregation2 [11] max over mixed values", nodes: mixed, q: "MATCH (n) RETURN max(n.v) AS m", want: []string{"1"}},
		{name: "Aggregation2 [12] min over mixed values", nodes: mixed, q: "MATCH (n) RETURN min(n.v) AS m", want: []string{"[1, 2]"}},
		{name: "Aggregation1 [1] count only non-null", nodes: mixed, q: "MATCH (n) RETURN count(n.v) AS c, count(*) AS s", want: []string{"5 | 6"}},
		{name: "CIP orderability global sort order", nodes: mixed, q: "MATCH (n) RETURN n.v AS v ORDER BY v",
			want: []string{"[1, 2]", `"a"`, `"b"`, "f:0.2", "1", "null"}, order: true},
		{name: "CIP orderability DESC puts null first", nodes: mixed, q: "MATCH (n) RETURN n.v AS v ORDER BY v DESC",
			want: []string{"null", "1", "f:0.2", `"b"`, `"a"`, "[1, 2]"}, order: true},
		{name: "CIP equivalence: DISTINCT keeps one of 1 and 1.0",
			nodes: []tNode{{props: map[string]value.PropertyValue{"v": iv(1)}}, {props: map[string]value.PropertyValue{"v": fv(1)}}},
			q:     "MATCH (n) RETURN DISTINCT n.v AS v", want: []string{"alt(1 | f:1)"}},
		{name: "grouping by equivalence (CIP Aggregation)",
			nodes: []tNode{{props: map[string]value.PropertyValue{"v": iv(1)}}, {props: map[string]value.PropertyValue{"v": fv(1)}}, {}},
			q:     "MATCH (n) RETURN n.v AS v, count(*) AS c", want: []string{"alt(1 | f:1) | 2", "null | 1"}},
		{name: "aggregation over no rows without a key returns defaults", q: "MATCH (n) RETURN count(*) AS c, sum(n.v) AS s, collect(n.v) AS l, max(n.v) AS m",
			want: []string{"0 | 0 | [] | null"}},
		{name: "sum of integers past Int64 and back", nodes: numbers(iv(math.MaxInt64), iv(905), iv(-2000)),
			q: "MATCH (n) RETURN sum(n.v) AS s", want: []string{"9223372036854774712"}},
		{name: "sum of integers past Int64 and a float", nodes: numbers(iv(math.MaxInt64), iv(905), fv(0.5)),
			q: "MATCH (n) RETURN sum(n.v) AS s", want: []string{"~9.223372036854776e+18±10240"}},
		{name: "sum of distinct numbers with a float that is dropped", nodes: numbers(iv(1), fv(1)),
			q: "MATCH (n) RETURN sum(DISTINCT n.v) AS s", want: []string{"~1±6.661338147750939e-16"}},
		{name: "aggregation over no rows with a key returns no row", q: "MATCH (n) RETURN n.v AS v, count(*) AS c", want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := fixture(t, tc.nodes, tc.rels)
			got, err := Evaluate(m, mustParse(t, tc.q), tc.params)
			if err != nil {
				t.Fatalf("%s: %v", tc.q, err)
			}
			rows := rendered(&got)
			want := slices.Clone(tc.want)
			if !tc.order {
				slices.Sort(rows)
				slices.Sort(want)
			}
			if !slices.Equal(rows, want) {
				t.Fatalf("%s\ngot  %q\nwant %q", tc.q, rows, want)
			}
		})
	}
}

// numbers returns a node for each value, under the key v.
func numbers(vals ...value.PropertyValue) []tNode {
	nodes := make([]tNode, len(vals))
	for i, v := range vals {
		nodes[i] = tNode{props: map[string]value.PropertyValue{"v": v}}
	}
	return nodes
}

// TestEvaluateCollect checks Aggregation5 [1]: collect() drops nulls, and its
// element order is unspecified (CIP2016-06-14, Aggregation).
func TestEvaluateCollect(t *testing.T) {
	testfw.Begin(t)
	m := fixture(t, []tNode{
		{props: map[string]value.PropertyValue{"v": iv(1)}},
		{props: map[string]value.PropertyValue{"v": sv("a")}},
		{},
	}, nil)
	got, err := Evaluate(m, mustParse(t, "MATCH (n) RETURN collect(n.v) AS l"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Data) != 1 || !got.UnorderedList[0] || Render(normalise(got.Data[0], got.UnorderedList)[0]) != `["a", 1]` {
		t.Fatalf("collect = %q (unordered %v), want [\"a\", 1] in any order", rendered(&got), got.UnorderedList)
	}
}

// TestEvaluateOutcomes checks the error classes and write semantics.
func TestEvaluateOutcomes(t *testing.T) {
	testfw.Begin(t)
	three := []tNode{
		{labels: []string{"A"}, props: map[string]value.PropertyValue{"k": iv(1), "s": sv("x")}},
		{labels: []string{"A"}, props: map[string]value.PropertyValue{"k": iv(2)}},
		{labels: []string{"B"}},
	}
	rels := []tRel{{src: 0, dst: 1, typ: "T"}, {src: 1, dst: 2, typ: "T"}}
	errCases := []struct {
		q    string
		want func(error) bool
	}{
		// A type error a short-circuit can hide is implementation-defined.
		{"RETURN (false AND 1) AS x", func(err error) bool { return errors.Is(err, ErrUnsupported) }},
		// One no evaluation order hides fails the statement.
		{"RETURN (true AND 1) AS x", func(err error) bool { var e *EvalError; return errors.As(err, &e) }},
		// A type error in WHERE depends on the plan (pushdown).
		{"MATCH (n) WHERE n.s AND true RETURN n", func(err error) bool { return errors.Is(err, ErrUnsupported) }},
		// Two rows writing different values leave an order-dependent state.
		{"MATCH (a:A), (b:A) SET a.k = id(b)", func(err error) bool { return errors.Is(err, ErrOrderDependent) }},
		// So does a row that writes both, when another one writes the first of them.
		{"MATCH (a:A), (b:A) WHERE id(a) = 0 SET a.k = 1, b.k = 2", func(err error) bool { return errors.Is(err, ErrOrderDependent) }},
		{"MATCH (a:A), (b:A) WHERE id(a) = 1 SET a.k = 1, b.k = 2", func(err error) bool { return errors.Is(err, ErrOrderDependent) }},
		// The total of the integers decides, and not a step before the last (rmp #4166).
		{"MATCH (n:A) RETURN sum(9223372036854775807) AS s", func(err error) bool { var e *EvalError; return errors.As(err, &e) }},
		// DELETE of a node that keeps a relationship (DeleteConnectedNode).
		{"MATCH (n:B) DELETE n", func(err error) bool { var e *EvalError; return errors.As(err, &e) }},
		{"MATCH (n) WITH n RETURN n", func(err error) bool { return errors.Is(err, ErrUnsupported) }},
	}
	for _, tc := range errCases {
		m := fixture(t, three, rels)
		if _, err := Evaluate(m, mustParse(t, tc.q), nil); !tc.want(err) {
			t.Errorf("%s: error %v of the wrong class", tc.q, err)
		}
	}

	t.Run("RETURN after SET reads every row's write", func(t *testing.T) {
		m := fixture(t, three, rels)
		got, err := Evaluate(m, mustParse(t, "MATCH (a:A), (b:A) SET a.c = 7 RETURN a.c AS c"), nil)
		if err != nil {
			t.Fatal(err)
		}
		if rows := rendered(&got); !slices.Equal(rows, []string{"7", "7", "7", "7"}) {
			t.Fatalf("rows %q", rows)
		}
		v, _ := m.At(m.Version())
		for _, id := range []uint64{0, 1} {
			n, _ := v.Node(id)
			if c, ok := n.Props["c"].Int64(); !ok || c != 7 {
				t.Fatalf("node %d c = %v after commit", id, n.Props["c"])
			}
		}
	})

	t.Run("CREATE commits the created path and DETACH DELETE its relationships", func(t *testing.T) {
		m := fixture(t, three, rels)
		out, err := EvaluateOpts(m, mustParse(t, "CREATE (a:X {k: 1})-[:R {w: 2.5}]->(b:Y) RETURN id(a) AS i"), nil, EvalOptions[string]{})
		if err != nil {
			t.Fatal(err)
		}
		if len(out.NewNodes) != 2 || len(out.NewRels) != 1 || rendered(&out.Rows)[0] != "3" {
			t.Fatalf("outcome %+v rows %q", out, rendered(&out.Rows))
		}
		v, _ := m.At(m.Version())
		if v.Order() != 5 || v.Size() != 3 {
			t.Fatalf("after CREATE order %d size %d, want 5 and 3", v.Order(), v.Size())
		}
		if _, err := Evaluate(m, mustParse(t, "MATCH (n:A {k: 2}) DETACH DELETE n"), nil); err != nil {
			t.Fatal(err)
		}
		v, _ = m.At(m.Version())
		if v.Order() != 4 || v.Size() != 1 {
			t.Fatalf("after DETACH DELETE order %d size %d, want 4 and 1", v.Order(), v.Size())
		}
	})

	t.Run("MERGE matches or creates the whole pattern", func(t *testing.T) {
		m := fixture(t, three, rels)
		if _, err := Evaluate(m, mustParse(t, "MERGE (n:A {k: 1})"), nil); err != nil {
			t.Fatal(err)
		}
		if v, _ := m.At(m.Version()); v.Order() != 3 {
			t.Fatalf("MERGE of an existing node created one: order %d", v.Order())
		}
		if _, err := Evaluate(m, mustParse(t, "MERGE (n:A {k: 9})"), nil); err != nil {
			t.Fatal(err)
		}
		if v, _ := m.At(m.Version()); v.Order() != 4 {
			t.Fatalf("MERGE of a missing node created none: order %d", v.Order())
		}
	})

	t.Run("DryRun leaves the model unchanged", func(t *testing.T) {
		m := fixture(t, three, rels)
		ver := m.Version()
		if _, err := EvaluateOpts(m, mustParse(t, "MATCH (n) SET n.z = 1"), nil, EvalOptions[string]{DryRun: true}); err != nil {
			t.Fatal(err)
		}
		if m.Version() != ver {
			t.Fatalf("DryRun committed version %d", m.Version())
		}
	})
}

// TestEvaluateOrderTies checks tie groups and the rows a cut tie group admits.
func TestEvaluateOrderTies(t *testing.T) {
	testfw.Begin(t)
	nodes := []tNode{
		{props: map[string]value.PropertyValue{"k": iv(1), "l": value.ListValue([]value.PropertyValue{iv(1)})}},
		{props: map[string]value.PropertyValue{"k": iv(1), "l": value.ListValue([]value.PropertyValue{iv(2)})}},
		{props: map[string]value.PropertyValue{"k": iv(2), "l": value.ListValue([]value.PropertyValue{iv(3)})}},
	}
	m := fixture(t, nodes, nil)
	got, err := Evaluate(m, mustParse(t, "MATCH (n) RETURN n.k AS k, n.l AS l ORDER BY k LIMIT 1"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Ordered || len(got.Data) != 1 || len(got.Tail) != 2 || got.Head != nil {
		t.Fatalf("ordered %v data %q tail %d head %d", got.Ordered, rendered(&got), len(got.Tail), len(got.Head))
	}
	// Either row of the cut group is a correct engine answer, a row of
	// another group is not.
	for _, l := range []int64{1, 2} {
		if err := CompareRows(&got, []string{"k", "l"}, [][]any{{int64(1), []any{l}}}); err != nil {
			t.Errorf("row with l = [%d] rejected: %v", l, err)
		}
	}
	if err := CompareRows(&got, []string{"k", "l"}, [][]any{{int64(2), []any{int64(3)}}}); err == nil {
		t.Error("a row of the next tie group was accepted")
	}
}

// TestEvaluateOrderByAverage checks the order of rows sorted by a float average:
// two averages equal but for their rounding may come in either order, whatever
// key follows, in the order of the values the engine returns; averages further
// apart may not.
func TestEvaluateOrderByAverage(t *testing.T) {
	testfw.Begin(t)
	node := func(k int64, x float64) tNode {
		return tNode{props: map[string]value.PropertyValue{"k": iv(k), "x": value.Float64Value(x)}}
	}
	m := fixture(t, []tNode{node(1, 0.1), node(1, 0.1), node(1, 0.1), node(2, 0.1), node(3, 0.2)}, nil)
	tenth := 0.1
	three := (tenth + tenth + tenth) / 3 // the average of three tenths, one bit above 0.1
	if three == tenth {
		t.Fatal("the average of three tenths is exact: the case proves nothing")
	}
	k1, k2, k3 := []any{int64(1), three}, []any{int64(2), tenth}, []any{int64(3), 0.2}
	cases := []struct {
		name string
		by   string
		rows [][]any
		ok   bool
	}{
		{"rounding decides before the next key", "a, k", [][]any{k2, k1, k3}, true},
		{"equal averages leave the order to the next key", "a, k", [][]any{{int64(1), tenth}, k2, k3}, true},
		{"equal averages, next key reversed", "a, k", [][]any{k2, {int64(1), tenth}, k3}, false},
		{"rows against the engine's own averages", "a, k", [][]any{k1, k2, k3}, false},
		{"averages further apart reversed", "a, k", [][]any{k2, k3, k1}, false},
		{"larger average first", "a, k", [][]any{k3, k2, k1}, false},
		{"descending", "a DESC, k", [][]any{k3, k1, k2}, true},
		{"descending against the engine's own averages", "a DESC, k", [][]any{k3, k2, k1}, false},
		{"an exact key before the average", "k, a", [][]any{k1, k2, k3}, true},
		{"an exact key before the average reversed", "k, a", [][]any{k2, k1, k3}, false},
	}
	for _, tc := range cases {
		want, err := Evaluate(m, mustParse(t, "MATCH (n) RETURN n.k AS k, avg(n.x) AS a ORDER BY "+tc.by), nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := CompareRows(&want, []string{"k", "a"}, tc.rows); (err == nil) != tc.ok {
			t.Errorf("%s: accepted %v, want %v (%v)", tc.name, err == nil, tc.ok, err)
		}
	}
}

// TestTieGroups checks that a wide Approx groups the narrower rows it may pass.
func TestTieGroups(t *testing.T) {
	testfw.Begin(t)
	ap := func(v, tol float64) any { return Approx{V: v, Tol: tol} }
	for name, tc := range map[string]struct {
		keys [][]any
		want []int
	}{
		"exact":                     {[][]any{{int64(1)}, {1.0}, {int64(2)}, {nil}, {nil}}, []int{0, 0, 1, 2, 2}},
		"exact, next key":           {[][]any{{int64(1), int64(1)}, {int64(1), int64(2)}}, []int{0, 1}},
		"approx, next key":          {[][]any{{ap(1, .1), int64(1)}, {ap(1, .1), nil}}, []int{0, 0}},
		"approx beyond tolerance":   {[][]any{{ap(1, .1)}, {ap(1.3, .1)}, {nil}}, []int{0, 1, 2}},
		"wide reaches past narrow":  {[][]any{{ap(1, .5)}, {ap(1.2, 0)}, {ap(1.4, 0)}, {ap(2, 0)}}, []int{0, 0, 0, 1}},
		"exact key before approx":   {[][]any{{int64(1), ap(1, 9)}, {int64(2), ap(1, 9)}}, []int{0, 1}},
		"approx against an integer": {[][]any{{int64(1), nil}, {ap(1, .1), int64(0)}, {"x", nil}}, []int{0, 0, 1}},
	} {
		if got := tieGroups(tc.keys); !slices.Equal(got, tc.want) {
			t.Errorf("%s: groups %v, want %v", name, got, tc.want)
		}
	}
}

// TestCompareRows checks the comparison helpers on the defects the batteries
// must catch: a dropped, duplicated or altered row, a wrong order, and a float
// outside its tolerance.
func TestCompareRows(t *testing.T) {
	testfw.Begin(t)
	want := Rows{Columns: []string{"a", "b"}, Data: [][]any{{int64(1), "x"}, {int64(2), Approx{V: 1, Tol: 1e-9}}, {int64(2), Alt{int64(1), 1.0}}}}
	ok := [][]any{{int64(2), 1.0}, {int64(1), "x"}, {int64(2), 1.0 + 1e-12}}
	if err := CompareRows(&want, []string{"a", "b"}, ok); err != nil {
		t.Fatalf("a permutation within tolerance was rejected: %v", err)
	}
	bad := map[string][][]any{
		"dropped row":     ok[:2],
		"duplicated row":  {ok[0], ok[1], ok[1]},
		"altered row":     {{int64(2), 1.0}, {int64(1), "y"}, {int64(2), 1.0}},
		"float off":       {{int64(2), 1.0}, {int64(1), "x"}, {int64(2), 1.1}},
		"integer as text": {{int64(2), 1.0}, {"1", "x"}, {int64(2), 1.0}},
	}
	for name, got := range bad {
		if err := CompareRows(&want, []string{"a", "b"}, got); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if err := CompareRows(&want, []string{"a", "c"}, ok); err == nil {
		t.Error("a renamed column was accepted")
	}
	ordered := Rows{Columns: []string{"a"}, Data: [][]any{{int64(1)}, {int64(2)}}, Ordered: true, Ties: []int{0, 1}}
	if err := CompareRows(&ordered, []string{"a"}, [][]any{{int64(2)}, {int64(1)}}); err == nil {
		t.Error("a reversed total order was accepted")
	}
	unordered := Rows{Columns: []string{"l"}, Data: [][]any{{[]any{int64(1), int64(2)}}}, UnorderedList: []bool{true}}
	if err := CompareRows(&unordered, []string{"l"}, [][]any{{[]any{int64(2), int64(1)}}}); err != nil {
		t.Errorf("a collect() list in another order was rejected: %v", err)
	}
}

// TestMatchCreated checks the structural matching of created entities.
func TestMatchCreated(t *testing.T) {
	testfw.Begin(t)
	a := []CreatedNode{{ID: 100, Sig: "X"}, {ID: 101, Sig: "X"}}
	b := []CreatedNode{{ID: 7, Sig: "X"}, {ID: 8, Sig: "X"}}
	// a: 100 -> old 1, 101 -> old 2; b: 8 -> old 1, 7 -> old 2.
	ar := []CreatedRel{{ID: 50, Src: 100, Dst: 1, Sig: "T"}, {ID: 51, Src: 101, Dst: 2, Sig: "T"}}
	br := []CreatedRel{{ID: 9, Src: 8, Dst: 1, Sig: "T"}, {ID: 10, Src: 7, Dst: 2, Sig: "T"}}
	nm, rm, ok := MatchCreated(a, b, ar, br)
	if !ok || nm[100] != 8 || nm[101] != 7 || rm[50] != 9 || rm[51] != 10 {
		t.Fatalf("match %v %v %v", nm, rm, ok)
	}
	br[1].Dst = 3
	if _, _, ok := MatchCreated(a, b, ar, br); ok {
		t.Fatal("a relationship to another existing node was matched")
	}
}
