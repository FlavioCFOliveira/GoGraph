package cypher

// typed_constants_4218_test.go — a comparison of a stored property with constants copies no
// string (rmp #4217), and the scan below a filter decides it before anything is done for the
// node (rmp #4218).
//
// Layer: short.

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/nodeseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// seed4218 makes n nodes :S with the integers i and a, the strings s and t, and the same string
// in k, each with a relationship :R to it from the one node :Hub.
func seed4218(t *testing.T, e *Engine, n int) {
	t.Helper()
	for _, q := range []string{
		"CREATE INDEX FOR (n:S) ON (n.k)",
		fmt.Sprintf("UNWIND range(1, %d) AS i CREATE (:S {i: i, a: i %% 5, s: 'a string of some length ' + i, t: 'other ' + (i %% 3), k: 'same'})", n),
		"CREATE (:Hub) WITH count(*) AS c MATCH (h:Hub), (n:S) CREATE (h)-[:R]->(n)",
	} {
		if _, err := rows4171(t.Context(), e, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// TestScanRejectsInPlace_4218 counts what a rejected node costs: the read of the scan, which
// hands it to nobody, and no question for the name of a property.
func TestScanRejectsInPlace_4218(t *testing.T) {
	testfw.Begin(t)
	names := map[string]int64{}
	for _, n := range []int64{50, 500} {
		e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{DisableParallelScan: true})
		seed4218(t, e, int(n))
		c := countNodeReads(t, e)
		for _, tc := range []struct {
			q    string
			pass int64 // nodes that the scan lets through
		}{
			{"MATCH (n:S) WHERE n.i = 0 RETURN n", 0},
			{"MATCH (n:S) WHERE n.s = 'x' AND n.t = 'y' RETURN n", 0},
			{"MATCH (n:S) WHERE n.s STARTS WITH 'b' RETURN n", 0},
			{"MATCH (n:S) WHERE n.a IN [7, 8] RETURN n", 0},
			{"MATCH (n:S) WHERE n.none = 1 RETURN n", 0},
			{"MATCH (n:S) WHERE n.nosuchname = 1 RETURN n", 0},
			{"MATCH (n:S) WHERE n.a = 1 AND n:Hub RETURN n", n / 5},
			{"MATCH (n:S) WHERE 1 = n.a AND n.i > 0 RETURN n, n.t + '' AS t", n / 5},
			{"MATCH (n:S) WHERE n.a = 9 SET n.b = 1", 0},
			{"MATCH (n:S) WHERE n.a = 9 AND n.s <> 'x' DETACH DELETE n", 0},
		} {
			c.reset()
			if _, err := rows4171(t.Context(), e, tc.q); err != nil {
				t.Fatalf("%s: %v", tc.q, err)
			}
			rejected, others := c.rejected.Load(), c.whole.Load()-c.rejected.Load()
			if rejected != n-tc.pass || others != tc.pass || c.existence.Load() != 0 {
				t.Errorf("%d nodes, %s: %d rejected in the scan, %d read or handed on, %d asked for; %d pass",
					n, tc.q, rejected, others, c.existence.Load(), tc.pass)
			}
			got := c.names.Load()
			if first, ok := names[tc.q]; ok && got != first {
				t.Errorf("%s: %d names asked for with 50 nodes and %d with %d", tc.q, first, got, n)
			}
			names[tc.q] = got
		}
	}
}

// TestRejectedRowsAllocateNothing_4217 measures the objects that a statement allocates for each
// node that a comparison of strings rejects: none, for a node of a scan, of a seek and of an
// expansion, and for one that a statement which writes looks at.
func TestRejectedRowsAllocateNothing_4217(t *testing.T) {
	testfw.Begin(t)
	const few, many = 200, 1800
	var engines [2]*Engine
	for i, n := range []int{few, many} {
		engines[i] = NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{DisableParallelScan: true})
		seed4218(t, engines[i], n)
	}
	for _, q := range []string{
		"MATCH (n:S) WHERE n.s = 'x' RETURN n",
		"MATCH (n:S) WHERE n.s < 'A' AND n.t <> 'x' RETURN n",
		"MATCH (n:S) WHERE n.s STARTS WITH 'x' RETURN n",
		"MATCH (n:S) WHERE n.s IN ['x', 'y', 'z'] RETURN n",
		"MATCH (n:S) WHERE n.s >= 'x' RETURN n.i AS i", // by chunks
		"MATCH (n:S {k: 'same'}) WITH n WHERE n.s = 'x' RETURN n",
		"MATCH (:Hub)-[:R]->(n) WHERE n.s > 'x' RETURN n",
		"MATCH (:Hub)-[:R]->(n) WHERE n.s IN ['x', 'y'] RETURN n",
		"MATCH (n:S) WHERE n.s = 'x' AND n.t = 'y' SET n.b = 1",
	} {
		var allocs [2]float64
		for i, e := range engines {
			allocs[i] = testing.AllocsPerRun(20, func() {
				if rows, err := rows4171(t.Context(), e, q); err != nil || len(rows) != 0 {
					t.Fatalf("%s: %d rows (%v)", q, len(rows), err)
				}
			})
		}
		// Ids are boxed in blocks, and the buffer of a seek doubles: a part of an object for
		// each row at most.
		if perRow := (allocs[1] - allocs[0]) / (many - few); perRow > 0.1 {
			t.Errorf("%s: %.2f objects for each rejected row (%v)", q, perRow, allocs)
		}
	}
}

// TestCompareText_4217 compares the operators on bytes with those on strings.
func TestCompareText_4217(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	texts := []string{"", "a", "ab", "b", "a\x00", "\xff", "é", "ab" + strings.Repeat("c", 100)}
	for range testfw.AtLeast(r, 200) {
		a, b := texts[r.IntN(len(texts))], texts[r.IntN(len(texts))]
		if r.IntN(2) == 0 {
			b = a[:r.IntN(len(a)+1)]
		}
		for _, op := range []string{"<", "<=", ">", ">=", "=", "<>", startsWithOp} {
			o := storedOperand{text: []byte(a), isText: true}
			got, decided := o.compare(op, expr.StringValue(b))
			want, wantDecided := compareStoredScalar(op, lpg.ScalarOf(lpg.StringValue(a)), expr.StringValue(b))
			if got != want || decided != wantDecided {
				t.Fatalf("%q %s %q: %v, %v; want %v, %v", a, op, b, got, decided, want, wantDecided)
			}
			if _, decided := o.compare(op, expr.IntegerValue(1)); decided {
				t.Fatalf("a string %s an integer was decided", op)
			}
		}
	}
}

// TestCompareEntry_4217 compares the operators on stored entries with those on the values: each kind with
// constants of each kind, and values that lie in a chain.
func TestCompareEntry_4217(t *testing.T) {
	testfw.Begin(t)
	vals := []lpg.PropertyValue{
		lpg.Int64Value(0), lpg.Int64Value(7), lpg.Int64Value(-1 << 62), lpg.Float64Value(7), lpg.Float64Value(0.5), lpg.Float64Value(math.NaN()),
		lpg.StringValue(""), lpg.StringValue("a"), lpg.StringValue("ab"), lpg.BoolValue(true), lpg.BoolValue(false), lpg.BytesValue([]byte("a")),
		lpg.ListValue([]lpg.PropertyValue{lpg.Int64Value(7)}),
	}
	consts := []expr.Value{
		expr.IntegerValue(0), expr.IntegerValue(7), expr.FloatValue(7), expr.FloatValue(0.5), expr.FloatValue(math.NaN()),
		expr.StringValue(""), expr.StringValue("a"), expr.StringValue("ab"), expr.BoolValue(true), expr.BoolValue(false), expr.Null,
	}
	decided := 0
	for _, v := range vals {
		block, err := record.EncodeProps(t.Context(), nil, []record.Prop{{Key: 3, Value: v}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		e, found, err := record.FindProp(block, 3)
		if err != nil || !found {
			t.Fatalf("%v: found %t (%v)", v, found, err)
		}
		far := e
		far.OutOfLine, far.Data = true, nil
		for _, c := range consts {
			for _, op := range []string{"<", "<=", ">", ">=", "=", "<>", startsWithOp} {
				want, wantDecided := compareStoredScalar(op, lpg.ScalarOf(v), c)
				if got, ok, inline := compareEntry(op, &e, c); got != want || ok != wantDecided || !inline {
					t.Errorf("%v %s %v: %t, %t, inline %t; want %t, %t", v, op, c, got, ok, inline, want, wantDecided)
				}
				if wantDecided {
					decided++
				}
				// A value in a chain is never decided here, and is asked for when its kind is that of the constant.
				if got, ok, inline := compareEntry(op, &far, c); got || ok || inline == wantDecided {
					t.Errorf("%v in a chain %s %v: %t, %t, inline %t", v, op, c, got, ok, inline)
				}
			}
		}
	}
	if decided == 0 {
		t.Error("nothing was decided")
	}
}

// values4218 returns the node too, which keeps the filter over the scan row by row.
const values4218 = " RETURN n, n.i + 0 AS i, n.x AS x, n.y AS y"

// TestScanTestAgrees_4218 compares the rows of an engine whose scans decide with those of one
// whose filters see every node, over values of every kind, in statements that read and in the
// same transaction after a write.
func TestScanTestAgrees_4218(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{DisableParallelScan: true})
	values := []string{
		"null", "0", "1", "1.0", "0.5", "0.0/0.0", "'a'", "'ab'", "''", "true", "false", "[1]", "date('2020-01-01')",
		"9007199254740993", "9007199254740992.0", "'" + strings.Repeat("a", 9000) + "'", // the last out of line
	}
	constants := []string{"0", "1", "1.0", "0.5", "'a'", "'ab'", "''", "true", "false", "null", "9007199254740992", "date('2020-01-01')", "[1]"}
	pick := func(from []string) string { return from[r.IntN(len(from))] }
	var q strings.Builder
	q.WriteString("CREATE (:Other)")
	for i := range 60 {
		fmt.Fprintf(&q, ", (:V%s {i: %d, x: %s, y: %s})", []string{"", ":W"}[r.IntN(2)], i, pick(values), pick(values))
	}
	if _, err := rows4171(t.Context(), e, q.String()); err != nil {
		t.Fatal(err)
	}
	leaf := func() string {
		p := pick([]string{"n.x", "n.y", "n.nosuch"})
		switch r.IntN(6) {
		case 0:
			return fmt.Sprintf("%s IN [%s, %s]", p, pick(constants), pick(constants))
		case 1:
			return p + " STARTS WITH 'a'"
		case 2:
			return pick(constants) + " < " + p
		case 3:
			return pick([]string{"n:W", "n.x = n.y", "n.i > 20", "(n.x = 1 OR n.y = 'a')"})
		}
		return p + " " + pick([]string{"=", "<>", "<", "<=", ">", ">="}) + " " + pick(constants)
	}
	c := countNodeReads(t, e)
	rows, rejected := 0, int64(0)
	for range testfw.AtLeast(r, 150) {
		where := make([]string, 1+r.IntN(3))
		for i := range where {
			where[i] = leaf()
		}
		match := pick([]string{"MATCH (n:V)", "MATCH (n)", "MATCH (m:Other) MATCH (n:V)"}) + " WHERE " + strings.Join(where, " AND ")
		var got [2][]string
		for arm := range got {
			e.disableKeptNodesForTest = arm == 1
			c.reset()
			read, err := rows4171(t.Context(), e, match+values4218)
			if err != nil {
				t.Fatalf("%s: %v", match, err)
			}
			if arm == 0 {
				rejected += c.rejected.Load()
			} else if c.rejected.Load() != 0 {
				t.Fatalf("%s: the scan decided although a test forbids it", match)
			}
			tx, err := e.BeginTx(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			for _, q := range []string{
				"MATCH (n:V) WHERE n.i < 10 SET n.x = n.y, n.y = 'a'",
				match + " SET n.x = 1, n.z = 2" + values4218,
				match + values4218,
			} {
				rows, err := drain4171(tx.Exec(q, nil))
				if err != nil {
					t.Fatalf("%s: %v", q, err)
				}
				read = append(read, rows...)
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			got[arm] = read
		}
		if rows += len(got[0]); !slices.Equal(got[0], got[1]) {
			t.Fatalf("%s:\n in the scan   %v\n in the filter %v", match, got[0], got[1])
		}
	}
	e.disableKeptNodesForTest = false
	if rows < 100 || rejected < 100 {
		t.Errorf("%d rows, %d nodes rejected in the scan: the test shows little", rows, rejected)
	}
}

// TestScanTestAfterWrites_4218: a scan decides at the snapshot it began with. When the statement
// has written between, the filter sees the write, so the scan leaves every node to it.
func TestScanTestAfterWrites_4218(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	for _, tc := range []struct{ q, want string }{
		{"CREATE (:P {i: 1, a: 1}), (:P {i: 2, a: 2}), (:P {i: 3, a: 3})", "[]"},
		{"MATCH (n:P) WHERE n.a = 1 SET n.a = 2 WITH count(*) AS c MATCH (m:P) WHERE m.a = 2 RETURN m.i AS i", "[[expr.IntegerValue:1] [expr.IntegerValue:2]]"},
		{"MATCH (n:P), (m:P) WHERE n.a = 2 AND m.a = 3 SET n.a = 3 RETURN n.i AS i, m.i AS j", "[[expr.IntegerValue:1 expr.IntegerValue:3] [expr.IntegerValue:2 expr.IntegerValue:3]]"},
		{"UNWIND [1, 2] AS x MATCH (n:P) WHERE n.a = 3 SET n.a = 4 RETURN count(n) AS c", "[[expr.IntegerValue:6]]"},
		{"MATCH (n:P) WHERE n.a = 4 SET n.a = 5 RETURN n.a AS a", "[[expr.IntegerValue:5] [expr.IntegerValue:5] [expr.IntegerValue:5]]"},
		{"CREATE (:P {i: 4, fresh: 1}) WITH count(*) AS c MATCH (n:P) WHERE n.fresh = 1 RETURN n.i AS i", "[[expr.IntegerValue:4]]"},
	} {
		got, err := rows4171(t.Context(), e, tc.q)
		if err != nil || fmt.Sprint(got) != tc.want {
			t.Errorf("%s:\n got  %v (%v)\n want %s", tc.q, got, err, tc.want)
		}
	}
}

// TestScanTestLeavesDoubtToFilter_4218: the test rejects only what it is certain of.
func TestScanTestLeavesDoubtToFilter_4218(t *testing.T) {
	testfw.Begin(t)
	block := func(props ...record.Prop) []byte {
		b, err := record.EncodeProps(t.Context(), nil, props, nil)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	const a, b = 3, 7
	is := func(prop, op string, c expr.Value) typedPred {
		return typedPred{kind: typedPredCompare, prop: prop, op: op, cv: c}
	}
	both := typedPred{kind: typedPredAnd, kids: []typedPred{is("a", "=", expr.IntegerValue(1)), is("b", ">", expr.StringValue("k"))}}
	for _, tc := range []struct {
		name  string
		pred  typedPred
		props []byte
		toks  []uint32
		want  bool
	}{
		{"holds", both, block(record.Prop{Key: a, Value: value.Int64Value(1)}, record.Prop{Key: b, Value: value.StringValue("l")}), []uint32{a, b}, false},
		{"the first is false", both, block(record.Prop{Key: a, Value: value.Int64Value(2)}, record.Prop{Key: b, Value: value.StringValue("l")}), []uint32{a, b}, true},
		{"the second is false", both, block(record.Prop{Key: a, Value: value.Int64Value(1)}, record.Prop{Key: b, Value: value.StringValue("k")}), []uint32{a, b}, true},
		{"absent", both, block(record.Prop{Key: a, Value: value.Int64Value(1)}), []uint32{a, b}, true},
		{"no such name", both, block(record.Prop{Key: a, Value: value.Int64Value(1)}), []uint32{a, 0}, true},
		{"another kind", both, block(record.Prop{Key: a, Value: value.Float64Value(1)}, record.Prop{Key: b, Value: value.StringValue("k")}), []uint32{a, b}, false},
		{"a value read boxed", is("a", "=", expr.IntegerValue(1)), block(record.Prop{Key: a, Value: value.ListValue([]value.PropertyValue{value.Int64Value(1)})}), []uint32{a}, false},
		{"damage", is("b", "=", expr.IntegerValue(1)), []byte{0x80}, []uint32{b}, false},
	} {
		e := NewEngine(lpgtest.StringFloat64(t))
		snap := e.g.BeginRead()
		test := newScanTest(&rowTypedPredicate{tp: tc.pred, ps: pagedOf(e.g.ReadAt(snap))})
		if test == nil || len(test.Keys()) != len(tc.toks) {
			t.Fatalf("%s: no test of %d properties", tc.name, len(tc.toks))
		}
		if got := test.Rejects(&nodeseam.Version{Props: tc.props}, tc.toks); got != tc.want {
			t.Errorf("%s: rejected %v, want %v", tc.name, got, tc.want)
		}
		e.g.EndRead(snap)
	}
	// What may raise an error, or needs more than the node, keeps the whole filter above.
	for name, tp := range map[string]typedPred{
		"another column":          {kind: typedPredCompare, prop: "a", col: 1, op: "=", cv: expr.IntegerValue(1)},
		"a value of the row":      {kind: typedPredAnd, kids: []typedPred{is("a", "=", expr.IntegerValue(1)), {kind: typedPredRowDate, prop: "b"}}},
		"another property":        {kind: typedPredAnd, kids: []typedPred{is("a", "=", expr.IntegerValue(1)), {kind: typedPredPropCmp, prop: "b"}}},
		"a disjunction":           {kind: typedPredOr, kids: []typedPred{is("a", "=", expr.IntegerValue(1)), is("b", "=", expr.IntegerValue(1))}},
		"labels and nothing else": {kind: typedPredLabel, labels: []string{"L"}},
	} {
		if newScanTest(&rowTypedPredicate{tp: tp}) != nil {
			t.Errorf("%s: the scan was given a test", name)
		}
	}
}

// TestScanDecidesForFilter_4218: the filter believes the scan about a row once, when the comparisons
// are its whole predicate and the statement has not written since the scan began.
func TestScanDecidesForFilter_4218(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	snap := e.g.BeginRead()
	defer e.g.EndRead(snap)
	ps := pagedOf(e.g.ReadAt(snap))
	const a = 3
	props := func(v int64) *nodeseam.Version {
		b, err := record.EncodeProps(t.Context(), nil, []record.Prop{{Key: a, Value: value.Int64Value(v)}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return &nodeseam.Version{Props: b}
	}
	is := typedPred{kind: typedPredCompare, prop: "a", op: "=", cv: expr.IntegerValue(1)}
	labelled := typedPred{kind: typedPredAnd, kids: []typedPred{is, {kind: typedPredLabel, labels: []string{"L"}}}}
	src := &treeSource{PagedSource: ps}
	for _, tc := range []struct {
		name  string
		pred  typedPred
		reads *nodeReads
		value int64
		write bool
		want  bool
	}{
		{"holds", is, newNodeReads(ps, 1), 1, false, true},
		{"holds, counted source", is, newNodeReads(src, 1), 1, false, true},
		{"written since", is, newNodeReads(src, 1), 1, true, false},
		{"a label is left", labelled, newNodeReads(ps, 1), 1, false, false},
		{"rejected", is, newNodeReads(ps, 1), 2, false, false},
		{"unknown source", is, newNodeReads(&movingSource{PagedSource: ps}, 1), 1, false, false},
		{"no reads", is, nil, 1, false, false},
	} {
		test := newScanTest(&rowTypedPredicate{tp: tc.pred, ps: ps, reads: tc.reads})
		test.Keys()
		if rejected := test.Rejects(props(1), []uint32{a}); rejected {
			t.Fatalf("%s: rejected", tc.name)
		}
		test.decided()
		test.Rejects(props(tc.value), []uint32{a})
		if tc.write {
			src.uses.Add(1)
		}
		if got := test.decided(); got != tc.want {
			t.Errorf("%s: decided %v, want %v", tc.name, got, tc.want)
		}
		if test.decided() {
			t.Errorf("%s: decided for a second row", tc.name)
		}
	}
	if (*scanTest)(nil).decided() {
		t.Error("a filter without a test below it is decided")
	}
}

// TestConstSet_4215 compares the verdict of an IN over many constants, which come as a set, with
// that of the comparisons one after the other, and with the boxed evaluation of a statement.
func TestConstSet_4215(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	one := func(kinds int) expr.Value {
		n := r.IntN(12)
		switch r.IntN(kinds) {
		case 0:
			return expr.IntegerValue(n)
		case 1:
			return expr.StringValue(fmt.Sprint("s", n))
		case 2:
			return expr.FloatValue(n)
		}
		return expr.BoolValue(n%2 == 0)
	}
	e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{DisableParallelScan: true})
	const nodes = 40
	for i := range nodes {
		p := map[string]any{"i": i, "v": one(4)}
		if _, err := drain4171(e.RunAny(t.Context(), "CREATE (:C {i: $i, v: $v})", p)); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[triState]int{}
	for range testfw.AtLeast(r, 60) {
		kinds := 1 + r.IntN(4)
		list := make(expr.ListValue, manyConstants+r.IntN(10))
		for i := range list {
			list[i] = one(kinds)
		}
		if r.IntN(3) == 0 { // strings alone
			for i := range list {
				list[i] = expr.StringValue(fmt.Sprint("s", r.IntN(12)))
			}
		}
		slow := typedPred{kind: typedPredIn, vals: list}
		fast := typedPred{kind: typedPredIn, vals: list, set: newConstSet(list)}
		if fast.set == nil {
			t.Fatal("no set")
		}
		for range 20 {
			var o storedOperand
			switch v := one(4).(type) {
			case expr.IntegerValue:
				o.scalar = lpg.ScalarOf(lpg.Int64Value(int64(v)))
			case expr.StringValue:
				o.text, o.isText = []byte(v), true
			case expr.FloatValue:
				o.scalar = lpg.ScalarOf(lpg.Float64Value(float64(v)))
			case expr.BoolValue:
				o.scalar = lpg.ScalarOf(lpg.BoolValue(bool(v)))
			}
			want := slow.holdsFor(&o)
			if got := fast.holdsFor(&o); got != want {
				t.Fatalf("%+v IN %v: %v with the set, %v without", o, list, got, want)
			}
			seen[want]++
		}
		before := slices.Clone(list)
		params := map[string]expr.Value{"list": list}
		if r.IntN(8) == 0 {
			params["list"] = append(slices.Clone(list), expr.Null)
		}
		for _, tail := range []string{" RETURN n.i AS i", " WITH n ORDER BY n.i RETURN n.i AS i, n.v AS v", " AND n.i > 3 RETURN count(*) AS c"} {
			typed, err := drain4171(e.Run(t.Context(), "MATCH (n:C) WHERE n.v IN $list"+tail, params))
			if err != nil {
				t.Fatal(err)
			}
			boxed, err := drain4171(e.Run(t.Context(), "MATCH (n:C) WHERE coalesce(n.v) IN $list"+tail, params))
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(typed, boxed) {
				t.Fatalf("n.v IN %v%s:\n typed %v\n boxed %v", params["list"], tail, typed, boxed)
			}
		}
		if !slices.Equal(list, before) {
			t.Fatalf("the list of the caller has changed from %v to %v", before, list)
		}
	}
	if seen[triTrue] == 0 || seen[triFalse] == 0 || seen[triUndecided] == 0 {
		t.Errorf("the test shows little: %v", seen)
	}
}
