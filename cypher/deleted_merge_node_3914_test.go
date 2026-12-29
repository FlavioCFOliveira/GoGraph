package cypher

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// typeCases3914 returns the types T of the package ir that the cases `*ir.T` of the
// function fn of file name.
func typeCases3914(t *testing.T, file, fn string) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, d := range f.Decls {
		decl, ok := d.(*ast.FuncDecl)
		if !ok || decl.Name.Name != fn {
			continue
		}
		ast.Inspect(decl, func(n ast.Node) bool {
			cc, ok := n.(*ast.CaseClause)
			if !ok {
				return true
			}
			for _, e := range cc.List {
				if star, ok := e.(*ast.StarExpr); ok {
					if sel, ok := star.X.(*ast.SelectorExpr); ok {
						out = append(out, sel.Sel.Name)
					}
				}
			}
			return true
		})
	}
	return out
}

// Every operator of cypher/ir has a case in nodeVarsBoundBy: one without would give
// wrong data without an error (rmp #3914).
func TestNodeBindingCoversEveryOperator_3914(t *testing.T) {
	testfw.Begin(t).Parallel()
	files, err := filepath.Glob("ir/*.go")
	if err != nil {
		t.Fatal(err)
	}
	// An operator is a type with the methods Children and Vars.
	methods := map[string]int{}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || fn.Name.Name != "Children" && fn.Name.Name != "Vars" {
				continue
			}
			recv := fn.Recv.List[0].Type
			if star, isPtr := recv.(*ast.StarExpr); isPtr {
				recv = star.X
			}
			if id, isIdent := recv.(*ast.Ident); isIdent {
				methods[id.Name]++
			}
		}
	}
	listed := typeCases3914(t, "deleted_node.go", "nodeVarsBoundBy")
	operators := 0
	for name, n := range methods {
		if n < 2 {
			continue
		}
		operators++
		switch count := len(slices.DeleteFunc(slices.Clone(listed), func(l string) bool { return l != name })); count {
		case 0:
			t.Errorf("ir.%s has no case in nodeVarsBoundBy: say whether it binds a variable to a node", name)
		case 1:
		default:
			t.Errorf("ir.%s has %d cases in nodeVarsBoundBy", name, count)
		}
	}
	if operators < 40 || operators != len(listed) {
		t.Errorf("%d operators in cypher/ir, %d in nodeVarsBoundBy", operators, len(listed))
	}
}
