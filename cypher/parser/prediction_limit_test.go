package parser

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// readIn parses text like the stages do, with the tables of c, but without the limit of
// what is read deep ahead. It returns the tree, or the error, and the tokens read so. mode
// is that of the first stage.
func readIn(c *predictions, text string, mode int) (tree string, ahead int) {
	text, _ = rewriteShortestPath(text)
	stream, errs := lexNormalized(applyNormalizers(text))
	if len(errs.errs) > 0 {
		return fmt.Sprintf("%#v", errs.errs[0]), 0
	}
	p, reads := c.newParser(context.Background(), stream, mode)
	reads.most = math.MaxInt
	p.RemoveErrorListeners()
	p.SetErrorHandler(&bailErrorStrategy{BailErrorStrategy: antlr.NewBailErrorStrategy()})
	script, err := recoverParseScript(p)
	reads.done()
	ahead = reads.ahead
	if err != nil {
		stream.Seek(0)
		p, reads = c.newParser(context.Background(), stream, antlr.PredictionModeLL)
		reads.most = math.MaxInt
		limitPrediction(p, stream)
		errs := &errorListener{stop: true}
		p.RemoveErrorListeners()
		p.AddErrorListener(errs)
		script, err = recoverParseScript(p)
		reads.done()
		ahead = max(ahead, reads.ahead)
	}
	if err != nil {
		return fmt.Sprintf("%#v", err), ahead
	}
	return antlr.TreesStringTree(script, nil, p), ahead
}

// predictionTexts returns statements of every kind the parser meets: random nestings,
// tokens put together at random, statements of the examples, and those with a byte out.
func predictionTexts(t *testing.T) []string {
	env := testfw.Begin(t)
	r := env.Rand()
	var texts []string
	for _, s := range loadCorpus(t) {
		at := r.IntN(len(s.Text))
		texts = append(texts, s.Text, s.Text[:at]+s.Text[at+1:])
	}
	for range testfw.AtLeast(r, 60) {
		texts = append(texts, "RETURN "+nestedText(r, bracketKinds, 1+r.IntN(12)))
	}
	for range testfw.AtLeast(r, 300) {
		var b strings.Builder
		b.WriteString([]string{"RETURN ", "MATCH (a) ", "MATCH (a) WHERE "}[r.IntN(3)])
		for range 1 + r.IntN(10) {
			b.WriteString(parseWords[r.IntN(len(parseWords))] + " ")
		}
		if text := b.String(); guardInput(text) == nil {
			texts = append(texts, text)
		}
	}
	return texts
}

// checkFirstStage compares the parse whose first stage predicts with SLL with one that
// uses LL throughout, and the tokens a parse reads deep ahead with new tables and with
// tables that know the statement.
func checkFirstStage(t *testing.T, texts []string) (most int) {
	t.Helper()
	first, full := unlimited(), unlimited()
	for _, text := range texts {
		got, ahead := readIn(first, text, antlr.PredictionModeSLL)
		if want, _ := readIn(full, text, antlr.PredictionModeLL); got != want {
			t.Errorf("%s:\n got %s\nwant %s", text, got, want)
		}
		if _, again := readIn(first, text, antlr.PredictionModeSLL); again != ahead {
			t.Errorf("%s: %d tokens read ahead at first, %d with warm tables", text, ahead, again)
		}
		if _, small := readIn(newPredictions(100), text, antlr.PredictionModeSLL); small != ahead {
			t.Errorf("%s: %d tokens read ahead, %d when the tables are replaced", text, ahead, small)
		}
		most = max(most, ahead)
		for _, c := range []*predictions{first, full} {
			if c.states(c.current.Load()) > 20_000 {
				c.current.Store(c.newTables())
			}
		}
	}
	return most
}

// CheckFirstStage is checkFirstStage for the tests outside the package.
var CheckFirstStage = checkFirstStage

// MaxDeepAhead is maxDeepAhead for the tests outside the package.
const MaxDeepAhead = maxDeepAhead

// TestFirstStageChangesNoResult pins that a statement gives the same tree, or the same
// error, as with full prediction, and that what it reads ahead depends on its text alone.
func TestFirstStageChangesNoResult(t *testing.T) {
	if most := checkFirstStage(t, predictionTexts(t)); most == 0 {
		t.Error("no statement read deep ahead")
	}
}

// nestedIn returns depth nestings of k around a.
func nestedIn(k [2]string, depth int) string {
	return "RETURN " + strings.Repeat(k[0], depth) + "a" + strings.Repeat(k[1], depth)
}

