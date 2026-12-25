package cypher_test

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/subproc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestStatementShapesKeepTheirStack drives every shape of long statement through the
// parse, the plan and the execution on a stack 32 times smaller than the most Go gives a
// goroutine (512 MiB: a stack doubles, and the limit is 10^9 bytes), halved for a margin,
// with the ceilings of [parser.Limits] and the longest text divided by 32 too. A
// recursion that follows a statement without a bound ends the child process.
func TestStatementShapesKeepTheirStack(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	scale, stack, first, every := 32, 512<<20/32/2, 0, 1
	if raceOn {
		// The detector makes frames larger, and the test many times slower: no margin,
		// and an eighth of the shapes.
		scale, stack, every = 64, 512<<20/64, 8
		first = env.Rand().IntN(every)
	}
	out, stderr, err := subproc.RunWithTimeout(t, 10*time.Minute, "cypher-statement-shapes",
		strconv.Itoa(parser.MaxStepsCeiling/scale), strconv.Itoa(parser.MaxExpressionDepthCeiling/scale),
		strconv.Itoa(stack), strconv.Itoa(1<<20/scale),
		strconv.Itoa(first), strconv.Itoa(every))
	if err != nil {
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		t.Fatalf("%v; the last statement was\n%s\n%.3000s", err, lines[len(lines)-1], stderr)
	}
}

// tooLongStatements are statements below 1 MiB each of which ended the process.
var tooLongStatements = []statementShape{
	{name: "subscripts", text: func(int) string { return shapeNamed("subscript chain").text(345_000) }},
	{name: "WITH clauses", text: func(int) string { return shapeNamed("with").text(149_000) }},
	{name: "hops", text: func(int) string { return shapeNamed("hops").text(260_000) }},
}

func shapeNamed(name string) statementShape {
	for _, s := range statementShapes {
		if s.name == name {
			return s
		}
	}
	panic("no statement shape " + name)
}

func init() {
	subproc.Register("cypher-statement-too-long", func(args []string) int {
		runtime.GOMAXPROCS(2)
		g, err := newShapeGraph()
		if err != nil {
			fmt.Println(err)
			return 1
		}
		defer func() { _ = g.Close() }()
		i, _ := strconv.Atoi(args[0])
		err = finishShape(cypher.NewEngine(g).Run(context.Background(), tooLongStatements[i].text(0), nil))
		fmt.Print(err)
		if !errors.Is(err, cypher.ErrStatementTooComplex) {
			return 1
		}
		return 0
	})
}

// TestTooLongStatementIsRefused gives an engine with default options the statements of
// the report, in a child process each, because they ended it.
func TestTooLongStatementIsRefused(t *testing.T) {
	testfw.Begin(t).Parallel()
	for i, s := range tooLongStatements {
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			out, stderr, err := subproc.RunWithTimeout(t, 3*time.Minute, "cypher-statement-too-long", strconv.Itoa(i))
			if err != nil {
				t.Fatalf("%v: %s\n%.1000s", err, out, stderr)
			}
		})
	}
}

// TestLongStatementsRun pins that statements of thousands of parts, which a program
// writes, are within the default limits and return what the same data in short ones does.
func TestLongStatementsRun(t *testing.T) {
	testfw.Begin(t).Parallel()
	const n = 2000
	rows := func(t *testing.T, e *cypher.Engine, q string) (first any, count int) {
		t.Helper()
		res, err := e.RunInTx(t.Context(), q, nil)
		if err != nil {
			t.Fatalf("%.60s: %v", q, err)
		}
		for res.Next() {
			if count == 0 {
				first = res.Record()["x"]
			}
			count++
		}
		if err := errors.Join(res.Err(), res.Close()); err != nil {
			t.Fatalf("%.60s: %v", q, err)
		}
		return first, count
	}
	var script strings.Builder
	for i := range n {
		fmt.Fprintf(&script, "CREATE (n%d:P {id: %d, tags: ['a', 'b']})\n", i, i)
	}
	for i := range n - 1 {
		fmt.Fprintf(&script, "CREATE (n%d)-[:NEXT]->(n%d)\n", i, i+1)
	}
	for _, tc := range []struct {
		name, text, check string
		want              int64
	}{
		{"script of clauses", script.String(), "MATCH (:P)-[r:NEXT]->(:P) RETURN count(r) AS x", n - 1},
		{"one CREATE of many parts", numbered("", "CREATE (:P {id: 0})", ", (:P {id: #})", "").text(3 * n),
			"MATCH (p:P) RETURN count(p) AS x", 3*n + 1},
		{"hops", "CREATE (:P)" + strings.Repeat("-[:NEXT]->(:P)", n), "MATCH ()-[r:NEXT]->() RETURN count(r) AS x", n},
		{"UNION", numbered("", "RETURN 0 AS x", " UNION ALL RETURN # AS x", "").text(n), "RETURN 0 AS x", 0},
		{"list elements", "UNWIND [0" + strings.Repeat(", 1", 20_000) + "] AS i CREATE (:P)",
			"MATCH (p:P) RETURN count(p) AS x", 20_001},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := cypher.NewEngine(lpgtest.StringFloat64(t))
			_, count := rows(t, e, tc.text)
			if tc.name == "UNION" && count != n+1 {
				t.Errorf("%d rows, want %d", count, n+1)
			}
			if got, _ := rows(t, e, tc.check); got != expr.IntegerValue(tc.want) {
				t.Errorf("%s = %v, want %d", tc.check, got, tc.want)
			}
		})
	}
}

