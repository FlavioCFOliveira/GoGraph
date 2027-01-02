//go:build gograph_testpoint

package tpoint_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// moduleRoot returns the directory of the nearest go.mod above the working
// directory (the package directory under go test).
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the working directory")
		}
		dir = parent
	}
}

// excludedDirs are the module-relative directories whose Breakpoint calls are
// not production test points: the crash-injection helper binaries and
// harness, and the crashpoint package itself.
var excludedDirs = []string{"cmd", "internal/crashinject", "internal/crashpoint"}

// scanTestPoints returns the set of test-point names reached by
// crashpoint.Breakpoint and crashinject.Breakpoint calls in the non-test Go
// files of the module, outside excludedDirs, nested modules, testdata and
// hidden directories. An argument is resolved when it is a string literal, a
// package-level string constant of the same package, or a parameter of the
// enclosing function whose every call in the package passes one of the three
// in its turn, through any number of functions (empty strings are skipped:
// Breakpoint ignores them). Any
// other argument is returned in problems, so a new call-site shape cannot
// escape the list silently.
func scanTestPoints(t *testing.T, root string) (names map[string]bool, problems []string) {
	t.Helper()
	pkgs := map[string][]*ast.File{} // directory -> parsed non-test files
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel == "." {
				return nil
			}
			base := d.Name()
			if strings.HasPrefix(base, ".") || strings.HasPrefix(base, "_") || base == "testdata" || base == "vendor" || slices.Contains(excludedDirs, rel) {
				return filepath.SkipDir
			}
			if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
				return filepath.SkipDir // nested module
			}
			return nil
		}
		if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		dir := filepath.Dir(path)
		pkgs[dir] = append(pkgs[dir], f)
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}

	names = map[string]bool{}
	for _, files := range pkgs {
		consts := stringConsts(files)
		resolve := func(e ast.Expr) (string, bool) {
			switch v := e.(type) {
			case *ast.BasicLit:
				if v.Kind == token.STRING {
					s, err := strconv.Unquote(v.Value)
					return s, err == nil
				}
			case *ast.Ident:
				s, ok := consts[v.Name]
				return s, ok
			}
			return "", false
		}
		add := func(s string) {
			if s != "" {
				names[s] = true
			}
		}
		// follow collects the names that arg, in the body of fd (nil outside a function),
		// can hold: its own value, or what the callers of fd pass for the parameter it
		// is. seen holds the parameters on the way, so that functions that call each
		// other end. It reports whether an argument was judged, resolved or not.
		type param struct {
			fd  *ast.FuncDecl
			idx int
		}
		var follow func(fd *ast.FuncDecl, arg ast.Expr, what string, seen map[param]bool) bool
		follow = func(fd *ast.FuncDecl, arg ast.Expr, what string, seen map[param]bool) bool {
			if s, ok := resolve(arg); ok {
				add(s)
				return true
			}
			p := param{fd, paramIndex(fd, arg)}
			if p.idx < 0 {
				problems = append(problems, fmt.Sprintf("%s: unresolvable %s", fset.Position(arg.Pos()), what))
				return true
			}
			if seen[p] {
				return false
			}
			seen[p] = true
			judged := false
			for _, f := range files {
				for _, decl := range f.Decls {
					caller, _ := decl.(*ast.FuncDecl)
					ast.Inspect(decl, func(n ast.Node) bool {
						call, ok := n.(*ast.CallExpr)
						if ok && calls(call, fd.Name.Name) && p.idx < len(call.Args) &&
							follow(caller, call.Args[p.idx], "test-point argument forwarded to "+fd.Name.Name, seen) {
							judged = true
						}
						return true
					})
				}
			}
			return judged
		}
		for _, f := range files {
			for _, decl := range f.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok || fd.Body == nil {
					continue
				}
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					arg, ok := breakpointArg(n)
					if ok && !follow(fd, arg, "Breakpoint argument", map[param]bool{}) {
						problems = append(problems, fmt.Sprintf("%s: Breakpoint parameter of %s has no caller in its package that names a test point", fset.Position(arg.Pos()), fd.Name.Name))
					}
					return true
				})
			}
		}
	}
	return names, problems
}

// stringConsts returns the package-level constants of files whose value is
// a single string literal.
func stringConsts(files []*ast.File) map[string]string {
	consts := map[string]string{}
	for _, f := range files {
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok || len(vs.Names) != len(vs.Values) {
					continue
				}
				for i, n := range vs.Names {
					if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						if s, err := strconv.Unquote(lit.Value); err == nil {
							consts[n.Name] = s
						}
					}
				}
			}
		}
	}
	return consts
}

