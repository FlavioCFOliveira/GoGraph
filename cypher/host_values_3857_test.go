package cypher_test

// host_values_3857_test.go — the values the engine hands to host code (rmp #3857):
// the arguments of a procedure, those of a user function, and the cells of a result.
// A row carries a node or a relationship as its id; host code must never see it.
//
// Layer: short.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/cypher/procs"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// hostShape describes v by what host code can read of it: the labels, type and
// properties of an entity, at any depth.
func hostShape(v expr.Value) string {
	switch t := v.(type) {
	case expr.NodeValue:
		labels := slices.Clone(t.Labels)
		slices.Sort(labels)
		return "(" + strings.Join(labels, ":") + hostShape(t.Properties) + ")"
	case expr.RelationshipValue:
		return "[" + t.Type + hostShape(t.Properties) + "]"
	case expr.PathValue:
		var b strings.Builder
		for i, n := range t.Nodes {
			b.WriteString(hostShape(n))
			if i < len(t.Relationships) {
				b.WriteString(hostShape(t.Relationships[i]))
			}
		}
		return "path " + b.String()
	case expr.ListValue:
		items := make([]string, len(t))
		for i, e := range t {
			items[i] = hostShape(e)
		}
		return "list " + strings.Join(items, ",")
	case expr.MapValue:
		var items []string
		for k, e := range t {
			items = append(items, k+"="+hostShape(e))
		}
		slices.Sort(items)
		return "{" + strings.Join(items, ",") + "}"
	case expr.IntegerValue, expr.FloatValue, expr.StringValue, expr.BoolValue:
		return v.Kind().String() + " " + v.String()
	default:
		if v == expr.Null {
			return "null"
		}
		return fmt.Sprintf("unexpected %T", v)
	}
}

