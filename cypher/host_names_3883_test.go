package cypher_test

import (
	"fmt"
	"hash/fnv"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// builtinNames are the functions the engine gives a meaning to by name somewhere: a
// planner pass, a type rule, a fused operator or a per-statement function.
var builtinNames = []string{
	"count", "sum", "avg", "min", "max", "collect", "stdev", "stdevp", "percentileCont", "percentileDisc",
	"id", "elementId", "timestamp", "isNaN", "size", "length", "type", "startNode", "endNode", "head", "last", "tail",
	"range", "labels", "keys", "properties", "nodes", "relationships", "coalesce", "nullIf",
	"abs", "ceil", "floor", "round", "sign", "sqrt", "rand", "pi",
	"toString", "toInteger", "toFloat", "toBoolean", "toStringList", "randomUUID",
	"toLower", "toUpper", "trim", "left", "right", "substring", "replace", "reverse", "split",
	"reduce", "extract", "filter", "any", "all", "none", "single", "isEmpty", "exists",
	"date", "datetime", "localdatetime", "time", "localtime", "duration",
}

// replacingRegistry gives every name of builtinNames, and the same name in the
// namespace host, one function whose value depends on the whole of its arguments.
type replacingRegistry struct {
	result func(h int64) expr.Value
	pure   bool
}

func (r replacingRegistry) Resolve(name string) (expr.BuiltinFn, bool) {
	bare := strings.TrimPrefix(name, "host.")
	if !slices.ContainsFunc(builtinNames, func(n string) bool { return strings.EqualFold(n, bare) }) {
		return funcs.DefaultRegistry.Resolve(name)
	}
	return func(args []expr.Value) (expr.Value, error) {
		h := fnv.New32a()
		_, _ = h.Write([]byte(bare)) // a hash.Hash never returns an error
		for _, a := range args {
			_, _ = h.Write([]byte(wholeValue(a)))
		}
		return r.result(int64(h.Sum32() % 1000)), nil
	}, true
}

func (r replacingRegistry) IsPure(string) bool { return r.pure }

// wholeValue writes v with every property and label of its nodes and relationships.
func wholeValue(v expr.Value) string {
	list := func(vs []expr.Value) string {
		out := "["
		for _, e := range vs {
			out += wholeValue(e) + ","
		}
		return out + "]"
	}
	fields := func(m expr.MapValue) string {
		out := "{"
		for _, k := range slices.Sorted(maps.Keys(m)) {
			out += k + ":" + wholeValue(m[k]) + ","
		}
		return out + "}"
	}
	switch v := v.(type) {
	case expr.NodeValue:
		return fmt.Sprintf("(%d %v %s)", v.ID, slices.Sorted(slices.Values(v.Labels)), fields(v.Properties))
	case expr.RelationshipValue:
		return fmt.Sprintf("[%d %d %s %s]", v.StartID, v.EndID, v.Type, fields(v.Properties))
	case expr.PathValue:
		out := "<"
		for _, n := range v.Nodes {
			out += wholeValue(n)
		}
		for _, r := range v.Relationships {
			out += wholeValue(r)
		}
		return out + ">"
	case expr.ListValue:
		return list(v)
	case expr.MapValue:
		return fields(v)
	case nil:
		return "nil"
	}
	return fmt.Sprintf("%T %v", v, v)
}

// hostCallStatements call the function # in every place that a pass looks for one.
var hostCallStatements = []string{
	"MATCH (n) RETURN #(n) AS x ORDER BY x",
	"MATCH (n) WITH #(n) AS x RETURN x ORDER BY x",
	"MATCH (n) WITH n, #(n) AS x WHERE x > 300 RETURN n.k AS k ORDER BY k",
	"MATCH (n) WHERE #(n) > 300 RETURN n.k AS k ORDER BY k",
	"MATCH (n) RETURN n.k AS k ORDER BY #(n), k",
	"MATCH (n) RETURN #(DISTINCT n) AS x ORDER BY x",
	"MATCH (n) RETURN DISTINCT #(n.k) AS x ORDER BY x",
	"MATCH (n) RETURN #(n) AS g, count(*) AS c ORDER BY g",
	"MATCH (n) RETURN sum(#(n)) AS x",
	"MATCH (n) RETURN #(n.k) AS x ORDER BY x",
	"MATCH (n) WHERE #(n.k) > 300 RETURN n.k AS k ORDER BY k",
	"MATCH (n) WHERE #(n.none) IS NOT NULL RETURN count(*) AS c",
	"MATCH (n) RETURN #([(n)-->() | 1]) AS x ORDER BY x",
	"MATCH (n) UNWIND [#([(n)-->() | 1])] AS x RETURN x ORDER BY x",
	"MATCH (n) WHERE #((n)-->()) > 300 RETURN count(*) AS c",
	"MATCH ()-[r]->() RETURN #(r) AS x ORDER BY x",
	"MATCH ()-[r]->() WHERE #(r) > 300 RETURN count(*) AS c",
	"MATCH ()-[r]->() RETURN r.w AS w ORDER BY #(r), w",
	"MATCH (a) OPTIONAL MATCH (a)-[r:R]->() RETURN #(r) AS x ORDER BY x",
	"MATCH p = ()-->() RETURN #(p) AS x ORDER BY x",
	"MATCH p = ()-[*1..2]->() RETURN #(p) AS x ORDER BY x",
	"MATCH p = ()-[*1..2]->() WHERE #(p) > 300 RETURN count(*) AS c",
	"MATCH ()-[r*1..2]->() RETURN #(r) AS x ORDER BY x",
	"MATCH (n:I) WITH n ORDER BY n.k WITH collect(n) AS l RETURN #(l) AS x",
	"MATCH (a), (b) WHERE #(a) < #(b) RETURN count(*) AS c",
	"MATCH (a), (b) WHERE #(a) = #(b) RETURN count(*) AS c",
	"MATCH (a)-[r]->(b) WHERE #(a) <> #(b) RETURN #(a, b) AS x ORDER BY x",
	"MATCH (a), (b) RETURN a.k AS k, b.k AS j ORDER BY #(a), #(b), k, j LIMIT 3",
	"MATCH p = shortestPath((a:A)-[*..3]->(b:B)) WHERE all(x IN #(p) WHERE x > 300) RETURN 1 AS x",
	"MATCH p = shortestPath((a:A)-[*..3]->(b:B)) WHERE all(x IN [a, b] WHERE #(x) > 300) RETURN 1 AS x",
	"MATCH (a:I) WHERE a.k = #(1) % 4 RETURN a.k AS k",
	"MATCH (a:I {k: #('x') % 4}) RETURN a.k AS k",
	"MATCH (a:I) WHERE a.k > #(1) % 4 RETURN count(*) AS c",
	"RETURN #() AS x",
	"RETURN #(1, 2) AS x",
	"RETURN #('2020-01-01') AS x",
	"RETURN #({months: 1}) AS x",
	"RETURN #({timezone: 'UTC'}) AS x",
	"RETURN #([1, 2]) AS x",
	"RETURN #([y IN [1, 2] | y > 1]) AS x",
	"RETURN #(0, [y IN [1, 2] | y]) AS x",
	"RETURN #([1]) + 1 AS x",
	"RETURN #([1]).k AS x",
	"RETURN #('a')[0] AS x",
	"RETURN NOT #('a') = 1 AS x",
	"WITH #('a') AS m RETURN m.k AS x",
	"UNWIND #('a') AS x RETURN x",
	"UNWIND [#(1), #(2)] AS x RETURN x",
	"RETURN [y IN [1, 2] | #(y)] AS x",
	"UNWIND [1, 2] AS i RETURN i + #(i) AS x ORDER BY #(i), x",
	"UNWIND [1, 2] AS i RETURN i AS k ORDER BY #(i)",
	"WITH 1 AS i WHERE #(i) > 0 RETURN i",
	"RETURN COUNT { MATCH (n) WHERE #(n) > 300 } AS x",
	"CREATE (m:M {d: #('2020-01-01')}) WITH m, m.d AS x DELETE m RETURN x",
	"CREATE (m:M {d: #('no date')}) WITH m, m.d AS x DELETE m RETURN x",
	"MERGE (m:M {d: #('2020-01-01')}) WITH m, m.d AS x DELETE m RETURN x",
	"MERGE (m:M {d: #('2020-01-01')})-[r:T {d: #('2020-01-01')}]->(o:M) WITH m, r, o, [m.d, r.d] AS x DELETE m, r, o RETURN x",
	"MATCH (a:A) SET a.z = #('2020-01-01') WITH a, a.z AS x REMOVE a.z RETURN x",
	"MATCH (a:A) SET a += {z: #('2020-01-01')} WITH a, a.z AS x REMOVE a.z RETURN x",
	"MATCH (a:A) SET a.z = 5 WITH a, #(a) AS x REMOVE a.z RETURN x",
	"MATCH (n:I) SET n.z = n.k WITH n, #(n) AS x REMOVE n.z RETURN x ORDER BY x",
	"MATCH (a:A)-[r]->(b) SET r.z = 5 WITH r, #(r) AS x REMOVE r.z RETURN x",
	"MATCH (a), (b) SET a:Z WITH a, #(b) AS x REMOVE a:Z RETURN count(*) AS c, x",
}

// A registry that replaces a built-in function is honoured wherever the name stands:
// the call gives what the same function gives under a name no pass knows (rmp #3883).
func TestHostFunctionWithBuiltinName_3883(t *testing.T) {
	testfw.Begin(t).Parallel()
	for _, c := range []struct {
		name string
		reg  replacingRegistry
	}{
		{"integer", replacingRegistry{result: func(h int64) expr.Value { return expr.IntegerValue(h) }}},
		{"pure integer", replacingRegistry{pure: true, result: func(h int64) expr.Value { return expr.IntegerValue(h) }}},
		{"map", replacingRegistry{result: func(h int64) expr.Value { return expr.MapValue{"k": expr.IntegerValue(h)} }}},
		{"list", replacingRegistry{result: func(h int64) expr.Value {
			return expr.ListValue{expr.IntegerValue(h), expr.IntegerValue(h + 301)}
		}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			eng := cypher.NewEngineWithRegistry(lpgtest.StringFloat64(t), c.reg)
			mustRun3040(t, eng, "CREATE (a:A {k: 1, j: 'a'})-[:R {w: 1, v: 'r'}]->(b:B {k: 2, j: 'b'})-[:S {w: 2}]->(a), (:I {k: 1}), (:I {k: 2}), (:I {k: 3})")
			mustRun3040(t, eng, "CREATE INDEX FOR (n:I) ON (n.k)")
			run := func(q string) (string, bool) {
				cols, rows, err := run3040(t, eng, q)
				if err != nil {
					return "", false
				}
				out := strings.Join(cols, "|")
				for _, row := range rows {
					out += "\n"
					for _, col := range cols {
						out += wholeValue(row[col]) + "|"
					}
				}
				return out, true
			}
			for _, q := range hostCallStatements {
				accepted := 0
				for _, name := range builtinNames {
					got, ok := run(strings.ReplaceAll(q, "#(", name+"("))
					want, wantOK := run(strings.ReplaceAll(q, "#(", "host."+name+"("))
					if got != want || ok != wantOK {
						t.Errorf("%s with %s: got %q (accepted: %v), want %q (accepted: %v)", q, name, got, ok, want, wantOK)
					}
					if ok {
						accepted++
					}
				}
				if c.name == "integer" && accepted == 0 && !strings.Contains(q, ").k") && !strings.Contains(q, "m.k") && !strings.Contains(q, "[0]") && !strings.Contains(q, "IN #") {
					t.Errorf("%s: no function was accepted, so nothing was compared", q)
				}
			}
		})
	}
}

// The calls the planner writes itself are of the built-in functions.
func TestInternalCallsIgnoreHostFunctions_3883(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := cypher.NewEngineWithRegistry(lpgtest.StringFloat64(t), replacingRegistry{result: func(int64) expr.Value { return expr.IntegerValue(5) }})
	mustRun3040(t, eng, "CREATE (:A {k: 1})-[:R {w: 1}]->(:B {k: 2})-[:R {w: 1}]->(:C {k: 3}), (:B {k: 4})-[:R {w: 1}]->(:C {k: 5})")
	for _, c := range []struct{ query, want string }{
		{"MATCH (a:A)-[:R]->(b:B)-[:R]->(c:C) USING JOIN ON b RETURN c.k AS x", "3"},
		{"MATCH p = shortestPath((a:A)-[*..3 {w: 1}]->(c:C)) RETURN c.k AS x", "3"},
	} {
		if got := singleValue3040(t, eng, c.query, "x"); got.String() != c.want {
			t.Errorf("%s = %s, want %s", c.query, got, c.want)
		}
	}
}

// The forms of the language that look like calls keep their meaning.
func TestFormsAreNotHostFunctions_3883(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := cypher.NewEngineWithRegistry(lpgtest.StringFloat64(t), replacingRegistry{result: func(int64) expr.Value { return expr.IntegerValue(5) }})
	mustRun3040(t, eng, droppedGraph)
	for _, c := range []struct{ query, want string }{
		{"MATCH (n) RETURN count(*) AS x", "2"},
		{"RETURN all(y IN [1, 2] WHERE y > 0) AS x", "true"},
		{"RETURN any(y IN [1, 2] WHERE y > 2) AS x", "false"},
		{"RETURN none(y IN [1, 2] WHERE y > 2) AS x", "true"},
		{"RETURN single(y IN [1, 2] WHERE y > 1) AS x", "true"},
		{"RETURN reduce(s = 0, y IN [1, 2] | s + y) AS x", "3"},
		{"MATCH (n:A) RETURN EXISTS { (n)-->() } AS x", "true"},
		{"MATCH (n:A) RETURN COUNT { (n)-->() } AS x", "1"},
	} {
		if got := singleValue3040(t, eng, c.query, "x"); got.String() != c.want {
			t.Errorf("%s = %s, want %s", c.query, got, c.want)
		}
	}
}
