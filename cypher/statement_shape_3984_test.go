package cypher_test

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/subproc"
)

// statementShape is one way a statement grows without nesting brackets: text returns
// the statement with n repetitions of the part that repeats.
type statementShape struct {
	name string
	text func(n int) string
	most int // the most repetitions the tests use, when time bounds them, or 0
}

// repeated is the shape prefix + part×n + suffix.
func repeated(name, prefix, part, suffix string) statementShape {
	return statementShape{name: name, text: func(n int) string { return prefix + strings.Repeat(part, n) + suffix }}
}

// numbered is [repeated] for a part that needs a new name each time: every # in part is
// the number of the repetition.
func numbered(name, prefix, part, suffix string) statementShape {
	return statementShape{name: name, text: func(n int) string {
		var b strings.Builder
		b.WriteString(prefix)
		for i := range n {
			b.WriteString(strings.ReplaceAll(part, "#", strconv.Itoa(i)))
		}
		b.WriteString(suffix)
		return b.String()
	}}
}

// nestValue and nestMap nest the value of the clause before them 20 levels deeper.
var (
	nestValue = "WITH " + strings.Repeat("[", 20) + "a" + strings.Repeat("]", 20) + " AS a "
	nestMap   = "WITH " + strings.Repeat("{k:", 20) + "a" + strings.Repeat("}", 20) + " AS a "
)

