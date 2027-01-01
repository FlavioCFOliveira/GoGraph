package cyphergen

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/model"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// randomSchema returns the Schema of a random model graph drawn from r, with
// a property index one time in two, or the empty Schema one time in ten.
func randomSchema(t testing.TB, r *rand.Rand) Schema {
	t.Helper()
	if r.IntN(10) == 0 {
		return Schema{}
	}
	data := randgen.Graph(r, randgen.GraphSpec{Nodes: r.IntN(12), AvgDegree: r.Float64() * 2, MaxValueBytes: 16})
	m := model.New[string, int64]()
	tx := m.Begin()
	for i, n := range data.Nodes {
		if err := tx.CreateNode(uint64(i), n.Labels, n.Props); err != nil {
			t.Fatalf("model node %d: %v", i, err)
		}
	}
	for i, rel := range data.Rels {
		if err := tx.CreateRel(uint64(i), uint64(rel.Src), uint64(rel.Dst), rel.Type, rel.Weight, rel.Props); err != nil {
			t.Fatalf("model rel %d: %v", i, err)
		}
	}
	tx.Commit()
	v, _ := m.At(m.Version())
	s := SchemaOf(v)
	if len(s.Labels) > 0 && len(s.PropKeys) > 0 && r.IntN(2) == 0 {
		spec := paged.IndexSpec{Name: "ix", Token: s.Labels[0], PropKey: s.PropKeys[0].Name, Entity: record.SchemaNodes, Kind: 2}
		if _, err := m.CreateIndex(spec); err != nil {
			t.Fatalf("model index: %v", err)
		}
		v, _ = m.At(m.Version())
		s = SchemaOf(v)
	}
	return s
}

// literalKinds are the property kinds the engine fixture stores: the kinds a
// Cypher literal writes exactly.
var literalKinds = []value.PropertyKind{value.PropString, value.PropInt64, value.PropFloat64, value.PropBool}

func fixtureValue(r *rand.Rand) value.PropertyValue {
	switch literalKinds[r.IntN(len(literalKinds))] {
	case value.PropString:
		return value.StringValue(randgen.String(r, randgen.ASCII, 10))
	case value.PropInt64:
		return value.Int64Value(randgen.Int64(r, -100, 100))
	case value.PropFloat64:
		return value.Float64Value(randgen.Float64(r, -100, 100))
	}
	return value.BoolValue(r.IntN(2) == 0)
}

func valueLit(pv value.PropertyValue) string {
	switch pv.Kind() {
	case value.PropString:
		s, _ := pv.String()
		return quoteString(s)
	case value.PropInt64:
		i, _ := pv.Int64()
		return intLit(i)
	case value.PropFloat64:
		f, _ := pv.Float64()
		return floatLit(f)
	}
	b, _ := pv.Bool()
	return strconv.FormatBool(b)
}

func propsText(props []paged.Property) string {
	if len(props) == 0 {
		return ""
	}
	items := make([]string, len(props))
	for i, p := range props {
		items[i] = p.Key + ": " + valueLit(p.Value)
	}
	return " {" + strings.Join(items, ", ") + "}"
}

func fixtureProps(r *rand.Rand, keys []string, maxN int) []paged.Property {
	n := r.IntN(maxN + 1)
	perm := r.Perm(len(keys))[:n]
	props := make([]paged.Property, n)
	for i, j := range perm {
		props[i] = paged.Property{Key: keys[j], Value: fixtureValue(r)}
	}
	return props
}

