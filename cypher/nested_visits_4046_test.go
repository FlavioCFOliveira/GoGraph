package cypher

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// nestedConstructs is every part of the grammar that holds an expression or a query, with
// its end. A new rule of CypherParser.g4 that does gets an entry here.
var nestedConstructs = [][2]string{
	{"EXISTS{WITH ", " AS a RETURN a}"}, {"EXISTS{WITH a WHERE ", " RETURN a}"}, {"EXISTS{RETURN ", " AS x}"},
	{"EXISTS{MATCH (a) WHERE ", "}"}, {"EXISTS{(a) WHERE ", "}"}, {"EXISTS{(a {b:", "})}"}, {"EXISTS{UNWIND ", " AS a RETURN a}"},
	{"EXISTS{MATCH (a) RETURN a ORDER BY ", "}"}, {"EXISTS{RETURN 1 AS x UNION RETURN ", " AS x}"},
	{"COUNT{WITH ", " AS a RETURN a}"}, {"COUNT{MATCH (a) WHERE ", " RETURN a}"}, {"COUNT{(a)-->(b) WHERE ", "}"},
	{"COLLECT{WITH ", " AS a RETURN a}"}, {"COLLECT{RETURN ", "}"}, {"COLLECT{WITH a WHERE ", " RETURN a}"},
	{"COLLECT{WITH a ORDER BY ", " RETURN a}"}, {"COLLECT{CALL {WITH a RETURN ", " AS z} RETURN z}"},
	{"COLLECT{MATCH (b) WITH b, ", " AS a RETURN a}"}, {"COLLECT{RETURN DISTINCT ", "}"}, {"COLLECT{RETURN count(", ")}"},
	{"[x IN ", "]"}, {"[x IN a WHERE ", "]"}, {"[x IN a|", "]"}, {"[(a)-->(b) WHERE ", "|1]"}, {"[(a)-->(b)|", "]"},
	{"[(a {b:", "})-->(b)|1]"}, {"all(x IN a WHERE ", ")"}, {"any(x IN ", " WHERE x)"},
	{"reduce(z=1,x IN a|", ")"}, {"reduce(z=", ",x IN a|x)"}, {"reduce(z=1,x IN ", "|x)"},
	{"CASE WHEN ", " THEN 1 END"}, {"CASE a WHEN 1 THEN ", " END"}, {"CASE a WHEN 1 THEN 1 ELSE ", " END"},
	{"a{.b, c:", "}"}, {"{a:", "}"}, {"[", "]"}, {"a[", "]"}, {"a[..", "]"}, {"coalesce(", ")"}, {"NOT (", ")"}, {"(", " + 1)"},
}

// deepestNesting is the deepest nesting the tests compile: below the limit of the parser.
const deepestNesting = 250

// compileWork compiles q and returns what it allocated, in objects: a count that is the
// same on every host, and that a second visit of a part doubles.
func compileWork(ctx context.Context, e *Engine, q string) (objects uint64, err error) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err = e.compilePlanCacheEntryContext(ctx, q)
	runtime.ReadMemStats(&after)
	return after.Mallocs - before.Mallocs, err
}

// checkNestedWork compiles text at growing depth: twice the depth makes at most five times
// the work, a little more than its square, and the last one is at the limit of nesting. A
// walk that visits a part twice at each level does not end there.
func checkNestedWork(t *testing.T, e *Engine, name string, text func(depth int) string, levels int) {
	t.Helper()
	last := uint64(0)
	for depth := 8; depth*levels <= deepestNesting; depth *= 2 {
		q := text(depth)
		// The parser learns the nesting the first time, and again when its tables are replaced.
		work, err := compileWork(t.Context(), e, q)
		for range 2 {
			again, _ := compileWork(t.Context(), e, q)
			work = min(work, again)
		}
		if errors.Is(err, ErrStatementTooComplex) {
			if strings.Contains(err.Error(), "statement too long") {
				t.Errorf("%s at depth %d: %v, so its steps are counted more than once", name, depth, err)
			}
			return
		}
		if last > 0 && work > 5*last {
			t.Errorf("%s: %d objects at depth %d, %d at half of it", name, work, depth, last)
			return
		}
		last = work
	}
}

// TestNestedConstructsAreCompiledOnce runs every construct, around itself and around
// another one, through the whole compilation, valid and with an error inside.
func TestNestedConstructsAreCompiledOnce(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	if !InOwnProcess(t) {
		return
	}
	r := env.Rand()
	e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{MemoryBudget: -1, PlanCacheCapacity: 1})
	nest := func(a, b [2]string, inner string) func(int) string {
		return func(depth int) string {
			begin, end := strings.Repeat(a[0]+b[0], depth), strings.Repeat(b[1]+a[1], depth)
			return "WITH [1] AS a MATCH (b) RETURN " + begin + inner + end + " AS z"
		}
	}
	inners := []string{"a", "(b)-->()", "nothing"} // the last two are errors
	for _, c := range nestedConstructs {
		for _, inner := range inners {
			checkNestedWork(t, e, fmt.Sprintf("%q around %s", c[0], inner), nest(c, [2]string{}, inner), 1)
		}
	}
	pairs := testfw.AtLeast(r, 40)
	if testfw.Layer() != testfw.Short {
		pairs = 1000
	}
	for range pairs {
		a, b := nestedConstructs[r.IntN(len(nestedConstructs))], nestedConstructs[r.IntN(len(nestedConstructs))]
		checkNestedWork(t, e, fmt.Sprintf("%q and %q", a[0], b[0]), nest(a, b, inners[r.IntN(3)]), 2)
	}
}

// looksContext is done from its n-th look on, and counts the looks after it.
type looksContext struct {
	context.Context //nolint:containedctx // a context.Context implementation wraps its parent
	left, after     int
}

func (c *looksContext) Err() error {
	c.left--
	if c.left > 0 {
		return nil
	}
	c.after++
	return context.Canceled
}

// TestCompilationEndsWithItsContext ends the context at every stage of the compilation of
// a long statement: it stops there, with the error of the context, and looks often enough
// that no stage goes on for long.
func TestCompilationEndsWithItsContext(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{MemoryBudget: -1, PlanCacheCapacity: 1})
	q := "WITH [1] AS a RETURN size([0" + strings.Repeat(",1", 20_000) + "]) AS x, " +
		strings.Repeat("EXISTS{WITH ", 20) + "a" + strings.Repeat(" AS a RETURN a}", 20) + " AS y"
	const never = 1 << 40
	c := &looksContext{Context: context.Background(), left: never}
	if _, err := e.compilePlanCacheEntryContext(c, q); err != nil {
		t.Fatal(err)
	}
	looks := never - c.left
	// 40,000 tokens are read twice by the parser, once by the lexer and once by the visitor.
	if looks < 500 {
		t.Errorf("the compilation looked at its context %d times", looks)
	}
	for at := 1; at <= looks; at += max(1, looks/25) {
		c := &looksContext{Context: context.Background(), left: at}
		_, err := e.compilePlanCacheEntryContext(c, q)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("done at look %d of %d: %v", at, looks, err)
		}
		if c.after > 8 {
			t.Errorf("done at look %d of %d: %d more looks", at, looks, c.after)
		}
	}
}