// TestStatementLimitOptions pins the values of the two options, the type of the error on
// every way in, and that a refused statement does nothing to the transaction it is in.
func TestStatementLimitOptions(t *testing.T) {
	testfw.Begin(t).Parallel()
	ctx := t.Context()
	steps := func(n int) string { return "UNWIND [1] AS a " + strings.Repeat("WITH a ", (n-4)/2) + "RETURN a" } // + query, UNWIND, list, RETURN
	depth := func(n int) string { return "WITH null AS a RETURN a" + strings.Repeat(".b", n) + " AS x" }
	for _, tc := range []struct {
		name     string
		opts     cypher.EngineOptions
		accepted string
		refused  string
	}{
		{"default", cypher.EngineOptions{}, depth(1900), depth(2000)},
		{"negative", cypher.EngineOptions{MaxStatementSteps: -1, MaxExpressionDepth: -1}, depth(1900), depth(2000)},
		{"fewer steps", cypher.EngineOptions{MaxStatementSteps: 50}, steps(50), steps(52)},
		{"less depth", cypher.EngineOptions{MaxExpressionDepth: 50}, depth(40), depth(50)},
		{"more depth", cypher.EngineOptions{MaxExpressionDepth: 5000}, depth(4900), depth(5000)},
		{"above the ceiling", cypher.EngineOptions{MaxExpressionDepth: 1 << 30}, depth(9900), depth(10_000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := cypher.NewEngineWithOptions(lpgtest.StringFloat64(t), tc.opts)
			if err := finishShape(e.Run(ctx, tc.accepted, nil)); err != nil {
				t.Errorf("accepted statement: %v", err)
			}
			tx, err := e.BeginTx(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			if err := finishShape(tx.Exec("CREATE (:Kept)", nil)); err != nil {
				t.Fatal(err)
			}
			_, explainErr := e.Explain(tc.refused, nil)
			for way, err := range map[string]error{
				"Run":        finishShape(e.Run(ctx, tc.refused, nil)),
				"RunInTx":    finishShape(e.RunInTx(ctx, tc.refused, nil)),
				"Exec":       finishShape(tx.Exec(tc.refused, nil)),
				"Explain":    explainErr,
				"EXPLAIN":    finishShape(e.Run(ctx, "EXPLAIN "+tc.refused, nil)),
				"with write": finishShape(tx.Exec("CREATE (:Lost) "+strings.Replace(tc.refused, "UNWIND", "WITH 1 AS z UNWIND", 1), nil)),
			} {
				var syntax *parser.ParseError
				if way == "with write" && strings.HasPrefix(tc.refused, "WITH") && err == nil {
					t.Errorf("%s: accepted", way)
				} else if !errors.Is(err, cypher.ErrStatementTooComplex) || !errors.As(err, &syntax) {
					t.Errorf("%s: %v, want ErrStatementTooComplex in a ParseError", way, err)
				}
			}
			// As after a syntax error, the transaction goes on.
			if err := tx.Commit(); err != nil {
				t.Fatalf("Commit: %v", err)
			}
			res, err := e.Run(ctx, "MATCH (n) RETURN labels(n)[0] AS x", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = res.Close() }()
			var got []any
			for res.Next() {
				got = append(got, res.Record()["x"])
			}
			if len(got) != 1 || got[0] != expr.StringValue("Kept") {
				t.Errorf("nodes %v, want one :Kept", got)
			}
		})
	}
}

// TestDeepParameterIsRefused pins that a list or map the host nests deeper than a value
// of the engine is refused before a function recurses over it.
func TestDeepParameterIsRefused(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := cypher.NewEngine(lpgtest.StringFloat64(t))
	nested := func(levels int) expr.Value {
		var v expr.Value = expr.IntegerValue(1)
		for i := range levels {
			if i%2 == 0 {
				v = expr.ListValue{v}
			} else {
				v = expr.MapValue{"k": v}
			}
		}
		return v
	}
	for _, tc := range []struct {
		levels  int
		refused bool
	}{{expr.MaxValueDepth, false}, {expr.MaxValueDepth + 1, true}, {200_000, true}} {
		params := map[string]expr.Value{"p": nested(tc.levels)}
		err := finishShape(e.Run(t.Context(), "RETURN $p AS x", params))
		if errors.Is(err, cypher.ErrParamNestedTooDeep) != tc.refused || (err != nil) != tc.refused {
			t.Errorf("%d levels: %v, want refused %v", tc.levels, err, tc.refused)
		}
	}
}
