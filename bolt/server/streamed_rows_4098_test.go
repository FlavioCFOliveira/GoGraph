package server_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// graph4098 makes four nodes, and relationships between them that lead to each node more
// than once.
const graph4098 = `CREATE (a:A {i: 1}), (b:A:B {i: 2}), (c:A {i: 3}), (d:B {i: 4}),
	(a)-[:R {j: 1}]->(b), (a)-[:R {j: 2}]->(b), (a)-[:S {j: 3}]->(a), (b)-[:R {j: 4}]->(c),
	(c)-[:S {j: 5}]->(b), (d)-[:R {j: 6}]->(a)`

// text4098 renders a value as the engine or the driver gives it, entities whole.
func text4098(v any) string {
	props := func(m map[string]string) string {
		keys := make([]string, 0, len(m))
		for k, v := range m {
			keys = append(keys, k+": "+v)
		}
		slices.Sort(keys)
		return "{" + strings.Join(keys, ", ") + "}"
	}
	exprProps := func(m map[string]expr.Value) string {
		out := map[string]string{}
		for k, v := range m {
			out[k] = text4098(v)
		}
		return props(out)
	}
	anyProps := func(m map[string]any) string {
		out := map[string]string{}
		for k, v := range m {
			out[k] = text4098(v)
		}
		return props(out)
	}
	labels := func(l []string) string { l = slices.Clone(l); slices.Sort(l); return strings.Join(l, ":") }
	switch x := v.(type) {
	case nil:
		return "null"
	case expr.IntegerValue:
		return fmt.Sprint(int64(x))
	case int64:
		return fmt.Sprint(x)
	case expr.StringValue:
		return fmt.Sprintf("%q", string(x))
	case string:
		return fmt.Sprintf("%q", x)
	case expr.NodeValue:
		return "(" + labels(x.Labels) + " " + exprProps(x.Properties) + ")"
	case neo4j.Node:
		return "(" + labels(x.Labels) + " " + anyProps(x.Props) + ")"
	case expr.RelationshipValue:
		return "[" + x.Type + " " + exprProps(x.Properties) + "]"
	case neo4j.Relationship:
		return "[" + x.Type + " " + anyProps(x.Props) + "]"
	case expr.MapValue:
		return exprProps(x)
	case map[string]any:
		return anyProps(x)
	case expr.ListValue:
		out := make([]string, len(x))
		for i := range x {
			out[i] = text4098(x[i])
		}
		return "[" + strings.Join(out, ", ") + "]"
	case []any:
		out := make([]string, len(x))
		for i := range x {
			out[i] = text4098(x[i])
		}
		return "[" + strings.Join(out, ", ") + "]"
	case expr.Value:
		if expr.IsNull(x) {
			return "null"
		}
	}
	return fmt.Sprintf("%T %v", v, v)
}

// branch4098 returns a statement with the columns a and b, over nodes n and m and
// relationships r of which many repeat.
func branch4098(r *rand.Rand) string {
	pick := func(of ...string) string { return testfw.Pick(r, of) }
	from := pick(
		"MATCH (n)-[r]->(m)",
		"MATCH (n:A)-[r:R]->(m)",
		"MATCH (m)<-[r]-(n)",
		"MATCH (n)-[r]-(m)",
		"MATCH (n:A) OPTIONAL MATCH (n)-[r:S]->(m)",
		"MATCH (n:A), (m:B), ()-[r:R]->() WHERE n.i = m.i",
		"MATCH (n:A)-[r]->(m) WITH n, r, m ORDER BY r.j DESC",
		"MATCH (n:A)-[r]->(m) WITH DISTINCT n, r, m",
		"MATCH (n)-[r]->(m) WITH n, r, m ORDER BY r.j LIMIT 4",
		"MATCH (n)-[r]->(m) WITH n, collect(r) AS rs, m UNWIND rs AS r",
		"UNWIND [1, 1, 2] AS i MATCH (n {i: i})-[r]->(m)",
	)
	item := func() string {
		return pick("n", "n", "m", "r", "r", "n.i", "r.j", "null", "1", "[n]", "[r, m]", "{k: n}", "type(r)",
			"CASE WHEN n.i = 1 THEN n END", "coalesce(m, n)", "count(*)", "collect(DISTINCT n.i)")
	}
	a, b := item(), item()
	s := from + " RETURN " + pick("", "", "DISTINCT ") + a + " AS a, " + b + " AS b"
	if r.IntN(5) == 0 {
		s += " ORDER BY " + pick("a", "b")
	}
	return s
}

