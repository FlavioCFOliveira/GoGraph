package cypherfront_test

import (
	"context"
	"errors"
	"math/rand/v2"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/cypher/sema"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
)

// generatedStatements is the number of generated statements per property: a
// generated one takes many times as long to parse as one of the TCK.
func generatedStatements() int {
	if testfw.Layer() >= testfw.Soak {
		return 100
	}
	return 40
}

// printForms hold each construct a statement can be printed without by mistake.
var printForms = source{"forms", []string{
	`RETURN "a\nb\r\\n\"c'" AS x`,
	"MATCH (n) WITH * ORDER BY n.k DESC SKIP 1 LIMIT 2 RETURN *",
	"MATCH (n) WITH DISTINCT * WHERE n.k = 1 RETURN DISTINCT * LIMIT 3",
	"MATCH (n) WITH *, n.k AS k, 1 AS z RETURN *, k + z AS s ORDER BY s",
	"MATCH (n) WHERE EXISTS { (n)-->(m) WHERE m.k = n.k } RETURN n",
	"MATCH (n) RETURN COUNT { (n)-->(m) WHERE m.k = 1 } AS c",
	"MATCH (a), (b) MATCH p = shortestPath((a)-[:R*..5]->(b)) RETURN p",
	"MATCH `p q` = allShortestPaths((a:A)-[r*]-(b {k: 1})), (c) RETURN `p q`",
}}

// TestPrintRoundTrip checks the guarantee of ast.Print: the printed form of a
// statement parses to the same AST, and prints to the same text.
func TestPrintRoundTrip(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for _, src := range append(sources(t, r, testfw.AtLeast(r, generatedStatements())), printForms) {
		t.Run(src.name, func(t *testing.T) {
			testfw.Begin(t)
			parsed := 0
			checkEach(t, src, func(q string) string {
				q1, err := parse(q)
				if err != nil {
					if src.name != "tck" { // the TCK also holds statements to refuse
						return "does not parse: " + err.Error()
					}
					return ""
				}
				parsed++
				printed := ast.Print(q1)
				q2, err := parser.Parse(printed)
				if err != nil {
					return "Print gives " + printed + ", which does not parse: " + err.Error()
				}
				if again := ast.Print(q2); again != printed {
					return "Print gives " + printed + ", which prints as " + again
				}
				if a, b := dump(q1, false), dump(q2, false); a != b {
					return "Print gives " + printed + ", another AST " + firstDifference(a, b)
				}
				return ""
			})
			if parsed == 0 {
				t.Fatal("no statement parsed")
			}
		})
	}
}

// TestParseStrictAgrees checks that ParseStrict and Parse differ only in how many
// errors they report: they accept the same text, build the same AST, and the first
// error of the one is the error of the other.
func TestParseStrictAgrees(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	srcs := append(sources(t, r, testfw.AtLeast(r, generatedStatements())), printForms)
	var broken source
	broken.name = "broken"
	for range testfw.AtLeast(r, generatedStatements()) {
		broken.queries = append(broken.queries, mutate(r, testfw.Pick(r, testfw.Pick(r, srcs).queries)))
	}
	for _, src := range append(srcs, broken) {
		t.Run(src.name, func(t *testing.T) {
			testfw.Begin(t)
			checkEach(t, src, strictDisagreement)
		})
	}
}

// strictDisagreement returns how Parse and ParseStrict differ on q, or "".
func strictDisagreement(q string) string {
	tree, err := parse(q)
	strict, errs := parser.ParseStrict(q)
	for _, e := range errs {
		if why := typedParseError(e); why != "" {
			return "ParseStrict: " + why
		}
	}
	switch {
	case err == nil && len(errs) > 0:
		return "Parse accepts; ParseStrict: " + errs[0].Error()
	case err != nil && len(errs) == 0:
		return "ParseStrict accepts; Parse: " + err.Error()
	case err != nil:
		if why := typedParseError(err); why != "" {
			return "Parse: " + why
		}
		if err.Error() != errs[0].Error() {
			return "first errors differ: Parse: " + err.Error() + "; ParseStrict: " + errs[0].Error()
		}
		if len(errs) > maxStrictErrors {
			return "ParseStrict reports more errors than its documented cap"
		}
		return ""
	}
	if a, b := dump(tree, true), dump(strict, true); a != b {
		return "the ASTs of Parse and ParseStrict differ " + firstDifference(a, b)
	}
	return ""
}

// maxStrictErrors is the cap package parser documents for ParseStrict.
const maxStrictErrors = 5

// mutate damages a statement: it deletes, repeats, swaps or replaces one
// space-separated token, or cuts the text.
func mutate(r *rand.Rand, q string) string {
	tok := strings.Fields(q)
	if len(tok) == 0 {
		return q
	}
	i, j := r.IntN(len(tok)), r.IntN(len(tok))
	switch r.IntN(5) {
	case 0:
		tok = append(tok[:i:i], tok[i+1:]...)
	case 1:
		tok = append(tok[:i+1:i+1], tok[i:]...)
	case 2:
		tok[i], tok[j] = tok[j], tok[i]
	case 3:
		tok[i] = testfw.Pick(r, []string{"(", ")", "]", "{", "'", "`", "WITH", "RETURN", "..", "-", "$", "\x00", "\u00a0", "é"})
	default:
		s := strings.Join(tok, " ")
		return s[:r.IntN(len(s)+1)]
	}
	return strings.Join(tok, " ")
}

