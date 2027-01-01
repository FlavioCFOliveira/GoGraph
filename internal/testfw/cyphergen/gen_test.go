package cyphergen

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/cypher/sema"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/model"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestGenFullParses generates 10 000 Full queries over random schemas and
// checks that every one parses, supplies exactly the parameters it
// references and calls only registered functions, and that the profile
// reaches every construct it promises.
//
// The 10 000 queries run as four parallel subtests of 2 500, each with its
// own generator forked from the test's, so the package stays within its
// short-layer budget under -race.
func TestGenFullParses(t *testing.T) {
	env := testfw.Begin(t)
	var (
		mu sync.Mutex
		c  = map[string]int{}
	)
	t.Run("chunks", func(t *testing.T) {
		for chunk := range 4 {
			r := env.Fork()
			t.Run(strconv.Itoa(chunk), func(t *testing.T) {
				t.Parallel()
				local := map[string]int{}
				var s Schema
				for i := range 2500 {
					if i%250 == 0 {
						s = randomSchema(t, r)
					}
					q, params := Gen(r, s, Full)
					tree := mustParse(t, q)
					checkParams(t, q, tree, params)
					checkFunctions(t, q, tree)
					cover(local, tree)
				}
				mu.Lock()
				defer mu.Unlock()
				for k, v := range local {
					c[k] += v
				}
			})
		}
	})
	for _, want := range []string{
		"Match", "OptionalMatch", "With", "Unwind", "MultiQuery", "Call", "Create", "Merge", "MERGE ON",
		"Set", "Remove", "Delete", "DetachDelete", "CaseExpression", "ListComprehension",
		"PatternComprehension", "ReduceExpr", "SubscriptExpr", "SliceExpr", "LabelPredicate", "MapLiteral",
		"shortestPath", "allShortestPaths", "varLength", "DISTINCT", "ORDER BY", "SKIP", "LIMIT",
		"fn:any", "fn:all", "fn:none", "fn:single", "fn:date", "fn:point", "fn:duration", "fn:size",
		"fn:tostring", "fn:keys", "fn:nodes", "fn:percentilecont", "op:=~", "op:STARTS WITH", "op:%",
	} {
		if c[want] == 0 {
			t.Errorf("Full never generated %s", want)
		}
	}
	t.Logf("Full coverage: %d constructs", len(c))
}

// TestGenFragmentOnly generates Fragment queries and checks that each parses,
// holds only Fragment constructs, projects id() of every entity column under
// ORDER BY, and that the profile reaches every Fragment construct.
func TestGenFragmentOnly(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	c := map[string]int{}
	var s Schema
	for i := range 4000 {
		if i%200 == 0 {
			s = randomSchema(t, r)
		}
		q, params := Gen(r, s, Fragment)
		tree := mustParse(t, q)
		checkParams(t, q, tree, params)
		if v := fragmentViolation(tree); v != "" {
			t.Fatalf("Fragment query holds %s:\n%s", v, q)
		}
		if v := orderWithoutID(tree); v != "" {
			t.Fatalf("Fragment ORDER BY without id(%s):\n%s", v, q)
		}
		cover(c, tree)
	}
	for _, want := range []string{
		"Match", "Where", "Return", "Create", "Merge", "Set", "Remove", "Delete", "DetachDelete", "Parameter",
		"varLength", "DISTINCT", "ORDER BY", "SKIP", "LIMIT", "op:IN", "op:IS NULL", "op:IS NOT NULL",
		"op:AND", "op:OR", "op:XOR", "op:NOT", "op:<=", "fn:id", "fn:count", "fn:sum", "fn:min", "fn:max",
		"fn:avg", "fn:collect",
	} {
		if c[want] == 0 {
			t.Errorf("Fragment never generated %s", want)
		}
	}
}

// orderWithoutID returns the variable of the first RETURN item that projects
// a bare variable under an ORDER BY with no id() item of that variable.
func orderWithoutID(tree ast.Query) string {
	sq, ok := tree.(*ast.SingleQuery)
	if !ok || sq.Return == nil || len(sq.Return.Projection.OrderBy) == 0 {
		return ""
	}
	ids := map[string]bool{}
	var bare []string
	for _, it := range sq.Return.Projection.Items {
		switch e := it.Expr.(type) {
		case *ast.Variable:
			bare = append(bare, e.Name)
		case *ast.FunctionInvocation:
			if strings.EqualFold(e.Name, "id") && len(e.Args) == 1 {
				if v, ok := e.Args[0].(*ast.Variable); ok {
					ids[v.Name] = true
				}
			}
		}
	}
	for _, b := range bare {
		if !ids[b] {
			return b
		}
	}
	return ""
}