// statementShapes is every kind of part the grammar lets a statement repeat or chain.
// A new repeating or recursive rule of CypherParser.g4 gets an entry here.
var statementShapes = []statementShape{
	// Postfix, prefix and infix chains of one expression.
	repeated("property chain", "WITH {b:1} AS a RETURN a", ".b", " AS x"),
	repeated("subscript chain", "WITH [1] AS a RETURN a", "[0]", " AS x"),
	repeated("slice chain", "WITH [1] AS a RETURN a", "[0..1]", " AS x"),
	repeated("subscript and property chain", "WITH [1] AS a RETURN a", "[0].b", " AS x"),
	repeated("label test", "MATCH (a) RETURN a", ":A", " AS x"),
	repeated("minus sign", "RETURN ", "- ", "1 AS x"),
	repeated("plus sign", "RETURN ", "+", "1 AS x"),
	repeated("spaced subtraction", "RETURN 1", " - 1", " AS x"),
	repeated("spaced multiplication", "RETURN 1", " * 1", " AS x"),
	repeated("spaced equality", "RETURN 1", " = 1", " AS x"),
	repeated("concatenation", "RETURN 'a'", "||'a'", " AS x"),
	repeated("addition", "RETURN 1", "+1", " AS x"),
	repeated("conjunction", "RETURN true", " AND true", " AS x"),
	repeated("disjunction", "MATCH (n) WHERE n.a=1", " OR n.a=1", " RETURN n"),
	repeated("negation", "RETURN ", "NOT ", "true AS x"),
	repeated("null test", "RETURN 1", " IS NULL", " AS x"),
	repeated("membership", "RETURN 1", " IN [1]", " AS x"),
	repeated("line break predicate", "RETURN 'a'", " STARTS\nWITH 'a'", " AS x"),
	repeated("set property chain", "MATCH (a) SET a", ".b", "=1"),
	repeated("remove property chain", "MATCH (a) REMOVE a", ".b", ""),
	repeated("set subscript chain", "MATCH (a) SET a", "[0]", ".b=1"),
	repeated("function name", "RETURN a", ".a", "() AS x"),
	repeated("procedure name", "CALL a", ".a", "() YIELD x RETURN x"),

	// Brackets.
	{name: "parentheses", text: func(n int) string { return "RETURN " + strings.Repeat("(", n) + "1" + strings.Repeat(")", n) + " AS x" }},
	{name: "list nesting", text: func(n int) string { return "RETURN " + strings.Repeat("[", n) + strings.Repeat("]", n) + " AS x" }},
	{name: "map nesting", text: func(n int) string {
		return "RETURN " + strings.Repeat("{a:", n) + "1" + strings.Repeat("}", n) + " AS x"
	}},
	{name: "path parentheses", text: func(n int) string {
		return "MATCH " + strings.Repeat("(", n) + "()" + strings.Repeat(")", n) + " RETURN 1 AS x"
	}},
	{name: "exists nesting", text: func(n int) string {
		return "RETURN " + strings.Repeat("EXISTS{MATCH() WHERE ", n) + "true" + strings.Repeat("}", n) + " AS x"
	}},
	{name: "call nesting", text: func(n int) string {
		return strings.Repeat("CALL{", n) + "RETURN 1 AS x" + strings.Repeat("}RETURN x", n)
	}, most: 40},
	{name: "foreach nesting", text: func(n int) string {
		return strings.Repeat("FOREACH(i IN [1]|", n) + "CREATE()" + strings.Repeat(")", n)
	}},
	{name: "case nesting", text: func(n int) string {
		return "RETURN " + strings.Repeat("CASE WHEN true THEN ", n) + "1" + strings.Repeat(" END", n) + " AS x"
	}, most: 20},
	{name: "comprehension nesting", text: func(n int) string {
		return "RETURN " + strings.Repeat("[i IN ", n) + "[1]" + strings.Repeat("|i]", n) + " AS x"
	}},
	repeated("open parentheses", "RETURN ", "(", ""),
	repeated("closed parentheses", "RETURN 1", ")", ""),

	// Elements of one list.
	repeated("list elements", "RETURN size([1", ",1", "]) AS x"),
	numbered("map entries", "RETURN {a:1", ",a#:1", "} AS x"),
	numbered("return items", "RETURN 1 AS x", ",1 AS x#", ""),
	repeated("function arguments", "RETURN coalesce(1", ",1", ") AS x"),
	repeated("case alternatives", "RETURN CASE", " WHEN true THEN 1", " END AS x"),
	repeated("order items", "UNWIND [1] AS a RETURN a ORDER BY a", ",a", ""),
	repeated("set items", "MATCH (a) SET a.b=1", ",a.b=1", ""),
	repeated("spaced set items", "MATCH (a) SET a.b = 1", ", a.b = 1", ""),
	repeated("remove items", "MATCH (a) REMOVE a.b", ",a.b", ""),
	repeated("delete items", "MATCH (a) DELETE a", ",a", ""),
	repeated("node labels", "MATCH (a", ":A", ") RETURN a"),
	repeated("create labels", "CREATE (a", ":A", ")"),
	repeated("relationship types", "MATCH ()-[:A", "|A", "]->() RETURN 1 AS x"),
	numbered("create relationship types", "CREATE ()-[:A", "|A#", "]->()"),
	numbered("aggregates", "RETURN count(*) AS x", ",count(#) AS x#", ""),
	numbered("subquery items", "RETURN 1 AS x", ",EXISTS{(:A#)} AS x#", ""),
	numbered("pattern predicates", "MATCH (a) WHERE (a)-->()", " AND (a)-->(:A#)", " RETURN a"),
	numbered("pattern comprehensions", "MATCH (a) RETURN [1", ",[(a)-->(b:A#)|b]", "] AS x"),
	repeated("yield items", "CALL db.labels() YIELD label", ",label", " RETURN label"),

	// Patterns.
	repeated("hops", "MATCH ()", "--()", " RETURN 1 AS x"),
	numbered("named hops", "MATCH (n)", "-[r#]->(n#)", " RETURN 1 AS x"),
	repeated("variable-length hops", "MATCH ()", "-[*0..0]-()", " RETURN 1 AS x"),
	repeated("path parts", "MATCH ()", ",()", " RETURN 1 AS x"),
	numbered("connected path parts", "MATCH (a)", ",(a)-->(b#)", " RETURN a"),
	numbered("named paths", "MATCH ()", ",p#=()-->()", " RETURN 1 AS x"),
	repeated("create parts", "CREATE ()", ",()", ""),
	repeated("create hops", "CREATE ()", "-[:R]->()", ""),
	repeated("merge hops", "MERGE ()", "-[:R]->()", ""),
	repeated("optional hops", "OPTIONAL MATCH ()", "--()", " RETURN 1 AS x"),
	repeated("exists hops", "MATCH (a) RETURN EXISTS{(a)", "--()", "} AS x"),
	repeated("exists parts", "MATCH (a) RETURN EXISTS{MATCH (a)", ",()", "} AS x"),
	repeated("comprehension hops", "MATCH (a) RETURN [(a)", "--()", "|1] AS x"),
	repeated("shortest path", "MATCH ", "p=shortestPath((a)-[*]-(b)),", "() RETURN 1 AS x"),

	// Clauses.
	repeated("match", "", "MATCH() ", "RETURN 1 AS x"),
	repeated("match where", "", "MATCH(a) WHERE a.b=1 ", "RETURN 1 AS x"),
	repeated("optional match", "", "OPTIONAL MATCH() ", "RETURN 1 AS x"),
	repeated("optional match where", "", "OPTIONAL MATCH(a) WHERE a.b=1 ", "RETURN 1 AS x"),
	repeated("with", "WITH 1 AS a ", "WITH a ", "RETURN a"),
	repeated("with where", "WITH 1 AS a ", "WITH a WHERE a=1 ", "RETURN a"),
	repeated("with order", "WITH 1 AS a ", "WITH a ORDER BY a LIMIT 1 ", "RETURN a"),
	repeated("with distinct", "WITH 1 AS a ", "WITH DISTINCT a ", "RETURN a"),
	repeated("with every part", "MATCH (a) ", "WITH DISTINCT a, max(a.b) AS b, count(DISTINCT a) AS c ORDER BY a.b SKIP 0 LIMIT 9 WHERE a.b < 2 ", "RETURN a"),
	repeated("with star", "WITH 1 AS a ", "WITH * ", "RETURN a"),
	repeated("with aggregation", "WITH 1 AS a ", "WITH max(a)AS a ", "RETURN a"),
	repeated("with list", "WITH [0] AS a ", "WITH [a] AS a ", "RETURN a"),
	repeated("with subquery", "WITH 1 AS a ", "WITH COUNT{()} AS a ", "RETURN a"),
	repeated("with comprehension", "MATCH (a) ", "WITH a,[(a)--()|1] AS b ", "RETURN a"),
	repeated("unwind", "", "UNWIND[1]AS a WITH 1 AS b ", "RETURN 1 AS x"),
	numbered("unwind names", "", "UNWIND[1]AS a# ", "RETURN 1 AS x"),
	repeated("match with", "", "MATCH(a)WITH 1 AS b ", "RETURN 1 AS x"),
	repeated("call procedure", "", "CALL db.labels()YIELD label WITH 1 AS b ", "RETURN 1 AS x"),
	numbered("call subquery", "", "CALL{RETURN 1 AS a#}", "RETURN 1 AS x"),
	repeated("unit subquery", "", "CALL{CREATE()}", "RETURN 1 AS x"),
	repeated("union", "RETURN 1 AS x", " UNION RETURN 1 AS x", ""),
	repeated("union all", "RETURN 1 AS x", " UNION ALL RETURN 1 AS x", ""),
	{name: "subquery union", text: func(n int) string {
		return "CALL{RETURN 1 AS x" + strings.Repeat(" UNION RETURN 1 AS x", n) + "}RETURN x"
	}},
	repeated("create", "", "CREATE() ", ""),
	repeated("create relationship", "", "CREATE()-[:R]->() ", ""),
	repeated("merge", "", "MERGE() ", ""),
	repeated("merge actions", "", "MERGE(a:A {b: 1}) ON CREATE SET a.b = 1 ON MATCH SET a.b = 1 WITH 1 AS c ", ""),
	repeated("merge relationship", "MATCH (a) ", "MERGE(a)-[:R]->() ", ""),
	repeated("set", "MATCH (a) ", "SET a.b=1 ", ""),
	repeated("spaced set", "MATCH (a) ", "SET a.b = 1 ", ""),
	repeated("set all", "MATCH (a) ", "SET a += {b: 1} ", ""),
	repeated("set label", "MATCH (a) ", "SET a:A ", ""),
	repeated("remove", "MATCH (a) ", "REMOVE a.b ", ""),
	repeated("delete", "MATCH (a) ", "DELETE a ", ""),
	repeated("detach delete", "MATCH (a) ", "DETACH DELETE a ", ""),
	repeated("foreach", "", "FOREACH(i IN [1]|CREATE()) ", ""),
	repeated("foreach body", "FOREACH(i IN [1]|", "CREATE() ", ")"),
	repeated("foreach body set", "MATCH (a) FOREACH(i IN [1]|", "SET a.b=1 ", ")"),
	repeated("create with", "", "CREATE()WITH 1 AS a ", "RETURN 1 AS x"),
	repeated("exists clauses", "RETURN EXISTS{", "MATCH() ", "RETURN 1 AS y} AS x"),
	repeated("collect clauses", "RETURN COLLECT{WITH 1 AS a ", "WITH a ", "RETURN a} AS x"),
	repeated("using", "MATCH (a:A)", " USING SCAN a:A", " RETURN a"),

	// Values: the clauses nest one deeper than the text of any of them does. The
	// functions after them recurse over the value.
	repeated("value returned", "WITH [0] AS a ", nestValue, "RETURN a"),
	repeated("value map returned", "WITH [0] AS a ", nestMap, "RETURN a"),
	repeated("value distinct", "WITH [0] AS a ", nestValue, "RETURN DISTINCT a"),
	repeated("value ordered", "WITH [0] AS a ", nestValue, "UNWIND [1,2] AS i RETURN a, i ORDER BY a, i"),
	repeated("value compared", "WITH [0] AS a ", nestValue, "RETURN a = a AS x, a < a AS y, a IN [a] AS z, a <> [a] AS w"),
	repeated("value map compared", "WITH [0] AS a ", nestMap, "RETURN a = a AS x, a < a AS y, a IN [a] AS z"),
	repeated("value case", "WITH [0] AS a ", nestValue, "RETURN CASE a WHEN a THEN 1 END AS x"),
	repeated("value grouped", "WITH [0] AS a ", nestValue, "RETURN a, count(*) AS x"),
	repeated("value aggregated", "WITH [0] AS a ", nestValue,
		"UNWIND [1,2] AS i RETURN collect(DISTINCT a) AS x, count(DISTINCT a) AS y"),
	repeated("value united", "WITH [0] AS a ", nestValue, "RETURN a UNION RETURN 1 AS a"),
	repeated("value to string", "WITH [0] AS a ", nestValue, "RETURN toString(a) AS x"),
	repeated("value stored", "WITH [0] AS a ", nestValue, "CREATE ({p: a})"),
	repeated("value merged", "WITH [0] AS a ", nestValue, "MERGE ({p: a})"),
	repeated("value collected", "WITH 0 AS a ", "WITH collect(a) AS a ", "RETURN a"),
	repeated("value of subquery", "WITH 0 AS a ", "WITH COLLECT{RETURN a} AS a ", "RETURN a"),
	repeated("value unwound", "WITH 0 AS a ", "UNWIND [[[a]]] AS b WITH b AS a ", "RETURN a"),
	{name: "value reduced", text: func(n int) string {
		return "RETURN reduce(a = [0], i IN range(1, 4095) | CASE WHEN i = 4000 AND a <> a THEN a ELSE " +
			strings.Repeat("[", n) + "a" + strings.Repeat("]", n) + " END) AS x"
	}},
	{name: "value reduced by subquery", text: func(n int) string {
		return "RETURN reduce(a = [0], i IN range(1, 4095) | CASE WHEN i = 4000 AND a <> a THEN a ELSE COLLECT{RETURN " +
			strings.Repeat("[", n) + "a" + strings.Repeat("]", n) + " AS b} END) AS x"
	}},

	// Statements of the schema, and text no rule accepts.
	numbered("create index properties", "CREATE INDEX i FOR (n:A) ON (n.a", ",n.a#", ")"),
	repeated("create constraint", "CREATE CONSTRAINT c FOR (n:A) REQUIRE n.a", ".a", " IS UNIQUE"),
	repeated("create constraint parentheses", "CREATE CONSTRAINT c FOR (n:A) REQUIRE ", "(", "n.a"),
	repeated("show where", "SHOW INDEXES YIELD name WHERE name", ".a", " RETURN name"),
	repeated("show union", "SHOW INDEXES YIELD name WHERE true", " AND true", " RETURN name"),
	repeated("explain", "", "EXPLAIN ", "RETURN 1 AS x"),
	repeated("semicolons", "RETURN 1 AS x", ";", ""),
	repeated("comments", "RETURN 1 AS x", "/**/", ""),
	repeated("quotes", "RETURN ", "''", " AS x"),
	repeated("backticks", "RETURN 1 AS ", "``", ""),
	repeated("words", "RETURN 1 AS x", " a", ""),
	repeated("clause keywords", "", "MATCH ", ""),
	repeated("colons", "MATCH (a", ":", ") RETURN a"),
	repeated("commas", "RETURN 1 AS x", ",", ""),
	repeated("arrows", "MATCH ()", "-->", "() RETURN 1 AS x"),
	repeated("unfinished with", "", "WITH 1 AS a WITH ", ""),
	repeated("unfinished hops", "MATCH ()", "--(", ""),
}

