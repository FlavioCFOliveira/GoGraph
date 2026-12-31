package parser

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser/gen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// outcome is all that a parse gives its caller.
type outcome struct {
	tree ast.Query
	mode PlanMode
	err  error
}

func parseWith(ctx context.Context, text string, opts Options, pool *sync.Pool) outcome {
	q, mode, err := parseStatementPooled(ctx, text, opts, pool)
	return outcome{q, mode, err}
}

// looks is a context that is done after its n-th look.
type looks struct {
	context.Context //nolint:containedctx // a context itself
	n               *atomic.Int64
}

func (l looks) Err() error {
	if l.n.Add(-1) < 0 {
		return context.Canceled
	}
	return nil
}

func doneAfter(n int) (looks, *atomic.Int64) {
	left := new(atomic.Int64)
	left.Store(int64(n))
	return looks{context.Background(), left}, left
}

// checkReusedContexts parses texts in random order with contexts that earlier parses had,
// between parses that fail, that a limit refuses and that a context ends at any place, and
// compares each outcome with that of a parse with new contexts. It compares all of them
// again at the end, when their contexts have served many other statements.
func checkReusedContexts(t *testing.T, r *rand.Rand, texts []string) {
	t.Helper()
	made := 0
	pool := &sync.Pool{New: func() any { made++; return new(gen.Contexts) }}
	want, got := make([]outcome, len(texts)), make([]outcome, len(texts))
	accepted, failed, refused, cancelled := 0, 0, 0, 0
	reused, unfinished := 0, 0 // the parses that took their contexts from the pool, and those of them without an AST
	parsePooled := func(ctx context.Context, text string, opts Options) outcome {
		o := parseWith(ctx, text, opts, pool)
		reused++
		if o.err != nil {
			unfinished++
		}
		return o
	}
	for _, i := range r.Perm(len(texts)) {
		text := texts[i]
		want[i] = parseWith(t.Context(), text, Options{}, nil)
		switch r.IntN(4) {
		case 0: // the text ends too early
			cut := text[:r.IntN(len(text)+1)]
			w, g := parseWith(t.Context(), cut, Options{}, nil), parsePooled(t.Context(), cut, Options{})
			if !reflect.DeepEqual(w, g) {
				t.Fatalf("%q:\n  used contexts: %v, %v\n  new contexts:  %v, %v", cut, g.tree, g.err, w.tree, w.err)
			}
			if g.err != nil {
				failed++
			}
		case 1: // over a limit
			opts := Options{Limits: Limits{MaxExpressionDepth: 1 + r.IntN(3), MaxSteps: 1 + r.IntN(4)}}
			w, g := parseWith(t.Context(), text, opts, nil), parsePooled(t.Context(), text, opts)
			if !reflect.DeepEqual(w, g) {
				t.Fatalf("%q under %+v:\n  used contexts: %v, %v\n  new contexts:  %v, %v", text, opts.Limits, g.tree, g.err, w.tree, w.err)
			}
			if errors.Is(g.err, ErrTooComplex) {
				refused++
			}
		case 2: // a context that is done somewhere in the parse
			ctx, left := doneAfter(1 << 30)
			_ = parseWith(ctx, text, Options{}, nil)
			ctx, _ = doneAfter(r.IntN(int(1<<30 - left.Load())))
			g := parsePooled(ctx, text, Options{})
			switch {
			case errors.Is(g.err, context.Canceled) && g.tree == nil:
				cancelled++
			case !reflect.DeepEqual(g, want[i]): // it ended before it looked, or by its own error
				t.Fatalf("%q: a parse whose context is done gave %v, %v", text, g.tree, g.err)
			}
		}
		got[i] = parsePooled(t.Context(), text, Options{})
		if got[i].err == nil {
			accepted++
		}
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Fatalf("%q:\n  used contexts: %v, %v\n  new contexts:  %v, %v", text, got[i].tree, got[i].err, want[i].tree, want[i].err)
		}
	}
	for i := range texts {
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Fatalf("%q: later parses changed the outcome to %v, %v", texts[i], got[i].tree, got[i].err)
		}
		if where := refersToParser(reflect.ValueOf(&got[i]), "outcome", map[visited]bool{}); where != "" {
			t.Fatalf("%q: %s", texts[i], where)
		}
	}
	t.Logf("%d statements, %d accepted; between them %d failed, %d refused, %d cancelled; %d sets of contexts", len(texts), accepted, failed, refused, cancelled, made)
	if len(texts) >= 100 && (failed == 0 || refused == 0 || cancelled == 0) {
		t.Error("a kind of unfinished parse never came between")
	}
	// An unfinished parse costs a set, and under the race detector a pool drops a fourth of
	// what it gets.
	if most := unfinished + (reused-unfinished)/2; len(texts) >= 100 && made > most {
		t.Errorf("%d sets of contexts for %d parses, %d of them unfinished: they were hardly used again", made, reused, unfinished)
	}
}