// TestNestingTooComplexIsRefused pins the limit: its error, that it is the same with any
// tables, and that length alone never reaches it.
func TestNestingTooComplexIsRefused(t *testing.T) {
	testfw.Begin(t)
	comprehension := [2]string{"[x IN ", "]"}
	deepest := 0
	for depth := 1; depth <= maxNestingDepth; depth++ {
		_, err := Parse(nestedIn(comprehension, depth))
		_, again := Parse(nestedIn(comprehension, depth))
		if (err == nil) != (again == nil) {
			t.Fatalf("depth %d: %v, then %v", depth, err, again)
		}
		if err != nil {
			if !errors.Is(err, ErrTooComplex) || !strings.Contains(err.Error(), "nested brackets too complex") {
				t.Fatalf("depth %d: %v", depth, err)
			}
			break
		}
		deepest = depth
	}
	t.Logf("%d comprehensions around one another are accepted", deepest)
	if deepest < 20 || deepest > 60 {
		t.Errorf("%d comprehensions around one another are accepted", deepest)
	}
	for name, text := range map[string]string{
		"list in a comprehension": "RETURN [x IN [0" + strings.Repeat(",1", 20_000) + "] WHERE x > 1 | x]",
		"list in brackets":        "RETURN ((((([0" + strings.Repeat(",1", 20_000) + "])))))",
		"long pattern":            "MATCH (a)" + strings.Repeat("-[:R {k: [1, 2]}]->(:B {l: 1})", 1000) + " RETURN a",
		"many comprehensions":     "RETURN [0" + strings.Repeat(",[x IN [y IN [1, 2] | y] | x]", 200) + "]",
		"nested, side by side":    "RETURN [0" + strings.Repeat(", reduce(s = 0, x IN [f(g([1]))] | s)", 500) + "]",
		"parentheses":             "RETURN " + strings.Repeat("(", 250) + "1" + strings.Repeat(")", 250),
		"lists":                   "RETURN " + strings.Repeat("[", 250) + strings.Repeat("]", 250),
	} {
		if _, err := Parse(text); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, errs := ParseStrict(nestedIn(comprehension, 200)); len(errs) != 1 || !errors.Is(errs[0], ErrTooComplex) {
		t.Errorf("ParseStrict: %v", errs)
	}
}

// TestNestedSubqueriesAreVisitedOnce counts the nodes the visitor and [ast.Walk] visit for
// subqueries around one another: some more for each level, not twice as many.
func TestNestedSubqueriesAreVisitedOnce(t *testing.T) {
	testfw.Begin(t)
	for _, k := range [][2]string{
		{"EXISTS{WITH ", " AS a RETURN a}"}, {"COLLECT{WITH ", " AS a RETURN a}"}, {"COUNT{RETURN ", " AS a}"},
		{"COLLECT{RETURN ", "}"}, {"COLLECT{MATCH (b) WITH ", " AS a RETURN a}"},
	} {
		for _, inner := range []string{"a", "(a)-->(b)"} { // the second one is an error of the visitor
			visits := func(depth int) (visitor uint32, walked int) {
				text := "RETURN " + strings.Repeat(k[0], depth) + inner + strings.Repeat(k[1], depth)
				stream, _ := lexNormalized(applyNormalizers(text))
				p, _ := newParser(context.Background(), stream, antlr.PredictionModeSLL)
				tree, err := recoverParseScript(p)
				if err != nil {
					t.Fatal(err)
				}
				v := newVisitor(Limits{})
				if q, ok := v.visit(tree).(ast.Query); ok {
					for range ast.Walk(q) {
						walked++
					}
				} else if inner == "a" {
					t.Fatalf("%s: not a query", text)
				}
				return v.visits, walked
			}
			v5, w5 := visits(5)
			v15, w15 := visits(15)
			if v15 > 4*v5 || w15 > 4*max(w5, 1) {
				t.Errorf("%s around %s: 5 levels take %d and %d visits, 15 take %d and %d", k[0], inner, v5, w5, v15, w15)
			}
		}
	}
}

// TestVisitorStopsWithItsContext pins that the walk of a long tree ends with the context.
func TestVisitorStopsWithItsContext(t *testing.T) {
	testfw.Begin(t)
	stream, _ := lexNormalized("RETURN [0" + strings.Repeat(",1", 5000) + "]")
	p, _ := newParser(context.Background(), stream, antlr.PredictionModeSLL)
	tree, err := recoverParseScript(p)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	v := newVisitor(Limits{})
	v.ctx = ctx
	if _, ok := v.visit(tree).(*SemaError); !ok || v.visits > 2*visitStep {
		t.Errorf("the walk went on for %d nodes", v.visits)
	}
}

// TestDeepReadStopsWithItsContext pins that a parse looks at its context at every token it
// reads deep ahead, which are the slow ones.
func TestDeepReadStopsWithItsContext(t *testing.T) {
	testfw.Begin(t)
	stream, _ := lexNormalized(nestedIn([2]string{"[x IN ", "]"}, 20))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	p, reads := newParser(ctx, stream, antlr.PredictionModeSLL)
	if _, err := recoverParseScript(p); !errors.Is(err, context.Canceled) || reads.ahead > 1 {
		t.Errorf("%v after %d tokens", err, reads.ahead)
	}
}