// shapeModes are the ways to hand a statement to the engine. The first one also gets the
// text the limits refuse.
var shapeModes = []struct {
	name string
	run  func(ctx context.Context, e *cypher.Engine, q string) error
}{
	{"transaction", func(ctx context.Context, e *cypher.Engine, q string) error {
		return finishShape(e.RunInTx(ctx, q, nil))
	}},
	{"read", func(ctx context.Context, e *cypher.Engine, q string) error {
		return finishShape(e.Run(ctx, q, nil))
	}},
	{"profile", func(ctx context.Context, e *cypher.Engine, q string) error {
		return finishShape(e.RunInTx(ctx, "PROFILE "+q, nil))
	}},
	{"explain", func(ctx context.Context, e *cypher.Engine, q string) error {
		_, errLogical := e.ExplainLogical(q, nil)
		_, errTable := e.ExplainTable(q, nil)
		return errors.Join(errLogical, errTable, finishShape(e.Run(ctx, "EXPLAIN "+q, nil)))
	}},
}

// finishShape reads a result to its end and closes it.
func finishShape(res *cypher.Result, err error) error {
	if err != nil {
		return err
	}
	for res.Next() {
		_ = res.Record()
	}
	return errors.Join(res.Err(), res.Close())
}

func newShapeGraph() (*lpg.Graph[string, float64], error) {
	return lpg.New[string, float64](lpg.Config{}, codec.String(), codec.Float64Weight())
}