// hostEngine returns an engine over the graph setup creates. Its procedures
// host.shape (any argument), host.node, host.rel, host.int and host.float (an
// argument of that kind) and its function toLower return the [hostShape] of what they
// receive. A user function must replace a built-in one: the analyser refuses a name it
// does not know.
func hostEngine(t *testing.T, setup string) *cypher.Engine {
	t.Helper()
	reg := funcs.NewRegistry()
	reg.Register("tolower", func(args []expr.Value) (expr.Value, error) {
		return expr.StringValue(hostShape(args[0])), nil
	})
	eng := cypher.NewEngineWithRegistry(lpgtest.StringFloat64(t), reg)
	t.Cleanup(func() {
		if err := eng.Close(); err != nil {
			t.Errorf("engine close: %v", err)
		}
	})
	for name, kind := range map[string]expr.Kind{
		"shape": expr.KindNull, "node": expr.KindNode, "rel": expr.KindRelationship,
		"int": expr.KindInteger, "float": expr.KindFloat,
	} {
		sig := procs.Signature{
			Namespace: []string{"host"}, Name: name,
			Inputs:     []expr.Kind{kind},
			InputNames: []string{"value"},
			Outputs:    []procs.NamedType{{Name: "v", Kind: expr.KindString}},
		}
		if err := eng.Procs().Register(sig, func(_ context.Context, args []expr.Value) ([][]expr.Value, error) {
			return [][]expr.Value{{expr.StringValue(hostShape(args[0]))}}, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := hostRows(eng.RunInTx(context.Background(), setup, nil)); err != nil {
		t.Fatal(err)
	}
	return eng
}

// hostRows drains res and returns the first cell of each row: a string as it is,
// anything else as its [hostShape].
func hostRows(res *cypher.Result, err error) (string, error) {
	if err != nil {
		return "", err
	}
	var rows []string
	for res.Next() {
		cell := res.ValueAt(0)
		if s, ok := cell.(expr.StringValue); ok {
			rows = append(rows, string(s))
			continue
		}
		rows = append(rows, hostShape(cell))
	}
	err = res.Err()
	if cerr := res.Close(); err == nil {
		err = cerr
	}
	slices.Sort(rows)
	return strings.Join(rows, " ; "), err
}

// hostCase is a value and what host code must see of it.
type hostCase struct{ match, value, want string }

const (
	hostA = "(A{k=Integer 1,s=String \"x\"})"
	hostB = "(B:C{k=Integer 2})"
	hostR = "[R{w=Integer 1,z=Integer 2}]"
	hostS = "[S{}]"
)

var hostCases = []hostCase{
	{"MATCH (n:A)", "n", hostA},
	{"MATCH (n:A) WITH n ORDER BY n.k LIMIT 1", "n", hostA},
	{"MATCH (n:A) WITH n, count(*) AS c", "n", hostA},
	{"MATCH (n:A) WITH collect(n) AS l UNWIND l AS n WITH n", "n", hostA},
	{"MATCH ()-[r:R]->()", "r", hostR},
	{"MATCH (:B)-[r:R]-()", "r", hostR},
	{"MATCH ()-[r:R]->() WITH r", "r", hostR},
	{"MATCH p = (:A)-->()", "p", "path " + hostA + hostR + hostB},
	{"MATCH p = (:A)-->() WITH p", "p", "path " + hostA + hostR + hostB},
	{"MATCH p = (:A)-[*1..1]->()-->()", "p", "path " + hostA + hostR + hostB + hostS + hostA},
	{"MATCH (:A)-[rs*2..2]->()", "rs", "list " + hostR + "," + hostS},
	{"MATCH (n:A) WITH collect(n) AS l", "l", "list " + hostA},
	{"MATCH (n:A)-[r]->(m)", "[n, r, {m: m}]", "list " + hostA + "," + hostR + ",{m=" + hostB + "}"},
	{"MATCH (n:A)", "{a: [n]}", "{a=list " + hostA + "}"},
	{"MATCH (n:A)", "[(n)-->(m) | m]", "list " + hostB},
	{"MATCH (n:A)", "CASE WHEN n.k = 1 THEN n END", hostA},
	{"MATCH (n:A) OPTIONAL MATCH (n)-[r:Q]->()", "r", "null"},
	{"MATCH (n:A)", "n.k", "Integer 1"},
	{"MATCH (n:A)", "n.k + 1", "Integer 2"},
	{"MATCH (n:A)", "$x", "Integer 7"},
	{"MATCH (n:A)", "count{ (n)-->() }", "Integer 1"},
}

func TestHostValues_3857(t *testing.T) {
	testfw.Begin(t).Parallel()
	const setup = "CREATE (a:A {k: 1, s: 'x'})-[:R {w: 1, z: 2}]->(b:B:C {k: 2}), (b)-[:S]->(a)"
	ctx := context.Background()
	params := map[string]expr.Value{"x": expr.IntegerValue(7)}
	for _, c := range hostCases {
		t.Run(c.match+" "+c.value, func(t *testing.T) {
			t.Parallel()
			eng := hostEngine(t, setup)
			check := func(how, got string, err error) {
				t.Helper()
				if err != nil || got != c.want {
					t.Errorf("%s: %s, error %v, want %s", how, got, err, c.want)
				}
			}
			procedure := " CALL host.shape(" + c.value + ") YIELD v RETURN v"
			for how, end := range map[string]string{
				"procedure": procedure,
				"function":  " RETURN toLower(" + c.value + ") AS v",
				"result":    " RETURN " + c.value + " AS v",
			} {
				got, err := hostRows(eng.Run(ctx, c.match+end, params))
				check(how+", read", got, err)
				got, err = hostRows(eng.RunInTx(ctx, c.match+end, params))
				check(how+", read in a write transaction", got, err)
				got, err = hostRows(eng.RunInTx(ctx, c.match+" CREATE (:Z) WITH *"+end, params))
				check(how+", after a write", got, err)
			}
			tx, err := eng.BeginTx(ctx)
			if err != nil {
				t.Fatal(err)
			}
			got, err := hostRows(tx.Exec(c.match+procedure, params))
			check("procedure, explicit transaction", got, err)
			if err := tx.Rollback(); err != nil {
				t.Error(err)
			}
		})
	}
}

// TestHostCalls_3857 covers where a CALL stands, what a write left in an argument, and
// the kinds a signature declares. An empty want means the error InvalidArgumentType.
func TestHostCalls_3857(t *testing.T) {
	testfw.Begin(t).Parallel()
	ctx := context.Background()
	const setup = "CREATE (:A {k: 1})-[:R {w: 1}]->(:B {k: 2})"
	params := map[string]expr.Value{"x": expr.IntegerValue(7), "value": expr.IntegerValue(7)}
	for _, c := range [][2]string{
		{"MATCH (n:A) CALL { WITH n CALL host.shape(n) YIELD v RETURN v } RETURN v", "(A{k=Integer 1})"},
		{"MATCH (n:A) RETURN COLLECT { CALL host.shape(n) YIELD v RETURN v } AS v", "list String \"(A{k=Integer 1})\""},
		{"MATCH (n:A) RETURN COUNT { CALL host.shape(n) YIELD v WHERE v STARTS WITH '(A{' RETURN v } AS v", "Integer 1"},
		{"MATCH (n:A) RETURN EXISTS { CALL host.shape(n) YIELD v WHERE v STARTS WITH '(A{' RETURN v } AS v", "Bool true"},
		{"MATCH (n:A) WHERE EXISTS { CALL host.shape(n) YIELD v WHERE v STARTS WITH '(A{' RETURN v } RETURN n.k", "Integer 1"},
		{"MATCH (n:A) SET n.k = 9 WITH n CALL host.shape(n) YIELD v RETURN v", "(A{k=Integer 9})"},
		{"MATCH ()-[r:R]->() SET r.w = 9 WITH r CALL host.shape(r) YIELD v RETURN v", "[R{w=Integer 9}]"},
		{"CREATE p = (:X)-[r:Y {q: 1}]->(:Z) WITH p, r CALL host.shape([p, r]) YIELD v RETURN v",
			"list path (X{})[Y{q=Integer 1}](Z{}),[Y{q=Integer 1}]"},
		{"MATCH (n:A) CALL host.shape(n) YIELD v CREATE (q:Q {v: v}) RETURN q.v", "(A{k=Integer 1})"},

		{"CALL host.shape(1 + 1)", "Integer 2"},
		{"CALL host.shape([1, 'a']) YIELD v", "list Integer 1,String \"a\""},
		{"CALL host.shape($x) YIELD v AS w", "Integer 7"},
		{"CALL host.int", "Integer 7"},
		{"CALL host.float", "Float 7"},

		{"MATCH (n:A) CALL host.node(n) YIELD v RETURN v", "(A{k=Integer 1})"},
		{"MATCH ()-[r:R]->() CALL host.rel(r) YIELD v RETURN v", "[R{w=Integer 1}]"},
		{"MATCH (n:A) CALL host.float(n.k) YIELD v RETURN v", "Float 1"},
		{"MATCH (n:A) CALL host.node(n.missing) YIELD v RETURN v", "null"},
		{"MATCH (n:A) CALL host.int(n) YIELD v RETURN v", ""},
		{"MATCH ()-[r:R]->() CALL host.node(r) YIELD v RETURN v", ""},
		{"MATCH (n:A) CALL host.node(n.k) YIELD v RETURN v", ""},
		{"CALL host.int([1])", ""},
		{"CALL host.node", ""},
	} {
		t.Run(c[0], func(t *testing.T) {
			t.Parallel()
			check := func(how, got string, err error) {
				t.Helper()
				if c[1] == "" {
					if err == nil || !strings.Contains(err.Error(), "InvalidArgumentType") {
						t.Errorf("%s: %s, error %v, want InvalidArgumentType", how, got, err)
					}
					return
				}
				if err != nil || got != c[1] {
					t.Errorf("%s: %s, error %v, want %s", how, got, err, c[1])
				}
			}
			eng := hostEngine(t, setup)
			if !strings.Contains(c[0], "SET") && !strings.Contains(c[0], "CREATE") {
				got, err := hostRows(eng.Run(ctx, c[0], params))
				check("read", got, err)
			}
			got, err := hostRows(eng.RunInTx(ctx, c[0], params))
			check("write transaction", got, err)
			eng = hostEngine(t, setup)
			tx, err := eng.BeginTx(ctx)
			if err != nil {
				t.Fatal(err)
			}
			got, err = hostRows(tx.Exec(c[0], params))
			check("explicit transaction", got, err)
			if err := tx.Rollback(); err != nil && c[1] != "" {
				t.Error(err)
			}
		})
	}
}
