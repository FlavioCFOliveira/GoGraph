// Package benchseed holds the CI gate that keeps benchmark inputs
// reproducible: benchmark code must draw randomness from constant seeds, never
// from the global math/rand source, the clock, or crypto/rand.
//
// The package is test-only support. [Scan] walks the module for _test.go files
// that declare a func Benchmark..., parses them with go/parser and reports every
// unseeded-randomness use as a [Finding]. The gate test in this package asserts
// that the finding count never rises above a baseline that ratchets down.
//
// Rules (a file is scanned only when it declares a func Benchmark...):
//
//   - [KindGlobalCall]: a call to a top-level function of math/rand or
//     math/rand/v2 other than the constructors New, NewSource, NewZipf, NewPCG
//     and NewChaCha8 (those build an explicit source and are judged by their
//     arguments).
//   - [KindSeed]: rand.Seed.
//   - [KindTimeSeed]: NewSource, NewPCG or NewChaCha8 with an argument that
//     mentions the time package.
//   - [KindCryptoRead]: any call into crypto/rand inside a Benchmark body.
//
// # Concurrency
//
// The package holds no state; [Scan] is safe for concurrent use and its
// results are read-only values.
package benchseed

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/internal/modtree"
)

// Kind names the rule a [Finding] violates.
type Kind string

// The rules enforced by [Scan].
const (
	// KindGlobalCall is a call to a global-source math/rand function.
	KindGlobalCall Kind = "global-call"
	// KindSeed is a call to rand.Seed.
	KindSeed Kind = "seed"
	// KindTimeSeed is a NewSource, NewPCG or NewChaCha8 seeded from time.
	KindTimeSeed Kind = "time-seed"
	// KindCryptoRead is a crypto/rand call inside a Benchmark body.
	KindCryptoRead Kind = "crypto-read"
)

// Finding is one unseeded-randomness use.
type Finding struct {
	File string // slash-separated, relative to the scanned root
	Line int
	Kind Kind
	Call string // the offending call, e.g. "rand.Intn"
}

// String formats the finding as "file:line: kind call".
func (f Finding) String() string {
	return fmt.Sprintf("%s:%d: %s %s", f.File, f.Line, f.Kind, f.Call)
}

// constructors build an explicit source or generator; they are not global
// calls.
var constructors = map[string]bool{
	"New": true, "NewSource": true, "NewZipf": true, "NewPCG": true, "NewChaCha8": true,
}

// seededSources are the constructors whose arguments must not mention time.
var seededSources = map[string]bool{"NewSource": true, "NewPCG": true, "NewChaCha8": true}

// Scan returns every finding below root, sorted by file then line. Hidden
// directories, testdata directories and nested modules ([modtree.IsNestedModule])
// are skipped.
func Scan(root string) ([]Finding, error) {
	var out []Finding
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if p == root {
				return nil
			}
			if name == "testdata" || strings.HasPrefix(name, ".") || modtree.IsNestedModule(root, p) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		fs, err := ScanFile(p, filepath.ToSlash(rel))
		out = append(out, fs...)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("benchseed: walking %q: %w", root, err)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].File != out[j].File {
			return out[i].File < out[j].File
		}
		return out[i].Line < out[j].Line
	})
	return out, nil
}

// ScanFile scans one Go file and labels its findings with name. A file that
// declares no func Benchmark... yields no findings.
func ScanFile(filename, name string) ([]Finding, error) {
	src, err := os.ReadFile(filename) //nolint:gosec // G304: the path comes from the repository walk
	if err != nil {
		return nil, fmt.Errorf("benchseed: %w", err)
	}
	if !bytes.Contains(src, []byte("func Benchmark")) {
		return nil, nil
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return nil, fmt.Errorf("benchseed: parsing %s: %w", name, err)
	}
	imports := map[string]string{} // local name -> import path
	for _, im := range f.Imports {
		ip, err := strconv.Unquote(im.Path.Value)
		if err != nil {
			continue
		}
		local := path.Base(ip)
		if ip == "math/rand/v2" {
			local = "rand"
		}
		if im.Name != nil {
			local = im.Name.Name
		}
		imports[local] = ip
	}
	hasBench := false
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && isBenchmark(fd.Name.Name) {
			hasBench = true
		}
	}
	if !hasBench {
		return nil, nil
	}
	pkgOf := func(e ast.Expr) (string, bool) { // import path of a package-qualified ident
		id, ok := e.(*ast.Ident)
		if !ok || id.Obj != nil { // Obj != nil: a local declaration shadows the import
			return "", false
		}
		ip, ok := imports[id.Name]
		return ip, ok
	}
	isRand := func(ip string) bool { return ip == "math/rand" || ip == "math/rand/v2" }
	mentionsTime := func(n ast.Node) bool {
		found := false
		ast.Inspect(n, func(x ast.Node) bool {
			if se, ok := x.(*ast.SelectorExpr); ok {
				if ip, ok := pkgOf(se.X); ok && ip == "time" {
					found = true
				}
			}
			return !found
		})
		return found
	}
	var out []Finding
	add := func(pos token.Pos, k Kind, call string) {
		out = append(out, Finding{File: name, Line: fset.Position(pos).Line, Kind: k, Call: call})
	}
	visit := func(root ast.Node, inBenchmark bool) {
		ast.Inspect(root, func(x ast.Node) bool {
			call, ok := x.(*ast.CallExpr)
			if !ok {
				return true
			}
			se, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			ip, ok := pkgOf(se.X)
			if !ok {
				return true
			}
			label := se.Sel.Name
			if id, ok := se.X.(*ast.Ident); ok {
				label = id.Name + "." + label
			}
			switch {
			case isRand(ip) && se.Sel.Name == "Seed":
				add(call.Pos(), KindSeed, label)
			case isRand(ip) && seededSources[se.Sel.Name]:
				for _, a := range call.Args {
					if mentionsTime(a) {
						add(call.Pos(), KindTimeSeed, label)
						break
					}
				}
			case isRand(ip) && !constructors[se.Sel.Name]:
				add(call.Pos(), KindGlobalCall, label)
			case ip == "crypto/rand" && inBenchmark:
				add(call.Pos(), KindCryptoRead, label)
			}
			return true
		})
	}
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok {
			// Package-level var initialisers can draw randomness too.
			visit(d, false)
			continue
		}
		visit(fd, fd.Recv == nil && isBenchmark(fd.Name.Name))
	}
	return out, nil
}

// isBenchmark reports whether name is a Go benchmark function name.
func isBenchmark(name string) bool {
	rest, ok := strings.CutPrefix(name, "Benchmark")
	return ok && (rest == "" || rest[0] < 'a' || rest[0] > 'z')
}