// TestGenAdversarialParses checks that Adversarial queries parse and that
// they reach the extremes the profile promises: identifiers in backticks,
// nesting beyond 50 levels, string literals over 1 KiB and integers beyond
// 2^62 in magnitude.
func TestGenAdversarialParses(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	var (
		maxDepth, maxStr int
		maxInt           uint64
	)
	var s Schema
	for i := range 300 {
		if i%50 == 0 {
			s = randomSchema(t, r)
		}
		q, params := Gen(r, s, Adversarial)
		tree := mustParse(t, q)
		checkParams(t, q, tree, params)
		maxDepth = max(maxDepth, bracketDepth(q))
		for n := range ast.Walk(tree) {
			switch n := n.(type) {
			case *ast.StringLiteral:
				maxStr = max(maxStr, len(n.Value))
			case *ast.IntLiteral:
				maxInt = max(maxInt, absU(n.Value))
			}
		}
	}
	if maxDepth < 50 {
		t.Errorf("deepest nesting %d, want at least 50", maxDepth)
	}
	if maxStr < 1024 {
		t.Errorf("longest string literal %d bytes, want at least 1024", maxStr)
	}
	if maxInt < 1<<62 {
		t.Errorf("largest integer magnitude %d, want at least 2^62", maxInt)
	}
	t.Logf("Adversarial: depth %d, string %d bytes, |int| %d", maxDepth, maxStr, maxInt)
}

func absU(i int64) uint64 {
	if i < 0 {
		return uint64(-(i + 1)) + 1
	}
	return uint64(i)
}

// bracketDepth returns the deepest nesting of (, [ and { outside string
// literals and backtick names.
func bracketDepth(q string) int {
	depth, best := 0, 0
	var quote byte
	for i := 0; i < len(q); i++ {
		c := q[i]
		switch {
		case quote != 0:
			if c == '\\' && quote == '\'' {
				i++
			} else if c == quote {
				quote = 0
			}
		case c == '\'' || c == '`':
			quote = c
		case c == '(' || c == '[' || c == '{':
			depth++
			best = max(best, depth)
		case c == ')' || c == ']' || c == '}':
			depth--
		}
	}
	return best
}

// TestGenDeterministic checks that the same generator state yields the same
// text and parameters, for every profile and for GenInvalid.
func TestGenDeterministic(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	s := randomSchema(t, r)
	for _, p := range []Profile{Fragment, Full, Adversarial} {
		t.Run(p.String(), func(t *testing.T) {
			distinct := map[string]bool{}
			for range 100 {
				a, b := r.Uint64(), r.Uint64()
				q1, p1 := Gen(rand.New(rand.NewPCG(a, b)), s, p) //nolint:gosec // G404: seeded reproducible generator
				q2, p2 := Gen(rand.New(rand.NewPCG(a, b)), s, p) //nolint:gosec // G404: seeded reproducible generator
				if q1 != q2 || !reflect.DeepEqual(p1, p2) {
					t.Fatalf("seed %x:%x is not deterministic:\n%s\n%s", a, b, q1, q2)
				}
				distinct[q1] = true
			}
			if len(distinct) < 90 {
				t.Errorf("100 seeds gave %d distinct queries", len(distinct))
			}
		})
	}
	t.Run("Invalid", func(t *testing.T) {
		for range 100 {
			a, b := r.Uint64(), r.Uint64()
			q1, p1, d1 := GenInvalid(rand.New(rand.NewPCG(a, b)), s) //nolint:gosec // G404: seeded reproducible generator
			q2, p2, d2 := GenInvalid(rand.New(rand.NewPCG(a, b)), s) //nolint:gosec // G404: seeded reproducible generator
			if q1 != q2 || d1 != d2 || !reflect.DeepEqual(p1, p2) {
				t.Fatalf("seed %x:%x is not deterministic", a, b)
			}
		}
	})
}

