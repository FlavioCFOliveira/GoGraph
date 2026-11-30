package cypher_test

// map_key_punctuation_3180_test.go — rmp #3180, engine round trip.
//
// The write operators used to re-read their property maps from
// MapLiteral.String() text, splitting it at top-level commas and at the first
// colon of each item and trimming the key. A key containing ':' or ',', or
// with a leading or trailing space, was dropped, split or trimmed. The
// operators now take the parsed map. This test writes such keys through every
// write clause — CREATE and MERGE of nodes and relationships, SET = and
// SET += — with literal values, with $param values, and with an unused
// parameter (the WithParams path), and reads every key and value back.

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// punctKeys3180 are the decoded keys under test, each paired with the value
// the test stores under it.
var punctKeys3180 = []struct {
	key   string
	value int64
}{
	{"x:y", 1},
	{"a,b", 2},
	{" lead", 3},
	{"trail ", 4},
	{"p, q: r", 5},
	{"a: null, b", 6},
}

// punctMap3180 renders the test map as Cypher source. When params is true each
// value is the parameter $v<i> instead of a literal.
func punctMap3180(params bool) string {
	var b strings.Builder
	b.WriteByte('{')
	for i, kv := range punctKeys3180 {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString("`" + kv.key + "`: ")
		if params {
			b.WriteString("$v" + strconv.Itoa(i))
		} else {
			b.WriteString(strconv.FormatInt(kv.value, 10))
		}
	}
	b.WriteByte('}')
	return b.String()
}

// punctWant3180 is the property map every case must read back.
func punctWant3180() expr.MapValue {
	m := make(expr.MapValue, len(punctKeys3180))
	for _, kv := range punctKeys3180 {
		m[kv.key] = expr.IntegerValue(kv.value)
	}
	return m
}

// punctParams3180 binds $v<i> to the i-th value, plus an unused parameter.
func punctParams3180() map[string]expr.Value {
	p := map[string]expr.Value{"unused": expr.IntegerValue(0)}
	for i, kv := range punctKeys3180 {
		p["v"+strconv.Itoa(i)] = expr.IntegerValue(kv.value)
	}
	return p
}