// statement4098 returns a random reading statement.
func statement4098(r *rand.Rand) string {
	s := branch4098(r)
	if r.IntN(4) == 0 {
		return s
	}
	union := testfw.Pick(r, []string{" UNION ", " UNION ", " UNION ALL "})
	for range 1 + r.IntN(2) {
		s += union + branch4098(r)
	}
	if r.IntN(5) == 0 {
		s = "CALL { " + s + " } RETURN " + testfw.Pick(r, []string{"a, b", "DISTINCT a, b", "b, a"})
	}
	return s
}

// TestStreamedRowsAreThoseOfRun: a statement gives the same rows through Run, RunStreamed
// with boxed and with direct entities, RunInTx, and over Bolt with pages of 1 to 3 rows.
// UNION did not remove nodes and relationships that repeat when the result was streamed
// (rmp #4098).
func TestStreamedRowsAreThoseOfRun(t *testing.T) {
	env := testfw.Begin(t)
	ctx, r := t.Context(), env.Rand()
	eng := newEngine(t)
	drv, _ := newDriverForTest(t)
	drain := func(res *cypher.Result, err error) ([]string, error) {
		if err != nil {
			return nil, err
		}
		var rows []string
		for res.Next() {
			row := make([]string, len(res.Columns()))
			for i := range row {
				row[i] = text4098(res.ValueAt(i))
			}
			rows = append(rows, strings.Join(row, " | "))
		}
		return rows, errors.Join(res.Err(), res.Close())
	}
	overBolt := func(q string, page int) (rows []string, err error) {
		s := drv.NewSession(ctx, neo4j.SessionConfig{FetchSize: page})
		defer func() { err = errors.Join(err, s.Close(context.WithoutCancel(ctx))) }()
		res, err := s.Run(ctx, q, nil)
		if err != nil {
			return nil, err
		}
		for res.Next(ctx) {
			row := make([]string, len(res.Record().Values))
			for i, v := range res.Record().Values {
				row[i] = text4098(v)
			}
			rows = append(rows, strings.Join(row, " | "))
		}
		return rows, res.Err()
	}
	if _, err := drain(eng.RunInTx(ctx, graph4098, nil)); err != nil {
		t.Fatal(err)
	}
	if _, err := overBolt(graph4098, 1); err != nil {
		t.Fatal(err)
	}
	random := testfw.AtLeast(r, 60)
	statements := make([]string, 0, 6+random)
	statements = append(statements,
		"MATCH (n:A) RETURN n UNION MATCH (n:A) RETURN n",
		"MATCH (n)-[:R]->() RETURN n UNION MATCH (n:A) RETURN n",
		"MATCH (n)-[:R]->() RETURN 1 AS one, n UNION RETURN 1 AS one, null AS n",
		"MATCH ()-[r]->() RETURN r UNION MATCH ()<-[r]-() RETURN r",
		"MATCH (n)-[r]->() RETURN n, r UNION MATCH (n)-[r:R]->() RETURN n, r UNION MATCH (n)-[r:S]->() RETURN n, r",
		"MATCH (n:A) RETURN n UNION ALL MATCH (n:A) RETURN n",
	)
	for range random {
		statements = append(statements, statement4098(r))
	}
	unions, shrunk := 0, 0
	for _, q := range statements {
		want, err := drain(eng.Run(ctx, q, nil))
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		slices.Sort(want)
		if strings.Contains(q, " UNION ") && !strings.Contains(q, " UNION ALL ") {
			unions++
			if all, err := drain(eng.Run(ctx, strings.ReplaceAll(q, " UNION ", " UNION ALL "), nil)); err == nil && len(all) > len(want) {
				shrunk++
			}
		}
		for _, route := range []struct {
			name string
			rows func() ([]string, error)
		}{
			{"RunStreamed", func() ([]string, error) { return drain(eng.RunStreamed(ctx, q, nil)) }},
			{"RunStreamed with direct entities", func() ([]string, error) {
				res, err := eng.RunStreamed(ctx, q, nil)
				if err == nil {
					res.ReadEntitiesDirectly()
				}
				return drain(res, err)
			}},
			{"RunInTx", func() ([]string, error) { return drain(eng.RunInTx(ctx, q, nil)) }},
			{"Bolt", func() ([]string, error) { return overBolt(q, 1+r.IntN(3)) }},
		} {
			got, err := route.rows()
			if err != nil {
				t.Fatalf("%s: %s: %v", route.name, q, err)
			}
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Errorf("%s\n%s: %d rows\n  %s\nRun: %d rows\n  %s", q, route.name,
					len(got), strings.Join(got, "\n  "), len(want), strings.Join(want, "\n  "))
			}
		}
	}
	if shrunk < 10 {
		t.Errorf("only %d of %d UNIONs had something to remove", shrunk, unions)
	}
}
