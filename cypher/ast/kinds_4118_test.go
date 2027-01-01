package ast_test

// kinds_4118_test.go: the shared walks know every kind of expression and every part of it. A
// kind or a field added to the package fails here until they do (rmp #4118).

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/internal/astkinds"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// kinds holds a value of every kind of expression. [TestKindsAreAll] compares it with the source.
var kinds = []ast.Expression{
	&ast.Variable{}, &ast.Parameter{}, &ast.Property{}, &ast.FunctionInvocation{}, &ast.BinaryOp{},
	&ast.UnaryOp{}, &ast.LabelPredicate{}, &ast.CaseExpression{}, &ast.ListComprehension{},
	&ast.PatternComprehension{}, &ast.MapProjection{}, &ast.ExistsSubquery{}, &ast.CountSubquery{},
	&ast.CollectSubquery{}, &ast.SubscriptExpr{}, &ast.SliceExpr{}, &ast.ReduceExpr{}, &ast.PathPattern{},
	&ast.IntLiteral{}, &ast.FloatLiteral{}, &ast.StringLiteral{}, &ast.BoolLiteral{}, &ast.OverflowIntLit{},
	&ast.NullLiteral{}, &ast.ListLiteral{}, &ast.StarLiteral{}, &ast.MapLiteral{},
}

func TestKindsAreAll(t *testing.T) {
	testfw.Begin(t)
	inSource, err := astkinds.Expressions(".")
	if err != nil {
		t.Fatal(err)
	}
	here := make([]string, 0, len(kinds))
	for _, k := range kinds {
		here = append(here, reflect.TypeOf(k).Elem().Name())
	}
	slices.Sort(here)
	names := slices.Sorted(maps.Keys(inSource))
	if !slices.Equal(here, names) {
		t.Fatalf("the test knows %v\nthe package has %v", here, names)
	}
}

var exprType = reflect.TypeFor[ast.Expression]()

// fill sets every field of the struct s that holds an expression, directly or in a list, a
// struct or a pattern, to a variable of its own, and returns the variables in the order of the
// fields. It stops at a Query, which it fills with a RETURN.
func fill(s reflect.Value, made *[]*ast.Variable) {
	fresh := func() reflect.Value {
		v := &ast.Variable{Name: fmt.Sprintf("v%d", len(*made))}
		*made = append(*made, v)
		return reflect.ValueOf(v)
	}
	for i := range s.NumField() {
		f := s.Field(i)
		switch {
		case f.Type() == exprType:
			f.Set(fresh())
		case f.Type() == reflect.TypeFor[ast.Query]():
			v := fresh().Interface().(*ast.Variable)
			f.Set(reflect.ValueOf(&ast.SingleQuery{Return: &ast.Return{Projection: &ast.Projection{Items: []*ast.ProjectionItem{{Expr: v}}}}}))
		case f.Kind() == reflect.Slice && f.Type().Elem() == exprType:
			f.Set(reflect.Append(f, fresh(), fresh()))
		case f.Kind() == reflect.Slice && f.Type().Elem().Kind() == reflect.Pointer:
			el := reflect.New(f.Type().Elem().Elem())
			fill(el.Elem(), made)
			f.Set(reflect.Append(f, el))
		case f.Kind() == reflect.Pointer && f.Type().Elem().Kind() == reflect.Struct && f.Type() != s.Addr().Type():
			el := reflect.New(f.Type().Elem())
			fill(el.Elem(), made)
			f.Set(el)
		}
	}
}

func TestWalksReachEveryPart(t *testing.T) {
	testfw.Begin(t)
	for _, k := range kinds {
		name := reflect.TypeOf(k).Elem().Name()
		var parts []*ast.Variable
		e := reflect.New(reflect.TypeOf(k).Elem())
		fill(e.Elem(), &parts)
		root := e.Interface().(ast.Expression)
		var walked, inRow []*ast.Variable
		for n := range ast.Walk(root) {
			if v, ok := n.(*ast.Variable); ok && n != ast.Node(root) {
				walked = append(walked, v)
			}
		}
		for n := range ast.WalkRow(root) {
			if v, ok := n.(*ast.Variable); ok && n != ast.Node(root) {
				inRow = append(inRow, v)
			}
		}
		for _, p := range parts {
			if !slices.Contains(walked, p) {
				t.Errorf("%s: Walk does not reach the part %s of %v", name, p.Name, root)
			}
		}
		wantRow := walked
		readsGraph := false
		switch k.(type) {
		case *ast.ExistsSubquery, *ast.CountSubquery, *ast.CollectSubquery:
			wantRow, readsGraph = nil, true
		case *ast.PathPattern, *ast.PatternComprehension:
			readsGraph = true
		}
		if !slices.Equal(inRow, wantRow) {
			t.Errorf("%s: WalkRow reaches %d parts, want %d", name, len(inRow), len(wantRow))
		}
		if ast.ReadsPartsOnly(root) == readsGraph {
			t.Errorf("%s: ReadsPartsOnly is %v", name, !readsGraph)
		}

		var mapped []*ast.Variable
		same := ast.MapParts(root, func(p ast.Expression) ast.Expression {
			mapped = append(mapped, p.(*ast.Variable))
			return p
		})
		if readsGraph {
			walked = nil
		}
		if same != root || !slices.Equal(mapped, walked) {
			t.Errorf("%s: MapParts visits %d parts and returns the same: %v; want %d", name, len(mapped), same == root, len(walked))
		}
		before := root.String()
		other := ast.MapParts(root, func(ast.Expression) ast.Expression { return &ast.Variable{Name: "new"} })
		if root.String() != before {
			t.Errorf("%s: MapParts changed its argument to %s", name, root)
		}
		left := 0
		for n := range ast.Walk(other) {
			if v, ok := n.(*ast.Variable); ok && slices.Contains(walked, v) {
				left++
			}
		}
		if left != 0 || (other == root) != (len(walked) == 0) {
			t.Errorf("%s: MapParts left %d of %d parts", name, left, len(walked))
		}
	}
}