// CheckReusedContexts is checkReusedContexts for the tests outside the package.
var CheckReusedContexts = checkReusedContexts

type visited struct {
	at  uintptr
	typ reflect.Type
}

// refersToParser returns where v refers to a type of the ANTLR runtime or of the generated
// parser, or "".
func refersToParser(v reflect.Value, path string, seen map[visited]bool) string {
	if pkg := v.Type().PkgPath(); strings.Contains(pkg, "antlr") || strings.HasSuffix(pkg, "parser/gen") {
		return path + " is a " + v.Type().String()
	}
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			return ""
		}
		at := visited{v.Pointer(), v.Type()}
		if seen[at] {
			return ""
		}
		seen[at] = true
		return refersToParser(v.Elem(), path, seen)
	case reflect.Interface:
		if !v.IsNil() {
			return refersToParser(v.Elem(), path, seen)
		}
	case reflect.Struct:
		for i := range v.NumField() {
			if where := refersToParser(v.Field(i), path+"."+v.Type().Field(i).Name, seen); where != "" {
				return where
			}
		}
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			if where := refersToParser(v.Index(i), path+"[]", seen); where != "" {
				return where
			}
		}
	case reflect.Map, reflect.Func, reflect.Chan, reflect.UnsafePointer:
		return path + " is a " + v.Type().String() + ", which this check does not read"
	}
	return ""
}

// parserTestStatements returns the statements of the tests of this package.
func parserTestStatements(t *testing.T) (texts []string) {
	t.Helper()
	for _, s := range loadCorpus(t) {
		texts = append(texts, s.Text)
	}
	for _, v := range twoStageValid {
		texts = append(texts, v.query)
	}
	for _, q := range benchQueries {
		texts = append(texts, q.query)
	}
	return append(texts, predictionTexts(t)...)
}

// TestReusedContextsChangeNoResult_4255 runs the check over the statements of the tests of
// this package; TestReusedContextsOverTheTCK_4255 over the others.
func TestReusedContextsChangeNoResult_4255(t *testing.T) {
	env := testfw.Begin(t)
	checkReusedContexts(t, env.Rand(), parserTestStatements(t))
}

// TestReusedContextsLongStatement_4255 parses statements with more contexts than are kept,
// each between short ones.
func TestReusedContextsLongStatement_4255(t *testing.T) {
	env := testfw.Begin(t)
	texts := make([]string, 0, 36)
	for i := range 12 {
		n := gen.MaxKeptContexts/30 + env.Rand().IntN(gen.MaxKeptContexts/5)
		texts = append(texts,
			fmt.Sprintf("RETURN [%s] AS l%d", repeatNumbered(n, "#", ", "), i),
			fmt.Sprintf("CREATE %s", repeatNumbered(n, "(:N {k: #})", ", ")),
			fmt.Sprintf("RETURN %d AS x", i))
	}
	checkReusedContexts(t, env.Rand(), texts)
}

