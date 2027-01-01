package parser

import (
	"context"
	"strings"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// fullContext counts the tokens the parser reads in predictions with full context, which
// it repeats at every decision: the others are cached.
type fullContext struct {
	*antlr.DefaultErrorListener
	read int
}

func (c *fullContext) ReportAmbiguity(_ antlr.Parser, _ *antlr.DFA, start, stop int, _ bool, _ *antlr.BitSet, _ *antlr.ATNConfigSet) {
	c.read += stop - start + 1
}

func (c *fullContext) ReportContextSensitivity(_ antlr.Parser, _ *antlr.DFA, start, stop, _ int, _ *antlr.ATNConfigSet) {
	c.read += stop - start + 1
}

// nested is opening×n + inner + closing×n.
func nested(prefix, opening, inner, closing, suffix string) func(int) string {
	return func(n int) string {
		return prefix + strings.Repeat(opening, n) + inner + strings.Repeat(closing, n) + suffix
	}
}

// nestings are the constructs of the grammar that hold one another.
var nestings = map[string]func(n int) string{
	"case then":       nested("RETURN ", "CASE WHEN true THEN ", "1", " END", " AS x"),
	"case when":       nested("RETURN ", "CASE WHEN ", "true", " THEN 1 END", " AS x"),
	"case else":       nested("RETURN ", "CASE WHEN true THEN 1 ELSE ", "1", " END", " AS x"),
	"case subject":    nested("RETURN ", "CASE ", "1", " WHEN 1 THEN 1 END", " AS x"),
	"case of subject": nested("RETURN ", "CASE (1) WHEN 1 THEN ", "1", " END", " AS x"),
	"case not closed": nested("RETURN ", "CASE WHEN true THEN ", "1", "", ""),
	"case one end short": func(n int) string {
		return "RETURN " + strings.Repeat("CASE WHEN true THEN ", n) + "1" + strings.Repeat(" END", n-1)
	},
	"not":                   nested("RETURN ", "NOT (", "true", ")", ""),
	"not not closed":        nested("RETURN ", "NOT (", "true", "", ""),
	"quantifier source":     nested("RETURN ", "all(x IN ", "[]", ")", ""),
	"quantifier not closed": nested("RETURN ", "any(x IN ", "[]", "", ""),
	"quantifier where":      nested("RETURN ", "none(x IN [1] WHERE ", "true", ")", ""),
	"call":                  nested("", "CALL{", "RETURN 1 AS x", "}RETURN x", ""),
	"exists":                nested("RETURN ", "EXISTS{MATCH() WHERE ", "true", "}", ""),
	"exists pattern":        nested("RETURN ", "EXISTS{() WHERE ", "true", "}", ""),
	"count":                 nested("RETURN ", "COUNT{() WHERE 1=", "1", "}", ""),
	"collect":               nested("RETURN ", "COLLECT{RETURN ", "1", "}", ""),
	"list source":           nested("RETURN ", "[i IN ", "[1]", "|i]", ""),
	"list projection":       nested("RETURN ", "[i IN [1]|", "1", "]", ""),
	"pattern projection":    nested("RETURN ", "[()-->()|", "1", "]", ""),
	"pattern where":         nested("RETURN ", "[()-->() WHERE ", "true", "|1]", ""),
	"reduce":                nested("RETURN ", "reduce(a=1,x IN [1]|", "1", ")", ""),
	"reduce start":          nested("RETURN ", "reduce(a=", "1", ",x IN [1]|1)", ""),
	"function":              nested("RETURN ", "abs(", "1", ")", ""),
	"quantifier function":   nested("RETURN ", "all(", "1", ")", ""),
	"exists function":       nested("RETURN ", "exists(", "a.b", ")", ""),
	"map projection":        nested("RETURN ", "a{b:", "1", "}", ""),
	"map":                   nested("RETURN ", "{a:", "1", "}", ""),
	"list":                  nested("RETURN ", "[", "", "]", ""),
	"parentheses":           nested("RETURN ", "(", "1", ")", ""),
	"open parentheses":      nested("RETURN ", "(", "a", "", ""),
	"pattern parentheses":   nested("MATCH (a) WHERE ", "(", "(a)-->()", ")", " RETURN 1"),
	"path parentheses":      nested("MATCH ", "(", "()", ")", " RETURN 1"),
	"subscripts":            nested("RETURN ", "a[", "0", "]", ""),
	"minus":                 nested("RETURN ", "-(", "1", ")", ""),
	"minus signs":           nested("RETURN ", "- -(", "1", ")", ""),
	"not not":               nested("RETURN ", "NOT NOT (", "true", ")", ""),
	"shortest path":         nested("MATCH p=shortestPath(", "(", "(a)-->()", ")", ") RETURN 1"),
	"foreach":               nested("", "FOREACH(i IN [1]|", "CREATE()", ")", ""),
}

// fullContextTokens parses text as [parseStatement] does and returns the tokens both
// stages read in predictions with full context.
func fullContextTokens(text string) int {
	stream, _ := lexText(text)
	counted := &fullContext{}
	for stage := range 2 {
		stream.Seek(0)
		p, _ := newParser(context.Background(), stream, antlr.PredictionModeLL)
		p.RemoveErrorListeners()
		p.AddErrorListener(counted)
		handler := &bailErrorStrategy{BailErrorStrategy: antlr.NewBailErrorStrategy()}
		if stage == 0 {
			p.SetErrorHandler(handler)
		} else {
			limitPrediction(p, stream)
		}
		if _, err := recoverParseScript(p); err == nil && !handler.bailed {
			break
		}
	}
	return counted.read
}

// TestNestedConstructsParseInLinearTime counts, for each construct at two depths, the
// tokens read in predictions with full context. Such a prediction carries a
// configuration for each level at each token: when each level read to the end of the
// outermost one, as CASE, NOT and all(x IN …) did, 240 of them took ten seconds.
func TestNestedConstructsParseInLinearTime(t *testing.T) {
	testfw.Begin(t)
	const depth = 60
	for name, text := range nestings {
		short, long := fullContextTokens(text(depth)), fullContextTokens(text(2*depth))
		if long > 5*short/2+20 {
			t.Errorf("%s: %d tokens at depth %d and %d at %d", name, short, depth, long, 2*depth)
		}
	}
}

// TestKeywordsStayNames pins that a word the first stage reads as a keyword is still a
// name where the statement needs it to be one.
func TestKeywordsStayNames(t *testing.T) {
	testfw.Begin(t)
	many := strings.Repeat("CASE WHEN NOT (true) THEN 1 END, ", maxPredictedKeywords)
	for text, valid := range map[string]bool{
		"WITH 1 AS case RETURN case":                                           true,
		"WITH 1 AS case RETURN CASE case WHEN 1 THEN 2 END AS x":               true,
		"WITH 1 AS case RETURN CASE WHEN true THEN case WHEN false THEN 1 END": true,
		"WITH 1 AS not RETURN not":                                             true,
		"RETURN not(true) AS x":                                                true,
		"RETURN NOT NOT true AS x":                                             true,
		"WITH [1] AS any RETURN any(x IN any WHERE x = 1) AS y":                true,
		"RETURN any(x IN [1], 2) AS y":                                         true,
		"RETURN all(1 IN [1]) AS y":                                            true,
		"WITH 1 AS `case` RETURN " + many + "`case`":                           true,
		"WITH 1 AS case RETURN " + many + "case":                               false,
	} {
		_, err := Parse(text)
		if (err == nil) != valid {
			t.Errorf("%.80s: %v, want valid %v", text, err, valid)
		}
	}
}

// TestEagerKeywordsGiveTheSameTree compares the first stage with the prediction it leaves
// out, on statements that combine the words at random.
func TestEagerKeywordsGiveTheSameTree(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	var expression func(depth int) string
	expression = func(depth int) string {
		if depth == 0 {
			return testfw.Pick(r, []string{"1", "true", "a", "case", "not", "any", "all", "[a]", "null", "a.case", "end", "when"})
		}
		e := func() string { return expression(r.IntN(depth)) }
		switch r.IntN(9) {
		case 0:
			return "CASE WHEN " + e() + " THEN " + e() + " ELSE " + e() + " END"
		case 1:
			return "CASE " + e() + " WHEN " + e() + " THEN " + e() + " END"
		case 2:
			return "NOT (" + e() + ")"
		case 3:
			return "NOT " + e()
		case 4:
			return testfw.Pick(r, []string{"all", "ANY", "none", "single"}) + "(x IN " + e() + testfw.Pick(r, []string{"", " WHERE " + e()}) + ")"
		case 5:
			return testfw.Pick(r, []string{"all", "not", "case", "abs"}) + "(" + e() + ")"
		case 6:
			return "(" + e() + " AND " + e() + ")"
		case 7:
			return "[" + e() + ", " + e() + "]"
		default:
			return e() + " = " + e()
		}
	}
	accepted, first := 0, 0
	for range testfw.AtLeast(r, 1500) {
		text := "MATCH (a) RETURN " + expression(4) + " AS x"
		stream, _ := lexText(text)
		predicted, _ := newParser(context.Background(), stream, antlr.PredictionModeLL)
		predicted.RemoveErrorListeners()
		errs := &errorListener{}
		predicted.AddErrorListener(errs)
		want, werr := recoverParseScript(predicted)
		tree, _, err := parseAcceptingStreamContext(context.Background(), text, Limits{}, nil)
		if err == nil {
			first++
			if werr != nil || len(errs.errs) > 0 {
				t.Errorf("%s: only the first stage accepts it", text)
				continue
			}
			if got, want := antlr.TreesStringTree(tree, nil, predicted), antlr.TreesStringTree(want, nil, predicted); got != want {
				t.Errorf("%s:\n got %s\nwant %s", text, got, want)
			}
		}
		if _, perr := Parse(text); werr == nil && len(errs.errs) == 0 {
			accepted++
			if err != nil && perr != nil && !strings.Contains(perr.Error(), "sema error") {
				t.Errorf("%s: %v, but the prediction accepts it", text, perr)
			}
		}
	}
	if accepted < 200 || first < 200 || first == accepted {
		t.Errorf("%d statements accepted, %d by the first stage: the comparison proves little", accepted, first)
	}
}