// TestSchemaOf checks the Schema of a hand-built model version.
func TestSchemaOf(t *testing.T) {
	_ = testfw.Begin(t)
	m := model.New[string, int64]()
	tx := m.Begin()
	steps := []error{
		tx.CreateNode(0, []string{"B", "A"}, []paged.Property{{Key: "x", Value: value.Int64Value(1)}, {Key: "y", Value: value.StringValue("s")}}),
		tx.CreateNode(1, []string{"A"}, []paged.Property{{Key: "x", Value: value.Float64Value(1.5)}}),
		tx.CreateRel(0, 0, 1, "T", 0, []paged.Property{{Key: "w", Value: value.BoolValue(true)}}),
	}
	if err := errors.Join(steps...); err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	ix := paged.IndexSpec{Name: "i1", Token: "A", PropKey: "x", Entity: record.SchemaNodes, Kind: 2}
	if _, err := m.CreateIndex(ix); err != nil {
		t.Fatal(err)
	}
	v, _ := m.At(m.Version())
	got := SchemaOf(v)
	want := Schema{
		Labels:   []string{"A", "B"},
		RelTypes: []string{"T"},
		PropKeys: []PropKey{
			{Name: "w", Kinds: []value.PropertyKind{value.PropBool}, Samples: []value.PropertyValue{value.BoolValue(true)}},
			{Name: "x", Kinds: []value.PropertyKind{value.PropInt64, value.PropFloat64}, Samples: []value.PropertyValue{value.Int64Value(1), value.Float64Value(1.5)}},
			{Name: "y", Kinds: []value.PropertyKind{value.PropString}, Samples: []value.PropertyValue{value.StringValue("s")}},
		},
		Indexes: []paged.IndexSpec{ix},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("SchemaOf = %+v, want %+v", got, want)
	}
	empty, _ := model.New[string, int64]().At(0)
	if s := SchemaOf(empty); s.Labels != nil || s.RelTypes != nil || s.PropKeys != nil || s.Indexes != nil {
		t.Fatalf("SchemaOf(empty) = %+v", s)
	}
}

// TestLexRoundTrip checks that string, integer and float literals and
// identifiers read back, through the parser, as the values written.
func TestLexRoundTrip(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	kinds := []randgen.StringKind{randgen.ASCII, randgen.UTF8, randgen.RealisticBlock}
	item := func(q string) ast.Expression {
		return mustParse(t, q).(*ast.SingleQuery).Return.Projection.Items[0].Expr
	}
	for range 500 {
		s := randgen.String(r, kinds[r.IntN(len(kinds))], 300)
		if e, ok := item("RETURN " + quoteString(s) + " AS x").(*ast.StringLiteral); !ok || e.Value != s {
			t.Fatalf("string %q read back as %#v", s, e)
		}
		i := randgen.Int64(r, math.MinInt64, math.MaxInt64)
		if got, ok := intOf(item("RETURN " + intLit(i) + " AS x")); !ok || got != i {
			t.Fatalf("integer %d read back as %d (%v)", i, got, ok)
		}
		f := randgen.Float64(r, -math.MaxFloat64, math.MaxFloat64)
		// ±0 compare equal: the parser folds "-0.0" into +0 (rmp #3668
		// FINDING), a sign the literal itself does carry.
		if got, ok := floatOf(item("RETURN " + floatLit(f) + " AS x")); !ok || (math.Float64bits(got) != math.Float64bits(f) && !(got == 0 && f == 0)) {
			t.Fatalf("float %v (%s) read back as %v (%v)", f, floatLit(f), got, ok)
		}
		name := printable(randgen.String(r, kinds[r.IntN(len(kinds))], 40))
		tree := mustParse(t, "MATCH (n:"+ident(name, r.IntN(2) == 0)+") RETURN n")
		if got := tree.(*ast.SingleQuery).ReadingClauses[0].(*ast.Match).Pattern.Paths[0].Head.Node.Labels; len(got) != 1 || got[0] != name {
			t.Fatalf("label %q read back as %q", name, got)
		}
	}
	for _, f := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		mustParse(t, "RETURN "+floatLit(f)+" AS x")
	}
}

func intOf(e ast.Expression) (int64, bool) {
	switch e := e.(type) {
	case *ast.IntLiteral:
		return e.Value, true
	case *ast.UnaryOp:
		if v, ok := intOf(e.Operand); ok && e.Operator == "-" {
			return -v, true
		}
	}
	return 0, false
}