// TestReusedContextsWithParallelParses_4255 parses with many goroutines through the entry
// points of the package, which share the idle contexts. Some parses end at a done context.
func TestReusedContextsWithParallelParses_4255(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	texts := parserTestStatements(t)
	r.Shuffle(len(texts), func(i, j int) { texts[i], texts[j] = texts[j], texts[i] })
	texts = texts[:min(len(texts), testfw.AtLeast(r, 60))]
	want := make([]outcome, len(texts))
	for i, text := range texts {
		want[i] = parseWith(t.Context(), text, Options{}, nil)
	}
	var wg sync.WaitGroup
	for range 8 {
		r := rand.New(rand.NewPCG(r.Uint64(), r.Uint64())) //nolint:gosec // G404: a test's own order
		wg.Go(func() {
			got := make([]outcome, len(texts))
			for _, i := range r.Perm(len(texts)) {
				if r.IntN(4) == 0 {
					ctx, _ := doneAfter(r.IntN(20))
					_, _, _ = ParseStatementContext(ctx, texts[i]) // its outcome depends on the moment
				}
				q, mode, err := ParseStatement(texts[i])
				got[i] = outcome{q, mode, err}
			}
			for i := range texts {
				if !reflect.DeepEqual(got[i], want[i]) {
					t.Errorf("%q: %v, %v; alone: %v, %v", texts[i], got[i].tree, got[i].err, want[i].tree, want[i].err)
					return
				}
			}
		})
	}
	wg.Wait()
}

// TestUnfinishedParseGivesNoContextsBack_4255 checks which parses return their contexts:
// those that give an AST from the first stage, and no other one.
func TestUnfinishedParseGivesNoContextsBack_4255(t *testing.T) {
	_ = testfw.Begin(t)
	for _, c := range []struct {
		name string
		text string
		opts Options
		back bool
	}{
		{"accepted", "MATCH (n) RETURN n", Options{}, true},
		{"syntax error", "MATCH (n RETURN n", Options{}, false},
		{"error of the walk", "RETURN 9223372036854775808", Options{}, false},
		{"over a limit", "RETURN ((1 + 2) + 3) + 4", Options{Limits: Limits{MaxExpressionDepth: 1}}, false},
	} {
		// A pool may drop what it gets, so one return in some tries is enough.
		came := false
		for range 100 {
			taken, pool := new(gen.Contexts), new(sync.Pool)
			pool.New = func() any { return taken }
			o := parseWith(t.Context(), c.text, c.opts, pool)
			if (o.err == nil) != c.back {
				t.Fatalf("%s: %v", c.name, o.err)
			}
			pool.New = nil
			if pool.Get() != nil {
				came = true
				break
			}
		}
		if came != c.back {
			t.Errorf("%s: contexts came back: %v, want %v", c.name, came, c.back)
		}
	}
}

// TestCancelledParseGivesNoContextsBack_4255 ends a parse at each of its looks at the
// context in turn. The contexts never come back once the parse has taken them.
func TestCancelledParseGivesNoContextsBack_4255(t *testing.T) {
	_ = testfw.Begin(t)
	const text = "MATCH (n)-[r:R]->(m) WHERE n.a = 1 AND m.b IN [1, 2, 3] RETURN n.a AS a, m"
	began := 0
	for n := 0; ; n++ {
		ctx, _ := doneAfter(n)
		taken, pool := new(gen.Contexts), new(sync.Pool)
		pool.New = func() any { began++; return taken }
		o := parseWith(ctx, text, Options{}, pool)
		pool.New = nil
		if o.err == nil {
			break // it looks fewer than n times
		}
		if !errors.Is(o.err, context.Canceled) || o.tree != nil {
			t.Fatalf("done after %d looks: %v, %v", n, o.tree, o.err)
		}
		if pool.Get() != nil {
			t.Fatalf("done after %d looks: the contexts came back", n)
		}
	}
	if began < 5 {
		t.Fatalf("only %d parses ended after they had taken their contexts", began)
	}
}