// runShapes runs, in every mode, the longest statement of every shape that has at most
// maxText bytes and is within limits, with stacks of at most stack bytes. The graph has
// one node, so that no chain of patterns multiplies rows. It prints the name of a shape
// before it runs it: the last line names the one that ended the process.
func runShapes(limits parser.Limits, stack, maxText int, only string) error {
	g, err := newShapeGraph()
	if err != nil {
		return err
	}
	defer func() { _ = g.Close() }()
	e := cypher.NewEngineWithOptions(g, cypher.EngineOptions{
		MaxStatementSteps: limits.MaxSteps, MaxExpressionDepth: limits.MaxExpressionDepth,
	})
	debug.SetMaxStack(stack)
	for _, s := range statementShapes {
		if only != "" && s.name != only {
			continue
		}
		n := s.longest(limits, maxText)
		texts := []string{s.text(n), s.text(s.fitting(maxText))}
		for i, mode := range shapeModes {
			for _, q := range texts {
				for _, prepare := range []string{"MATCH (n) DETACH DELETE n", "CREATE (a:A {b: 1})-[:R]->(a)"} {
					if err := finishShape(e.RunInTx(context.Background(), prepare, nil)); err != nil {
						return err
					}
				}
				fmt.Printf("%s, %s, %d bytes: ", s.name, mode.name, len(q))
				start := time.Now()
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				err := mode.run(ctx, e, q)
				cancel()
				fmt.Printf("%v %.90q\n", time.Since(start).Round(time.Millisecond), fmt.Sprint(err))
				if q == s.text(n) && n > 1 && errors.Is(err, cypher.ErrStatementTooComplex) && !strings.HasPrefix(q, "SHOW") {
					return fmt.Errorf("%s: refused %d repetitions the parser accepts: %w", s.name, n, err)
				}
				if i > 0 {
					break // the parse, which refuses the longer text, is the same in every mode
				}
			}
		}
	}
	return nil
}

