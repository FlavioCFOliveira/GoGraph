// Package astkinds reads from the source of cypher/ast which kinds of expression there are and
// which of their fields hold expressions. Tests compare it with what they cover, so that a kind
// or a field added later fails them until it is covered (rmp #4118). Only tests use it.
package astkinds

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
)

// Expressions returns the kinds of expression that the package in dir declares, each with the
// fields that hold expressions, patterns or queries: "Args", or "Alternatives.Condition" for a
// field of a struct that is no node itself.
func Expressions(dir string) (map[string][]string, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return nil, err
	}
	structs := map[string]*ast.StructType{}
	kinds := map[string][]string{}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if d.Recv != nil && d.Name.Name == "exprNode" {
					kinds[typeName(d.Recv.List[0].Type)] = nil
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					if ts, ok := spec.(*ast.TypeSpec); ok {
						if st, ok := ts.Type.(*ast.StructType); ok {
							structs[ts.Name.Name] = st
						}
					}
				}
			}
		}
	}
	for kind := range kinds {
		for _, field := range structs[kind].Fields.List {
			for _, name := range field.Names {
				switch of := typeName(field.Type); of {
				case "Expression", "Pattern", "PathPattern", "PathElement", "Where", "Query":
					kinds[kind] = append(kinds[kind], name.Name)
				default:
					st := structs[of]
					if st == nil {
						continue
					}
					for _, sub := range st.Fields.List {
						if typeName(sub.Type) == "Expression" {
							kinds[kind] = append(kinds[kind], name.Name+"."+sub.Names[0].Name)
						}
					}
				}
			}
		}
	}
	return kinds, nil
}

// typeName returns the name in t below pointers and slices.
func typeName(t ast.Expr) string {
	switch t := t.(type) {
	case *ast.StarExpr:
		return typeName(t.X)
	case *ast.ArrayType:
		return typeName(t.Elt)
	case *ast.Ident:
		return t.Name
	}
	return ""
}
