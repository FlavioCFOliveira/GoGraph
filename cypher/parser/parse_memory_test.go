package parser

import (
	"context"
	"errors"
	"math/rand/v2"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// parseShape is a statement with a part that repeats.
type parseShape struct{ name, text string }

// parseShapes is every part the grammar lets a statement repeat, n times, and texts no
// rule accepts. A new rule of CypherParser.g4 that repeats gets an entry here.
func parseShapes(n int) []parseShape {
	r := func(s string) string { return strings.Repeat(s, n) }
	j := func(s string) string { return strings.TrimSuffix(r(s), ",") }
	return []parseShape{
		{"ret", "RETURN 0" + r(",1")},
		{"list", "RETURN size([0" + r(",1") + "])"},
		{"listspace", "RETURN size([0" + r(" , 1") + "])"},
		{"emptylists", "RETURN [" + j("[],") + "]"},
		{"nestlists", "RETURN [" + j("[[[[0]]]],") + "]"},
		{"parens", "RETURN [" + j("((((0)))),") + "]"},
		{"neg", "RETURN [" + j("-a,") + "]"},
		{"sub", "WITH [0] AS a RETURN a" + r("[0]")},
		{"slice", "WITH [0] AS a RETURN a" + r("[..]")},
		{"subid", "WITH [0] AS a RETURN a" + r("[a]")},
		{"props", "WITH {a:1} AS a RETURN a" + r(".a")},
		{"map", "RETURN {" + j("a:1,") + "}"},
		{"maps", "RETURN [" + j("{a:1},") + "]"},
		{"emaps", "RETURN [" + j("{},") + "]"},
		{"calls", "RETURN [" + j("f(),") + "]"},
		{"nscalls", "RETURN [" + j("a.f(1),") + "]"},
		{"strings", "RETURN [" + j("'',") + "]"},
		{"strings2", "RETURN [" + j("'aaaaaaaaaaaaaaaa',") + "]"},
		{"params", "RETURN [" + j("$a,") + "]"},
		{"plain string", `RETURN "` + strings.Repeat("x", 10*n) + `"`},
		{"longstr", "RETURN '" + strings.Repeat("x", 10*n) + "'"},
		{"comments", "RETURN 1" + r("/**/")},
		{"spcomments", "RETURN 1" + r(" /**/")},
		{"clauses", r("MATCH (a) ") + "RETURN 1"},
		{"with", r("WITH 1 AS a ") + "RETURN 1"},
		{"unwind", r("UNWIND [1] AS a ") + "RETURN 1"},
		{"create", "CREATE " + j("(),")},
		{"createprops", "CREATE " + j("(:A{a:1}),")},
		{"hops", "MATCH (a)" + r("-->()") + "RETURN 1"},
		{"hops2", "MATCH (a)" + r("-[:A]->()") + "RETURN 1"},
		{"hops3", "MATCH (a)" + r("-[a:A*1..2{a:1}]->(a:B{a:1})") + "RETURN 1"},
		{"labels", "MATCH (a" + r(":A") + ") RETURN 1"},
		{"setl", "MATCH (a) SET " + j("a:A,")},
		{"setp", "MATCH (a) SET " + j("a.a=1,")},
		{"setm", "MATCH (a) SET " + j("a+=a,")},
		{"remove", "MATCH (a) REMOVE " + j("a:A,")},
		{"delete", "MATCH (a) DELETE " + j("a,")},
		{"alias", "RETURN 1 AS b" + r(",1 AS a")},
		{"order", "RETURN 1 AS b ORDER BY b" + r(",b DESC")},
		{"union", "RETURN 1" + r(" UNION RETURN 1")},
		{"isnull", "RETURN [" + j("a:A,") + "]"},
		{"predicates", "RETURN [" + j("a IN a IN a IS NULL=~a,") + "]"},
		{"comp", "RETURN [" + j("[x IN a|x],") + "]"},
		{"exists", "RETURN [" + j("EXISTS{(a)},") + "]"},
		{"patpred", "RETURN [" + j("(a)-->(b),") + "]"},
		{"patcomp", "RETURN [" + j("[(a)-->(b)|a],") + "]"},
		{"mapproj", "MATCH (a) RETURN [" + j("a{.a},") + "]"},
		{"mapproj2", "MATCH (a) RETURN a{" + j(".a,") + "}"},
		{"foreach", "MATCH (a) " + r("FOREACH(x IN[1]|SET a.a=1)")},
		{"merge", r("MERGE (a) ON CREATE SET a.a=1 ") + "RETURN 1"},
		{"call", r("CALL{RETURN 1 AS a}") + "RETURN 1"},
		{"mixedbad", "RETURN 1" + r(",)")},
		{"badlist", "RETURN [" + r("1 ") + "]"},
		{"badend", "RETURN [" + r("1,") + ")"},
		{"keywords as names", "RETURN [" + j("in,") + "]"},
		{"keywords as names 2", r("WITH as AS as ") + "RETURN 1"},
		{"null", "RETURN [" + j("null,") + "]"},
		{"case", "RETURN CASE" + r(" WHEN 1 THEN 1") + " END"},
		{"reduce", "RETURN [" + j("reduce(a=0,x IN a|a),") + "]"},
		{"quantifier", "RETURN [" + j("all(x IN a WHERE x),") + "]"},
		{"count subquery", "RETURN [" + j("COUNT{()},") + "]"},
		{"count all", "RETURN [" + j("count(*),") + "]"},
		{"types", "MATCH ()-[:A" + r("|A") + "]->() RETURN 1"},
		{"shortest path", "MATCH " + r("p=shortestPath((a)-[*]-(b)),") + "() RETURN 1"},
		{"with everything", "MATCH (a) " + r("WITH DISTINCT a, max(a.b) AS b, count(DISTINCT a) AS c ORDER BY a.b SKIP 0 LIMIT 9 WHERE a.b < 2 ") + "RETURN a"},
		{"minus", "RETURN " + r("- ") + "1"},
		{"tight minus", "RETURN " + r("-") + "a"},
		{"plus", "RETURN " + r("+") + "a"},
		{"not", "RETURN " + r("NOT ") + "a"},
		{"hexadecimal", "RETURN [" + j("-0x1,") + "]"},
		{"decimal", "RETURN [" + j("0.5,") + "]"},
		{"written names", "RETURN 0" + r(",'a'+'b'")[:8*min(n, 500)]},
		{"using", "MATCH (a:A)" + r(" USING SCAN a:A") + " RETURN a"},
		{"procedures", r("CALL a YIELD b ") + "RETURN b"},
		{"yield", "CALL db.labels() YIELD label" + r(",label") + " RETURN label"},
		{"detach", "MATCH (a) " + r("DETACH DELETE a ")},
		{"semicolons", "RETURN 1" + r(";")},
		{"commas", "RETURN 1" + r(",")},
		{"colons", "MATCH (a" + r(":") + ") RETURN a"},
		{"words", "RETURN 1 AS x" + r(" a")},
		{"unfinished hops", "MATCH ()" + r("--(")[:3*min(n, 200)]},
		{"unfinished with", r("WITH 1 AS a WITH ")},
		{"arrows", "MATCH ()" + r("-->") + "() RETURN 1"},
		{"wide text", "RETURN '" + r("é漢") + "'"},
		{"badclause", r("MATCH ")},
	}
}

// liveHeap returns the bytes of the objects in use.
func liveHeap() int64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

// heldByParse does what [ParseStatement] does with query, times times, and keeps
// everything it builds until the end: the tokens, the trees, the AST and the copies of
// the text. It returns the bytes of one parse, and the estimate for it.
func heldByParse(tb testing.TB, query string, times int) (held, estimate int64) {
	tb.Helper()
	limits := Limits{MaxSteps: MaxStepsCeiling, MaxExpressionDepth: MaxExpressionDepthCeiling}
	keep := make([]any, 0, 8*times)
	once := func() {
		text := strings.Clone(query)
		stream, errs := lexText(text)
		keep = append(keep, text, stream, errs)
		if len(errs.errs) > 0 {
			return
		}
		p, _ := newParser(context.Background(), stream, antlr.PredictionModeLL)
		p.RemoveErrorListeners()
		p.BuildParseTrees = true
		first := &bailErrorStrategy{BailErrorStrategy: antlr.NewBailErrorStrategy()}
		p.SetErrorHandler(first)
		tree, err := recoverParseScript(p)
		if first.bailed || err != nil {
			// The first tree is garbage by now, and the second stage holds another one.
			stream.Seek(0)
			p, _ = newParser(context.Background(), stream, antlr.PredictionModeLL)
			limitPrediction(p, stream)
			p.RemoveErrorListeners()
			errs.stop = true
			p.AddErrorListener(errs)
			p.BuildParseTrees = true
			tree, err = recoverParseScript(p)
		}
		keep = append(keep, p, tree)
		if err != nil || len(errs.errs) > 0 {
			return
		}
		v := newVisitor(limits)
		keep = append(keep, v, v.visit(tree))
	}
	// The parser keeps what it learns of the grammar, for the process. What other texts
	// taught it only makes the collections slow.
	shared := sharedPredictions()
	shared.current.Store(shared.newTables())
	once()
	clear(keep)
	keep = keep[:0]
	before := liveHeap()
	for range times {
		once()
	}
	held = (liveHeap() - before) / int64(times)
	runtime.KeepAlive(keep)

	estimate, err := estimateParse(context.Background(), query, limits)
	if err != nil {
		tb.Fatalf("%.60s: %v", query, err)
	}
	return held, estimate
}

// TestParseMemoryEstimate measures every shape against its estimate, which must be an
// upper bound, and not a loose one for the shapes that hold the most.
func TestParseMemoryEstimate(t *testing.T) {
	env := testfw.Begin(t)
	n := 300 + env.Rand().IntN(500)
	for _, s := range parseShapes(n) {
		t.Run(s.name, func(t *testing.T) {
			testfw.Begin(t)
			held, estimate := heldByParse(t, s.text, 1)
			t.Logf("%d bytes of text: held %d, estimate %d (%.2f)", len(s.text), held, estimate, float64(estimate)/float64(held))
			if held > estimate {
				t.Errorf("%.60s…, %d times: holds %d bytes, estimated %d", s.text, n, held, estimate)
			}
			if held > 800*int64(len(s.text)) && estimate > 3*held {
				t.Errorf("%.60s…, %d times: holds %d bytes, estimated %d, more than three times that", s.text, n, held, estimate)
			}
		})
	}
}

// parseWords are the tokens [TestParseMemoryOfAnyText] puts together: one for each part a
// token can play in the grammar.
var parseWords = []string{
	"(", ")", "[", "]", "{", "}", ",", ".", ":", ";", "|", "..", "$", "=", "+=", "=~", "<", ">", "<>", "-", "+", "/", "*", "||", "^",
	"a", "b", "1", "0", "-1", "1.5", "'x'", "`c`", "null", "true",
	"MATCH", "OPTIONAL", "WHERE", "RETURN", "WITH", "AS", "UNWIND", "CREATE", "MERGE", "ON", "SET", "REMOVE", "DELETE", "DETACH",
	"ORDER", "BY", "DESC", "SKIP", "LIMIT", "UNION", "ALL", "CALL", "YIELD", "FOREACH", "IN", "IS", "NOT", "AND", "OR", "XOR",
	"STARTS", "ENDS", "CONTAINS", "CASE", "WHEN", "THEN", "ELSE", "END", "EXISTS", "COUNT", "COLLECT", "DISTINCT", "ANY",
	"reduce", "USING", "INDEX", "SCAN", "EXPLAIN", "FILTER", "FOR", "OF",
}

// TestParseMemoryOfAnyText measures random parts of up to five tokens, repeated, between
// random beginnings and ends. Most are errors, which the parser reads to the end.
func TestParseMemoryOfAnyText(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	beginnings := []string{"", "RETURN ", "RETURN [", "MATCH (a) RETURN ", "MATCH (a)", "MATCH ", "CREATE ", "WITH ", "RETURN {", "MATCH (a) SET "}
	for range testfw.AtLeast(r, 60) {
		var part strings.Builder
		for range 1 + r.IntN(5) {
			part.WriteString(parseWords[r.IntN(len(parseWords))])
			if r.IntN(3) > 0 {
				part.WriteByte(' ')
			}
		}
		text := beginnings[r.IntN(len(beginnings))] + strings.Repeat(part.String(), 200) + " RETURN 1"
		if guardInput(text) != nil {
			continue
		}
		if held, estimate := heldByParse(t, text, 1); held > estimate {
			t.Errorf("%.80s…: %d bytes of text hold %d bytes, estimated %d", text, len(text), held, estimate)
		}
	}
}

// chainPart returns a random link of a chain, or text that ends one.
func chainPart(r *rand.Rand, depth int) string {
	parts := []string{".a", ".a", "[0]", "[0]", "[..1]", "[a]", " .b", "/**/[0]", " + a", ", a", ", [0]", ":A", ".a.f(a)", "(a)", "{.a}", " IN [0]", ", true"}
	if depth > 0 && r.IntN(4) == 0 {
		return "[a" + chainPart(r, depth-1) + chainPart(r, depth-1) + "]"
	}
	if r.IntN(4) > 0 {
		return parts[r.IntN(8)] // a link
	}
	return parts[r.IntN(len(parts))]
}

// TestChainIsRefusedOnItsTokens compares the levels the tokens show with those of the
// tree, for random chains: the tokens never refuse a statement the tree allows, and they
// see every level of a plain chain.
func TestChainIsRefusedOnItsTokens(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	wide := Limits{MaxExpressionDepth: MaxExpressionDepthCeiling}
	parsed, refused := 0, 0
	for range testfw.AtLeast(r, 2000) {
		var b strings.Builder
		b.WriteString([]string{"MATCH (a) RETURN a", "MATCH (a) RETURN - -+ -a", "MATCH (a) RETURN -- -1 + a", "MATCH (a) RETURN [a", "MATCH (a) SET a", "MATCH (a) REMOVE a", "RETURN a.a", "CALL a"}[r.IntN(8)])
		for range r.IntN(12) {
			b.WriteString(chainPart(r, 2))
		}
		b.WriteString([]string{"", "]", " = 1", "() YIELD x RETURN x"}[r.IntN(4)])
		text := b.String()
		q, _, err := ParseStatementOptions(t.Context(), text, Options{Limits: wide})
		if err != nil {
			continue
		}
		parsed++
		most := 1 + r.IntN(6)
		_, err = estimateParse(t.Context(), text, Limits{MaxExpressionDepth: most})
		if err == nil {
			continue
		}
		refused++
		if depth := ast.Measure(q, MaxStepsCeiling, MaxExpressionDepthCeiling).Depth; depth <= most {
			t.Errorf("%s: %v, and its tree has %d levels", text, err, depth)
		}
		if _, _, full := ParseStatementOptions(t.Context(), text, Options{Limits: Limits{MaxExpressionDepth: most}}); full == nil || full.Error() != err.Error() {
			t.Errorf("%s: the tokens give %v, the parse %v", text, err, full)
		}
	}
	t.Logf("%d statements parsed, and %d were refused", parsed, refused)
	if parsed < 100 || refused < 20 {
		t.Errorf("only %d statements parsed, and %d were refused", parsed, refused)
	}
	// The names of a function and of a procedure are no levels, with or without brackets.
	for _, text := range []string{"RETURN a.b.c.d.e(1)", "CALL a.b.c.d.e()", "CALL a.b.c.d.e", "CALL a .b.c.d.e"} {
		if _, err := estimateParse(t.Context(), text, Limits{MaxExpressionDepth: 2}); err != nil {
			t.Errorf("%s: %v", text, err)
		}
	}
	for _, link := range []string{"[0]", ".a", "[0].a", "[..]"} {
		text := "MATCH (a) RETURN a" + strings.Repeat(link, 300)
		levels := 300 * (strings.Count(link, "[") + strings.Count(link, "a"))
		if _, err := estimateParse(t.Context(), text, Limits{MaxExpressionDepth: levels}); err != nil {
			t.Errorf("%d levels of %s, all allowed: %v", levels, link, err)
		}
		if _, err := estimateParse(t.Context(), text, Limits{MaxExpressionDepth: levels - 1}); !errors.Is(err, ErrTooComplex) {
			t.Errorf("%d levels of %s, one too many: %v", levels, link, err)
		}
	}
	// Signs are levels too (rmp #4109), and any number of plus signs is none.
	for signs, refused := range map[string]bool{
		strings.Repeat("-", DefaultMaxExpressionDepth+2):  true,
		strings.Repeat("- ", maxQueryBytes/2-10):          true,
		strings.Repeat("-", DefaultMaxExpressionDepth/10): false,
		strings.Repeat("+", 10*DefaultMaxExpressionDepth): false,
	} {
		if _, err := estimateParse(t.Context(), "RETURN "+signs+"1", Limits{}); errors.Is(err, ErrTooComplex) != refused {
			t.Errorf("%d bytes of %.2q: %v, want refused %v", len(signs), signs, err, refused)
		}
	}
}

// allocatedBy returns the bytes run allocates.
func allocatedBy(run func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	run()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// TestRefusedTextTakesNoTree pins that a chain that is too deep, and a text with an error
// at its beginning, cost their tokens and not the tree of all they hold.
func TestRefusedTextTakesNoTree(t *testing.T) {
	testfw.Begin(t)
	const n = 20_000
	for name, text := range map[string]string{
		"chain":  "WITH [0] AS a RETURN a" + strings.Repeat("[0]", n),
		"error":  "RETURN 0 0, 0" + strings.Repeat(",0", n),
		"errors": "RETURN " + strings.Repeat("null 0 , ", n),
	} {
		var err error
		allocated := allocatedBy(func() { _, err = Parse(text) })
		if err == nil {
			t.Errorf("%s: no error", name)
		}
		// 300 bytes for each token cover its slices, which grow by copying.
		if most := uint64(300 * 6 * n); allocated > most {
			t.Errorf("%s: %d bytes of text allocated %d, want at most %d", name, len(text), allocated, most)
		}
	}
}

// TestReserve pins when a parse asks for its memory, and what it does with the answer.
func TestReserve(t *testing.T) {
	testfw.Begin(t)
	no := errors.New("no room")
	for _, tc := range []struct {
		name, text string
		answer     error
		calls      int
		want       error
	}{
		{"accepted", "MATCH (n) RETURN n.a[0]", nil, 1, nil},
		{"refused", "MATCH (n) RETURN n.a[0]", no, 1, no},
		{"refused with an error in it", "MATCH (n RETURN n", no, 1, no},
		{"too deep", "RETURN a" + strings.Repeat("[0]", DefaultMaxExpressionDepth+1), nil, 0, ErrTooComplex},
		{"too many brackets", "RETURN " + strings.Repeat("(", maxNestingDepth+1), nil, 0, ErrTooComplex},
	} {
		calls, asked := 0, int64(0)
		q, _, err := ParseStatementOptions(t.Context(), tc.text, Options{Reserve: func(_ context.Context, bytes int64) error {
			calls++
			asked = bytes
			return tc.answer
		}})
		if calls != tc.calls || !errors.Is(err, tc.want) {
			t.Errorf("%s: %d calls and %v, want %d and %v", tc.name, calls, err, tc.calls, tc.want)
		}
		if calls > 0 && asked <= int64(len(tc.text)) {
			t.Errorf("%s: asked for %d bytes", tc.name, asked)
		}
		if tc.want == nil {
			if plain, err := Parse(tc.text); err != nil || !reflect.DeepEqual(q, plain) {
				t.Errorf("%s: the AST differs from that of Parse (%v)", tc.name, err)
			}
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	_, _, err := ParseStatementOptions(ctx, "RETURN 1", Options{Reserve: func(context.Context, int64) error {
		cancel()
		return nil
	}})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("a context done while the parse waited: %v", err)
	}
}

// HeldByParse is heldByParse for the tests outside the package.
var HeldByParse = heldByParse