// fitting returns the most repetitions whose text has at most maxText bytes.
func (s statementShape) fitting(maxText int) int {
	if s.most > 0 {
		return s.most
	}
	return sort.Search(maxText, func(n int) bool { return len(s.text(n+1)) > maxText })
}

// longest returns the most repetitions, up to maxText bytes, that no limit refuses. It
// looks from the short end, because the time of a parse follows the text.
func (s statementShape) longest(limits parser.Limits, maxText int) int {
	refused := func(n int) bool {
		_, _, err := parser.ParseStatementOptions(context.Background(), s.text(n), parser.Options{Limits: limits})
		return errors.Is(err, parser.ErrTooComplex)
	}
	most, low := s.fitting(maxText), 1
	for low < most && !refused(min(2*low, most)) {
		low = min(2*low, most)
	}
	return low + sort.Search(min(2*low, most)-low, func(n int) bool { return refused(low + n + 1) })
}

func init() {
	// Arguments: steps, depth, stack bytes, text bytes, and one shape or nothing.
	subproc.Register("cypher-statement-shapes", func(args []string) int {
		var v [4]int
		for i := range v {
			v[i], _ = strconv.Atoi(args[i])
		}
		only := ""
		if len(args) > len(v) {
			only = args[len(v)]
		}
		if err := runShapes(parser.Limits{MaxSteps: v[0], MaxExpressionDepth: v[1]}, v[2], v[3], only); err != nil {
			fmt.Println("FAILED:", err)
			return 1
		}
		return 0
	})
}