// breakpointArg returns the argument of a crashpoint.Breakpoint or
// crashinject.Breakpoint call.
func breakpointArg(n ast.Node) (ast.Expr, bool) {
	call, ok := n.(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return nil, false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Breakpoint" {
		return nil, false
	}
	pkg, ok := sel.X.(*ast.Ident)
	if !ok || (pkg.Name != "crashpoint" && pkg.Name != "crashinject") {
		return nil, false
	}
	return call.Args[0], true
}

// paramIndex returns the position of identifier e among fd's parameters, or
// -1, also for a nil fd.
func paramIndex(fd *ast.FuncDecl, e ast.Expr) int {
	id, ok := e.(*ast.Ident)
	if !ok || fd == nil {
		return -1
	}
	i := 0
	for _, field := range fd.Type.Params.List {
		if len(field.Names) == 0 {
			i++
			continue
		}
		for _, n := range field.Names {
			if n.Name == id.Name {
				return i
			}
			i++
		}
	}
	return -1
}

// calls reports whether call invokes a function or method named name.
func calls(call *ast.CallExpr, name string) bool {
	switch f := call.Fun.(type) {
	case *ast.Ident:
		return f.Name == name
	case *ast.SelectorExpr:
		return f.Sel.Name == name
	}
	return false
}

// documentedTestPoints returns the names listed under the "# Test points"
// heading of the package documentation in doc.go, one "  - name" item each.
func documentedTestPoints(t *testing.T) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "doc.go", nil, parser.ParseComments|parser.PackageClauseOnly)
	if err != nil {
		t.Fatal(err)
	}
	if f.Doc == nil {
		t.Fatal("doc.go has no package documentation")
	}
	var names []string
	in := false
	for _, line := range strings.Split(f.Doc.Text(), "\n") {
		switch {
		case strings.HasPrefix(line, "# "):
			in = line == "# Test points"
		case in && strings.HasPrefix(strings.TrimSpace(line), "- "):
			names = append(names, strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "- ")))
		}
	}
	return names
}

// TestDocumentedNamesMatchCallSites asserts that the package documentation
// lists exactly the production test-point names, each once.
func TestDocumentedNamesMatchCallSites(t *testing.T) {
	testfw.Begin(t)

	documented := documentedTestPoints(t)
	if len(documented) == 0 {
		t.Fatal("doc.go lists no test point under # Test points")
	}
	doc := map[string]bool{}
	for _, n := range documented {
		if doc[n] {
			t.Errorf("doc.go lists %q twice", n)
		}
		doc[n] = true
	}
	found, problems := scanTestPoints(t, moduleRoot(t))
	for _, p := range problems {
		t.Error(p)
	}
	if len(found) == 0 {
		t.Fatal("the scan found no test point; the scanner is broken")
	}
	for n := range found {
		if !doc[n] {
			t.Errorf("test point %q is called in production code but missing from doc.go", n)
		}
	}
	for n := range doc {
		if !found[n] {
			t.Errorf("doc.go lists %q, which no production code reaches", n)
		}
	}
	if t.Failed() {
		all := make([]string, 0, len(found))
		for n := range found {
			all = append(all, n)
		}
		slices.Sort(all)
		t.Logf("scanned names:\n%s", strings.Join(all, "\n"))
	}
}

// TestScanTestPoints_Fixture runs the scanner over testdata/scan, a parse-only
// fixture with one call site of every resolvable shape, three unresolvable
// arguments (one behind two functions, one that only a cycle passes on), and
// call sites in every excluded location.
func TestScanTestPoints_Fixture(t *testing.T) {
	testfw.Begin(t)

	names, problems := scanTestPoints(t, filepath.Join("testdata", "scan"))
	got := make([]string, 0, len(names))
	for n := range names {
		got = append(got, n)
	}
	slices.Sort(got)
	want := []string{"fx.const", "fx.cycle", "fx.far", "fx.fwd", "fx.lit"}
	if !slices.Equal(got, want) {
		t.Errorf("scanned names %q, want %q", got, want)
	}
	wantProblems := []string{
		"unresolvable test-point argument forwarded to through",
		"unresolvable Breakpoint argument",
		"Breakpoint parameter of orphan has no caller",
	}
	if len(problems) != len(wantProblems) {
		t.Fatalf("problems %q, want %d", problems, len(wantProblems))
	}
	for i, want := range wantProblems {
		if !strings.Contains(problems[i], want) {
			t.Errorf("problem %q, want %q", problems[i], want)
		}
	}
}