// TestPlanMode checks that an EXPLAIN or PROFILE prefix sets the plan mode and
// changes nothing else, and that a done context ends a parse with its error.
func TestPlanMode(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	qs := append(corpusStatements(t), generated(r, generatedStatements()/2)...)
	done, cancel := context.WithCancel(context.Background())
	cancel()
	for _, q := range qs {
		want, mode, err := parser.ParseStatement(q)
		if err != nil || mode != parser.PlanModeNone {
			t.Fatalf("ParseStatement(%s) = mode %v, error %v", abbreviate(q), mode, err)
		}
		for _, p := range []struct {
			text string
			mode parser.PlanMode
		}{{"EXPLAIN ", parser.PlanModeExplain}, {"profile\n", parser.PlanModeProfile}} {
			got, mode, err := parser.ParseStatement(p.text + q)
			if err != nil || mode != p.mode {
				t.Fatalf("ParseStatement(%q + %s) = mode %v, error %v; want mode %v", p.text, abbreviate(q), mode, err, p.mode)
			}
			if dump(got, false) != dump(want, false) {
				t.Errorf("%q changes the AST of %s", p.text, abbreviate(q))
			}
		}
		if _, _, err := parser.ParseStatementContext(done, q); !errors.Is(err, context.Canceled) {
			t.Fatalf("ParseStatementContext under a done context: error %v", err)
		}
	}
}

// TestParseConcurrent checks that parsing shares no state between goroutines:
// eight of them parsing the same statements, damaged ones included, build the ASTs
// and report the errors a serial run does, source positions included.
func TestParseConcurrent(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	inputs := append(corpusStatements(t), generated(r, 15)...)
	every := 40 // one statement of the TCK in so many
	if testfw.Layer() < testfw.Soak {
		testfw.Shuffle(r, inputs)
		inputs, every = inputs[:len(inputs)/2], 80
	}
	for _, q := range tckQueries(t) {
		if r.IntN(every) == 0 {
			inputs = append(inputs, q, mutate(r, q))
		}
	}
	work := func(r *rand.Rand, _ int) string {
		var b strings.Builder
		for _, i := range r.Perm(len(inputs)) {
			q, err := parser.Parse(inputs[i])
			if err != nil {
				b.WriteString(err.Error())
			} else {
				b.WriteString(dump(q, true))
			}
			b.WriteByte('\n')
		}
		return b.String()
	}
	stress.SameAsSerial(t, env, stress.MaxShortLevel, work, func(a, b string) bool { return a == b })
}

// TestNestingIsBounded feeds each construct that nests or chains 10 000 deep
// (chains of clauses 2 500 deep in the short layer), far beyond any real statement. Bracket nesting must be refused with a ParseError
// before it recurses. A chain may be accepted, and then the passes behind the
// parser must take it too. A stack overflow cannot be recovered from: it would end
// the test process.
func TestNestingIsBounded(t *testing.T) {
	testfw.Begin(t)
	const depth = 10_000
	// The passes behind the parser take seconds over this many clauses.
	clauses := depth
	if testfw.Layer() < testfw.Soak {
		clauses = depth / 4
	}
	nest := func(before, open, mid, end, after string) string {
		return before + strings.Repeat(open, depth) + mid + strings.Repeat(end, depth) + after
	}
	for _, c := range []struct {
		name, query string
		refused     bool
	}{
		{"parentheses", nest("RETURN ", "(", "1", ")", ""), true},
		{"unclosed parentheses", nest("RETURN ", "(", "1", "", ""), true},
		{"lists", nest("RETURN ", "[", "1", "]", ""), true},
		{"maps", nest("RETURN ", "{a: ", "1", "}", ""), true},
		{"calls", nest("RETURN ", "abs(", "1", ")", ""), true},
		{"subqueries", nest("", "CALL { ", "RETURN 1 AS x", " }", " RETURN x"), true},
		{"existential subqueries", nest("MATCH (n) WHERE ", "EXISTS { MATCH (n) WHERE ", "true", " }", " RETURN n"), true},
		{"FOREACH", nest("", "FOREACH (x IN [1] | ", "CREATE ()", ")", ""), true},
		{"list comprehensions", nest("RETURN ", "[x IN ", "[1]", " | x]", ""), true},
		{"CASE", nest("RETURN ", "CASE WHEN true THEN ", "1", " END", ""), true},
		{"NOT", nest("RETURN ", "NOT ", "true", "", ""), true},
		{"additions", nest("RETURN 1", " + 1", "", "", ""), true},
		{"unary minus", nest("RETURN ", "- ", "1", "", ""), false},
		{"unary plus", nest("RETURN ", "+ ", "1", "", ""), false},
		{"subtractions", nest("RETURN 1", " - 1", "", "", ""), false},
		{"multiplications", nest("RETURN 1", " * 1", "", "", ""), false},
		{"property chain", nest("MATCH (n) RETURN n", ".a", "", "", ""), false},
		{"subscript chain", nest("MATCH (n) RETURN n", "[0]", "", "", ""), false},
		{"label chain", nest("MATCH (n", ":A", "", "", ") RETURN n"), false},
		{"path chain", nest("MATCH ()", "--()", "", "", " RETURN 1"), false},
		{"IS NULL chain", nest("RETURN 1", " IS NULL", "", "", ""), false},
		{"UNWIND clauses", strings.Repeat("UNWIND [1] AS x ", clauses) + "RETURN 1", false},
		{"UNION branches", "RETURN 1 AS x" + strings.Repeat(" UNION RETURN 1 AS x", clauses), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			testfw.Begin(t)
			start := time.Now()
			q, err := parser.Parse(c.query)
			t.Logf("%d bytes: parsed in %v, error %v", len(c.query), time.Since(start), err)
			if err != nil {
				if why := typedParseError(err); why != "" {
					t.Fatal(why)
				}
				return
			}
			if c.refused {
				t.Fatalf("%s nested %d deep is accepted", c.name, depth)
			}
			_ = ast.Print(q)
			if serr := sema.MapToBolt(sema.Analyse(q)); serr == nil {
				if plan, perr := ir.FromAST(q); perr == nil {
					_ = ir.Explain(plan)
				}
			}
			t.Logf("all passes in %v", time.Since(start))
		})
	}
}