// newEngine returns an engine over a small random graph drawn from r (six to
// eight nodes, labels A–C, types T and U, keys k0–k3, an index on :A(k0)),
// written once to a model and, through one CREATE, to the engine, and the
// Schema of that model. The engine and its graph close when t ends.
func newEngine(t testing.TB, r *rand.Rand) (*cypher.Engine, Schema) {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	eng := cypher.NewEngine(g)
	t.Cleanup(func() {
		if err := eng.Close(); err != nil {
			t.Errorf("engine close: %v", err)
		}
	})
	labels, types, keys := []string{"A", "B", "C"}, []string{"T", "U"}, []string{"k0", "k1", "k2", "k3"}
	m := model.New[string, int64]()
	tx := m.Begin()
	nNodes := 6 + r.IntN(3)
	parts := make([]string, 0, 3*nNodes)
	for i := range nNodes {
		ls := slices.Clone(labels[:r.IntN(len(labels)+1)])
		testfwShuffle(r, ls)
		props := fixtureProps(r, keys, 3)
		if err := tx.CreateNode(uint64(i), ls, props); err != nil {
			t.Fatalf("model node: %v", err)
		}
		var lt string
		for _, l := range ls {
			lt += ":" + l
		}
		parts = append(parts, "(n"+strconv.Itoa(i)+lt+propsText(props)+")")
	}
	for j := range nNodes + r.IntN(nNodes) {
		src, dst, typ := r.IntN(nNodes), r.IntN(nNodes), types[r.IntN(len(types))]
		props := fixtureProps(r, keys, 2)
		if err := tx.CreateRel(uint64(j), uint64(src), uint64(dst), typ, 0, props); err != nil {
			t.Fatalf("model rel: %v", err)
		}
		parts = append(parts, "(n"+strconv.Itoa(src)+")-[:"+typ+propsText(props)+"]->(n"+strconv.Itoa(dst)+")")
	}
	tx.Commit()
	if _, err := m.CreateIndex(paged.IndexSpec{Name: "ix_a_k0", Token: "A", PropKey: "k0", Entity: record.SchemaNodes, Kind: 2}); err != nil {
		t.Fatalf("model index: %v", err)
	}
	for _, q := range []string{"CREATE " + strings.Join(parts, ", "), "CREATE INDEX ix_a_k0 FOR (n:A) ON (n.k0)"} {
		res, err := eng.RunInTxAny(context.Background(), q, nil)
		if err == nil {
			for res.Next() {
			}
			err = errors.Join(res.Err(), res.Close())
		}
		if err != nil {
			t.Fatalf("fixture %q: %v", q, err)
		}
	}
	v, _ := m.At(m.Version())
	return eng, SchemaOf(v)
}

func testfwShuffle(r *rand.Rand, s []string) {
	r.Shuffle(len(s), func(i, j int) { s[i], s[j] = s[j], s[i] })
}

// runRolledBack runs q in an explicit transaction bound to ctx, drains its
// rows and rolls the transaction back, so the engine's graph never changes.
// It returns the statement's error and the rollback's error apart.
func runRolledBack(ctx context.Context, eng *cypher.Engine, q string, params map[string]any) (rows int, err, rollbackErr error) {
	tx, err := eng.BeginTx(ctx)
	if err != nil {
		return 0, nil, fmt.Errorf("begin: %w", err)
	}
	res, err := tx.ExecAny(q, params)
	if err == nil {
		for res.Next() {
			rows++
		}
		err = errors.Join(res.Err(), res.Close())
	}
	return rows, err, tx.Rollback()
}

// acceptable reports whether err is a legitimate outcome of a generated
// statement: success or a Cypher error. A recovered panic, an elapsed
// deadline, a cancellation and a fail-stopped engine are not.
func acceptable(err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, cypher.ErrInternalPanic),
		errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, context.Canceled),
		errors.Is(err, cypher.ErrEngineFailStopped):
		return false
	}
	return true
}

func mustParse(t testing.TB, q string) ast.Query {
	t.Helper()
	tree, err := parser.Parse(q)
	if err != nil {
		t.Fatalf("does not parse: %v\n%s", err, q)
	}
	return tree
}

// checkParams fails t unless the parameters tree references are exactly the
// keys of params.
func checkParams(t testing.TB, q string, tree ast.Query, params map[string]any) {
	t.Helper()
	refs := map[string]bool{}
	for n := range ast.Walk(tree) {
		if p, ok := n.(*ast.Parameter); ok {
			refs[p.Name] = true
		}
	}
	for name := range params {
		if !refs[name] {
			t.Fatalf("parameter %q is not referenced\n%s", name, q)
		}
	}
	for name := range refs {
		if _, ok := params[name]; !ok {
			t.Fatalf("parameter %q is referenced but not supplied\n%s", name, q)
		}
	}
}

// aggregateNames are the aggregates the engine resolves outside the function
// registry (sema.KindUnknownFunction's list); quantifierNames the quantifiers
// the parser writes as function invocations.
var (
	aggregateNames  = []string{"count", "sum", "avg", "min", "max", "collect", "stdev", "stdevp", "percentilecont", "percentiledisc"}
	quantifierNames = []string{"all", "any", "none", "single"}
)

// checkFunctions fails t when tree calls a function that is neither an
// aggregate, a quantifier nor a function of cypher/funcs' default registry.
func checkFunctions(t testing.TB, q string, tree ast.Query) {
	t.Helper()
	for n := range ast.Walk(tree) {
		f, ok := n.(*ast.FunctionInvocation)
		if !ok {
			continue
		}
		name := strings.ToLower(strings.Join(append(slices.Clone(f.Namespace), f.Name), "."))
		if slices.Contains(aggregateNames, name) || slices.Contains(quantifierNames, name) {
			continue
		}
		if _, ok := funcs.DefaultRegistry.Resolve(name); !ok {
			t.Fatalf("function %q is not in the registry\n%s", name, q)
		}
	}
}