func TestMapKeyPunctuationSurvivesWriteClauses(t *testing.T) {
	t.Parallel()
	cases := []struct{ name, setup, query string }{
		{"CREATE node", "", "CREATE (n:N %s) RETURN properties(n)"},
		{"CREATE relationship", "", "CREATE ()-[r:R %s]->() RETURN properties(r)"},
		{"MERGE node", "", "MERGE (n:N %s) RETURN properties(n)"},
		{"MERGE relationship between bound nodes", "", "CREATE (a), (b) MERGE (a)-[r:R %s]->(b) RETURN properties(r)"},
		{"MERGE pattern node", "", "MERGE (n:A %s)-[:R]->(:B) RETURN properties(n)"},
		{"MERGE pattern relationship", "", "MERGE (:A)-[r:R %s]->(:B) RETURN properties(r)"},
		{"SET =", "CREATE (:N {old: 1})", "MATCH (n:N) SET n = %s RETURN properties(n)"},
		{"SET +=", "CREATE (:N)", "MATCH (n:N) SET n += %s RETURN properties(n)"},
		{"SET = on a relationship", "CREATE ()-[:R {old: 1}]->()", "MATCH ()-[r:R]->() SET r = %s RETURN properties(r)"},
	}
	modes := []struct {
		name        string
		paramValues bool
		bindParams  bool
	}{
		{name: "literal values"},
		{name: "literal values/with params", bindParams: true},
		{name: "param values", paramValues: true, bindParams: true},
	}
	want := punctWant3180()
	for _, tc := range cases {
		for _, mode := range modes {
			t.Run(tc.name+"/"+mode.name, func(t *testing.T) {
				t.Parallel()
				eng := cypher.NewEngine(lpg.New[string, float64](adjlist.Config{}))
				if tc.setup != "" {
					runEscaped(t, eng, tc.setup)
				}
				var params map[string]expr.Value
				if mode.bindParams {
					params = punctParams3180()
				}
				q := strings.Replace(tc.query, "%s", punctMap3180(mode.paramValues), 1)
				rows := runWithParams3179(t, eng, q, params)
				if len(rows) != 1 {
					t.Fatalf("%s: rows = %d, want 1", q, len(rows))
				}
				got, ok := rows[0].(expr.MapValue)
				if !ok {
					t.Fatalf("%s: got %T (%v), want a map", q, rows[0], rows[0])
				}
				if !maps.EqualFunc(got, want, expr.Equivalent) {
					t.Errorf("%s:\nproperties = %v\nwant         %v", q, got, want)
				}
			})
		}
	}

	// A whole-map parameter carries the keys as map keys, not text; it must
	// store them identically.
	t.Run("CREATE node from a whole-map parameter", func(t *testing.T) {
		t.Parallel()
		eng := cypher.NewEngine(lpg.New[string, float64](adjlist.Config{}))
		rows := runWithParams3179(t, eng, "CREATE (n:N $props) RETURN properties(n)",
			map[string]expr.Value{"props": want})
		if got := rows[0].(expr.MapValue); !maps.EqualFunc(got, want, expr.Equivalent) {
			t.Errorf("properties = %v, want %v", got, want)
		}
	})

	// MERGE must search on the exact key: a node carrying the same key with a
	// different value is not a match, so a second node is created.
	t.Run("MERGE node searches on the exact key", func(t *testing.T) {
		t.Parallel()
		eng := cypher.NewEngine(lpg.New[string, float64](adjlist.Config{}))
		runEscaped(t, eng, "CREATE (:N {`x:y`: 2, `a,b`: 2})")
		runEscaped(t, eng, "MERGE (:N {`x:y`: 1, `a,b`: 2})")
		runEscaped(t, eng, "MERGE (:N {`x:y`: 1, `a,b`: 2})")
		rows := runWithParams3179(t, eng, "MATCH (n:N) RETURN n.`x:y` ORDER BY n.`x:y`", nil)
		got := make([]int64, 0, len(rows))
		for _, r := range rows {
			got = append(got, int64(r.(expr.IntegerValue)))
		}
		if !slices.Equal(got, []int64{1, 2}) {
			t.Errorf("n.`x:y` per node = %v, want [1 2] (one match, one create)", got)
		}
	})

	// SET += with a null value removes the exact punctuated key.
	t.Run("SET += null removes the exact key", func(t *testing.T) {
		t.Parallel()
		eng := cypher.NewEngine(lpg.New[string, float64](adjlist.Config{}))
		runEscaped(t, eng, "CREATE (:N {`x:y`: 1, x: 2, `a,b`: 3, a: 4})")
		rows := runWithParams3179(t, eng, "MATCH (n:N) SET n += {`x:y`: null, `a,b`: null} RETURN keys(n)", nil)
		if got := stringsOf(t, rows[0]); !slices.Equal(got, []string{"a", "x"}) {
			t.Errorf("keys = %q, want [a x]", got)
		}
	})

	// A key whose text looks like a null entry is not a null literal: MERGE
	// must not raise MergeReadOwnWrites for it.
	t.Run("MERGE key that reads like a null entry", func(t *testing.T) {
		t.Parallel()
		eng := cypher.NewEngine(lpg.New[string, float64](adjlist.Config{}))
		for _, q := range []string{
			"MERGE (n:N {`a: null, b`: 1}) RETURN n",
			"CREATE (a), (b) MERGE (a)-[r:R {`a: null, b`: 1}]->(b) RETURN r",
			"MERGE (:A)-[r:R {`a: null, b`: 1}]->(:B) RETURN r",
		} {
			if rows := runWithParams3179(t, eng, q, nil); len(rows) != 1 {
				t.Errorf("%s: rows = %d, want 1", q, len(rows))
			}
		}
	})

	// A real null literal still raises MergeReadOwnWrites on every MERGE path.
	t.Run("MERGE null literal still rejected", func(t *testing.T) {
		t.Parallel()
		eng := cypher.NewEngine(lpg.New[string, float64](adjlist.Config{}))
		for _, q := range []string{
			"MERGE (n:N {`x:y`: null}) RETURN n",
			"CREATE (a), (b) MERGE (a)-[r:R {`x:y`: null}]->(b) RETURN r",
			"MERGE (:A {`x:y`: null})-[:R]->(:B)",
			"MERGE (:A)-[r:R {`x:y`: null}]->(:B) RETURN r",
		} {
			res, err := eng.RunInTx(context.Background(), q, nil)
			if err == nil {
				for res.Next() {
				}
				err = res.Err()
				_ = res.Close() // the error under test is err
			}
			if err == nil || !strings.Contains(err.Error(), "MergeReadOwnWrites") {
				t.Errorf("%s: err = %v, want MergeReadOwnWrites", q, err)
			}
		}
	})
}