// TestTranslationCostIsLinear doubles the length of a statement and compares the
// bytes ir.FromAST allocates, which do not depend on the machine: a pass over the
// statement allocates twice as much, one that copies its whole state per clause
// four times. A statement of 1 MiB is accepted, so the difference is seconds of
// uninterruptible work for one statement.
func TestTranslationCostIsLinear(t *testing.T) {
	testfw.Begin(t)
	cost := func(q string) uint64 {
		tree, err := parser.Parse(q)
		if err != nil {
			t.Fatal(err)
		}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		if _, err := ir.FromAST(tree); err != nil {
			t.Fatal(err)
		}
		runtime.ReadMemStats(&after)
		return after.TotalAlloc - before.TotalAlloc
	}
	const n = 400 // below the limit of 1000 chained operators at 2n
	for _, c := range []struct{ name, before, unit, after string }{
		{"list elements", "RETURN [1", ", 1", "]"},
		{"projection items", "RETURN 1 AS x", ", 1", ""},
		{"labels", "MATCH (n", ":A", ") RETURN n"},
		{"UNWIND clauses", "", "UNWIND [1] AS x ", "RETURN 1"},
		{"MATCH clauses of one variable", "", "MATCH (x) ", "RETURN 1"},
		{"MATCH clauses", "", "MATCH (x#) ", "RETURN 1"},
		{"MATCH clauses with a hop", "", "MATCH (x)-[r#]->(y#) ", "RETURN 1"},
		{"OPTIONAL MATCH clauses", "", "OPTIONAL MATCH (x#) ", "RETURN 1"},
		{"WITH clauses", "UNWIND [1] AS x ", "WITH x ", "RETURN x"},
		{"CREATE clauses", "", "CREATE (x#:A {k: 1}) ", ""},
		{"MERGE clauses", "", "MERGE (x#:A {k: 1}) ", ""},
		{"SET clauses", "MATCH (n) ", "SET n.k = 1 ", ""},
		{"CALL subqueries", "", "CALL { RETURN 1 AS x# } ", "RETURN 1"},
		{"pattern comprehensions", "MATCH (n) RETURN 1 AS r", ", [(n)-->(m) | m] AS x#", ""},
		{"UNION parts", "RETURN 1 AS x", " UNION ALL RETURN 1 AS x", ""},
		{"path hops", "MATCH ()", "--()", " RETURN 1"},
		{"variable-length hops", "MATCH ()", "-[*1..2]-()", " RETURN 1"},
		{"comma paths", "MATCH (x)", ", (x#)--()", " RETURN 1"},
		{"chained operators", "RETURN 1", " - 1", ""},
		{"chained properties", "WITH {a: 1} AS m RETURN m", ".a", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			testfw.Begin(t)
			text := func(n int) string {
				var b strings.Builder
				b.WriteString(c.before)
				for i := range n {
					b.WriteString(strings.ReplaceAll(c.unit, "#", strconv.Itoa(i)))
				}
				return b.String() + c.after
			}
			one, two := cost(text(n)), cost(text(2*n))
			t.Logf("%d bytes for %d, %d for %d", one, n, two, 2*n)
			if two > 3*one {
				t.Errorf("translating %d %s allocates %d bytes, %d allocates %d: the cost grows faster than the statement", n, c.name, one, 2*n, two)
			}
		})
	}
}