var (
	fragmentFuncs     = []string{"id", "count", "sum", "min", "max", "avg", "collect"}
	fragmentBinaryOps = []string{"=", "<>", "<", "<=", ">", ">=", "AND", "OR", "XOR", "IN"}
)

// fragmentViolation returns a description of the first construct of tree
// outside the Fragment profile, or "" when it has none.
func fragmentViolation(tree ast.Query) string {
	sq, ok := tree.(*ast.SingleQuery)
	if !ok {
		return fmt.Sprintf("top level %T", tree)
	}
	if len(sq.With) > 0 {
		return "WITH"
	}
	for _, rc := range sq.ReadingClauses {
		if _, ok := rc.(*ast.Match); !ok {
			return fmt.Sprintf("reading clause %T", rc)
		}
	}
	for n := range ast.Walk(tree) {
		switch n := n.(type) {
		case *ast.SingleQuery, *ast.Where, *ast.Delete, *ast.DetachDelete, *ast.Remove, *ast.Pattern,
			*ast.NodePattern, *ast.Variable, *ast.Parameter, *ast.Property, *ast.IntLiteral, *ast.OverflowIntLit,
			*ast.FloatLiteral, *ast.StringLiteral, *ast.BoolLiteral, *ast.NullLiteral, *ast.ListLiteral,
			*ast.MapLiteral, *ast.StarLiteral:
		case *ast.Match:
			if len(n.Hints) > 0 {
				return "MATCH hint"
			}
		case *ast.Return:
			if n.Projection.All {
				return "RETURN *"
			}
		case *ast.Create:
			if len(n.Pattern.Paths) != 1 {
				return "CREATE of several paths"
			}
		case *ast.Merge:
			if len(n.OnCreate)+len(n.OnMatch) > 0 {
				return "MERGE ON CREATE/ON MATCH"
			}
		case *ast.Set:
			for _, it := range n.Items {
				if len(it.Labels) == 0 && (it.Operator != "=" || !isProperty(it.Target)) {
					return "SET " + it.Operator + " on " + fmt.Sprintf("%T", it.Target)
				}
			}
		case *ast.PathPattern:
			if n.Variable != nil || n.Shortest != ast.ShortestNone {
				return "named or shortest path"
			}
		case *ast.RelationshipPattern:
			if n.Range != nil && n.Range.Max == nil {
				return "unbounded variable length"
			}
		case *ast.FunctionInvocation:
			if len(n.Namespace) > 0 || n.Distinct || !slices.Contains(fragmentFuncs, strings.ToLower(n.Name)) {
				return "function " + n.Name
			}
		case *ast.BinaryOp:
			if !slices.Contains(fragmentBinaryOps, strings.ToUpper(n.Operator)) {
				return "operator " + n.Operator
			}
		case *ast.UnaryOp:
			switch strings.ToUpper(n.Operator) {
			case "NOT", "IS NULL", "IS NOT NULL":
			case "-":
				switch n.Operand.(type) {
				case *ast.IntLiteral, *ast.FloatLiteral, *ast.OverflowIntLit:
				default:
					return "unary minus on an expression"
				}
			default:
				return "unary " + n.Operator
			}
		default:
			return fmt.Sprintf("node %T", n)
		}
	}
	return ""
}

func isProperty(e ast.Expression) bool {
	_, ok := e.(*ast.Property)
	return ok
}

// cover counts the constructs of tree into c, keyed by AST type name and,
// for a few constructs, by a finer key.
func cover(c map[string]int, tree ast.Query) {
	for n := range ast.Walk(tree) {
		c[strings.TrimPrefix(fmt.Sprintf("%T", n), "*ast.")]++
		switch n := n.(type) {
		case *ast.PathPattern:
			switch n.Shortest {
			case ast.ShortestSingle:
				c["shortestPath"]++
			case ast.ShortestAll:
				c["allShortestPaths"]++
			}
		case *ast.FunctionInvocation:
			c["fn:"+strings.ToLower(n.Name)]++
		case *ast.BinaryOp:
			c["op:"+strings.ToUpper(n.Operator)]++
		case *ast.UnaryOp:
			c["op:"+strings.ToUpper(n.Operator)]++
		case *ast.RelationshipPattern:
			if n.Range != nil {
				c["varLength"]++
			}
		case *ast.Return:
			p := n.Projection
			if p.Distinct {
				c["DISTINCT"]++
			}
			if len(p.OrderBy) > 0 {
				c["ORDER BY"]++
			}
			if p.Skip != nil {
				c["SKIP"]++
			}
			if p.Limit != nil {
				c["LIMIT"]++
			}
		case *ast.Merge:
			if len(n.OnCreate)+len(n.OnMatch) > 0 {
				c["MERGE ON"]++
			}
		}
	}
}