func floatOf(e ast.Expression) (float64, bool) {
	switch e := e.(type) {
	case *ast.FloatLiteral:
		return e.Value, true
	case *ast.UnaryOp:
		if v, ok := floatOf(e.Operand); ok && e.Operator == "-" {
			return -v, true
		}
	}
	return 0, false
}

// TestGenInvalid checks the labels of GenInvalid: a DefectSyntax statement
// does not parse; a DefectUndefinedVariable statement parses and the engine
// rejects it with an undefined-variable scope error.
func TestGenInvalid(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	eng, s := newEngine(t, r)
	seen := map[Defect]int{}
	for range 600 {
		q, params, d := GenInvalid(r, s)
		seen[d]++
		_, err := parser.Parse(q)
		switch d {
		case DefectSyntax:
			if err == nil {
				t.Fatalf("DefectSyntax statement parses:\n%s", q)
			}
		case DefectUndefinedVariable:
			if err != nil {
				t.Fatalf("DefectUndefinedVariable statement does not parse: %v\n%s", err, q)
			}
			if seen[d] > 60 {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_, err, rbErr := runRolledBack(ctx, eng, q, params)
			cancel()
			var se *sema.ScopeError
			if !errors.As(err, &se) || se.Kind != sema.KindUndefinedVar {
				t.Fatalf("DefectUndefinedVariable statement: error %v, want %s\n%s", err, sema.KindUndefinedVar, q)
			}
			if rbErr != nil {
				t.Fatalf("rollback: %v", rbErr)
			}
		default:
			t.Fatalf("unknown defect %v", d)
		}
	}
	if seen[DefectSyntax] == 0 || seen[DefectUndefinedVariable] == 0 {
		t.Fatalf("defects drawn: %v", seen)
	}
}

// TestGenExecutes runs generated statements of every profile on a small
// engine, each in a rolled-back transaction with a deadline: every outcome
// is a success or a Cypher error, never a recovered panic or an elapsed
// deadline. Fragment, which feeds the model differential, must mostly
// succeed.
func TestGenExecutes(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	eng, s := newEngine(t, r)
	for _, tc := range []struct {
		p       Profile
		n       int
		minPass float64
	}{{Fragment, 300, 0.5}, {Full, 300, 0}, {Adversarial, 60, 0}} {
		t.Run(tc.p.String(), func(t *testing.T) {
			pass := 0
			classes := map[string]int{}
			examples := map[string]string{}
			for range tc.n {
				q, params := Gen(r, s, tc.p)
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				_, err, rbErr := runRolledBack(ctx, eng, q, params)
				cancel()
				if rbErr != nil {
					t.Fatalf("rollback: %v\n%s", rbErr, q)
				}
				if !acceptable(err) {
					t.Fatalf("statement failed with %v\n%s", err, q)
				}
				if err == nil {
					pass++
				} else {
					c := errClass(err)
					classes[c]++
					if _, ok := examples[c]; !ok {
						examples[c] = err.Error() + "\n\t" + q
					}
				}
			}
			rate := float64(pass) / float64(tc.n)
			t.Logf("%s: %d/%d succeeded; errors by class: %v", tc.p, pass, tc.n, topClasses(classes, 6))
			for _, c := range slices.Sorted(maps.Keys(examples)) {
				t.Logf("example %s: %s", c, examples[c])
			}
			if rate < tc.minPass {
				t.Errorf("%s: success rate %.2f, want at least %.2f", tc.p, rate, tc.minPass)
			}
		})
	}
}

func errClass(err error) string {
	var se *sema.ScopeError
	if errors.As(err, &se) {
		return "sema:" + string(se.Kind)
	}
	msg := err.Error()
	if i := strings.IndexAny(msg, ":("); i > 0 && i < 60 {
		msg = msg[:i]
	}
	if len(msg) > 60 {
		msg = msg[:60]
	}
	return msg
}

func topClasses(m map[string]int, n int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int {
		if m[a] != m[b] {
			return m[b] - m[a]
		}
		return strings.Compare(a, b)
	})
	out := make([]string, 0, n)
	for _, k := range keys[:min(n, len(keys))] {
		out = append(out, fmt.Sprintf("%s=%d", k, m[k]))
	}
	return out
}
