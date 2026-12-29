package docscheck

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testbin"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// goGuides are the documents a user of the module builds on. Every Go block of
// theirs is type-checked against the module, and so is every Go block of the
// [Unreleased] section of CHANGELOG.md.
var goGuides = []string{
	"README.md",
	"docs/bolt.md",
	"docs/cypher.md",
	"docs/io.md",
	"docs/maxnodeid.md",
	"docs/metrics.md",
	"docs/migration-v1.md",
	"docs/operations-larger-than-ram.md",
	"docs/persistence.md",
	"docs/production.md",
	"docs/semver.md",
	"docs/tier2.md",
}

// A Go block without a marker must compile as a reader copies it: a program, a
// list of declarations, or statements that follow their own imports. A block
// that cannot says so after the language name of its fence:
//
//	```go gate:given=ctx,eng    the names, of the types in givenTypes, come from
//	                            the text around the block; packages need no import
//	                            and a variable may stay unused
//	```go gate:skip=<reason>    the block is not checked
const (
	gateGiven = "gate:given="
	gateSkip  = "gate:skip="
)

// givenTypes are the names a block may take from the text around it.
var givenTypes = map[string]string{
	"adj":   "*adjlist.AdjList[string, int64]",
	"c":     "*csr.CSR[int64]",
	"cert":  "tls.Certificate",
	"ctx":   "context.Context",
	"eng":   "*cypher.Engine",
	"file":  "io.Reader",
	"g":     "*lpg.Graph[string, float64]",
	"o":     "*store.Opened[string, float64]",
	"out":   "io.Writer",
	"ranks": "[]float64",
	"srv":   "*server.Server",
	"stop":  "chan struct{}",
	"txID":  "string",
}

const modulePath = "github.com/FlavioCFOliveira/GoGraph"

// givenPackages are the packages a block with gateGiven uses without an import.
var givenPackages = map[string]string{
	"context": "context", "errors": "errors", "fmt": "fmt", "io": "io", "log": "log",
	"os": "os", "time": "time", "tls": "crypto/tls",

	"adjlist": modulePath + "/graph/adjlist",
	"codec":   modulePath + "/graph/codec",
	"csr":     modulePath + "/graph/csr",
	"csrfile": modulePath + "/store/csrfile",
	"csv":     modulePath + "/graph/io/csv",
	"cypher":  modulePath + "/cypher",
	"dot":     modulePath + "/graph/io/dot",
	"exec":    modulePath + "/cypher/exec",
	"expr":    modulePath + "/cypher/expr",
	"extern":  modulePath + "/search/extern",
	"lpg":     modulePath + "/graph/lpg",
	"server":  modulePath + "/bolt/server",
	"store":   modulePath + "/store",
	"txn":     modulePath + "/store/txn",

	"neo4j": "github.com/neo4j/neo4j-go-driver/v5/neo4j",
}

// goBlock is one fenced Go block; line is that of its first line of code.
type goBlock struct {
	doc, info, code string
	line            int
}

var goFence = regexp.MustCompile("^\\s*```(?:go|golang)(?:\\s+(.*))?$")

func goBlocks(doc, text string) []goBlock {
	var (
		blocks []goBlock
		cur    *goBlock
		inside bool // of a fence of another language
	)
	for i, ln := range strings.Split(text, "\n") {
		isFence := strings.HasPrefix(strings.TrimSpace(ln), fencedToggle)
		switch {
		case cur != nil && isFence:
			blocks, cur = append(blocks, *cur), nil
		case cur != nil:
			cur.code += ln + "\n"
		case inside:
			inside = !isFence
		case isFence:
			if m := goFence.FindStringSubmatch(ln); m != nil {
				cur = &goBlock{doc: doc, info: strings.TrimSpace(m[1]), line: i + 2}
			} else {
				inside = true
			}
		}
	}
	return blocks
}

var leadingImports = regexp.MustCompile(`\A\s*(?:import\s+(?:\([^)]*\)|[^\n]*)\s*)+`)

// assemble turns the block into a file. strict reports that the block has to
// compile as it stands; without it an unused variable is accepted.
func (b *goBlock) assemble() (src string, strict bool, err error) {
	at := func(offset int) string { // makes errors name the line of the document
		return fmt.Sprintf("\n//line %s:%d\n", b.doc, b.line+strings.Count(b.code[:offset], "\n"))
	}
	if strings.HasPrefix(strings.TrimSpace(b.code), "package ") || strings.Contains(b.code, "\npackage ") {
		if b.info != "" {
			return "", false, fmt.Errorf("a program takes no marker, got %q", b.info)
		}
		return at(0)[1:] + b.code, true, nil
	}

	imports, params := "", ""
	split := len(leadingImports.FindString(b.code))
	body := b.code[split:]
	given, isGiven := strings.CutPrefix(b.info, gateGiven)
	switch {
	case isGiven && split > 0:
		return "", false, errors.New("a block with " + gateGiven + " takes no import")
	case isGiven:
		for _, name := range strings.FieldsFunc(given, func(r rune) bool { return r == ',' }) {
			if givenTypes[name] == "" {
				return "", false, fmt.Errorf("%s%s: no such name in givenTypes", gateGiven, name)
			}
			params += name + " " + givenTypes[name] + ", "
		}
	case b.info != "":
		return "", false, fmt.Errorf("unknown marker %q", b.info)
	default:
		imports = at(0) + b.code[:split]
	}

	rest := at(split) + body
	if _, err := parser.ParseFile(token.NewFileSet(), "", "package p\n"+rest, 0); err != nil {
		// Not declarations, so statements.
		rest = "\nfunc _(" + params + ") error {" + rest + "\nreturn nil\n}\n"
	}
	if isGiven {
		f, err := parser.ParseFile(token.NewFileSet(), "", "package p\n"+rest, 0)
		if err != nil {
			return "", false, err
		}
		used := map[string]bool{}
		for _, id := range f.Unresolved {
			if path := givenPackages[id.Name]; path != "" && !used[path] {
				used[path] = true
				imports += "import " + strconv.Quote(path) + "\n"
			}
		}
	}
	return "package p\n" + imports + rest, !isGiven, nil
}

// checkGoBlocks returns the problems of each block, by its index.
func checkGoBlocks(t *testing.T, root string, blocks []goBlock) map[int][]string {
	t.Helper()
	type unit struct {
		file   *ast.File
		strict bool
	}
	problems := map[int][]string{}
	units := map[int]unit{}
	paths := map[string]bool{}
	fset := token.NewFileSet()
	for i := range blocks {
		b := &blocks[i]
		if reason, ok := strings.CutPrefix(b.info, gateSkip); ok {
			if strings.TrimSpace(reason) == "" {
				problems[i] = append(problems[i], gateSkip+" gives no reason")
			}
			continue
		}
		src, strict, err := b.assemble()
		if err != nil {
			problems[i] = append(problems[i], err.Error())
			continue
		}
		f, err := parser.ParseFile(fset, "", src, 0)
		if err != nil {
			problems[i] = append(problems[i], err.Error())
			continue
		}
		units[i] = unit{f, strict}
		for _, imp := range f.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(path+"/", "/internal/") {
				problems[i] = append(problems[i], path+": a user cannot import an internal package")
			}
			paths[path] = true
		}
	}

	imp := exportImporter(t, root, fset, slices.Sorted(maps.Keys(paths)))
	for i, u := range units {
		conf := types.Config{Importer: imp, Error: func(err error) {
			var te types.Error
			if errors.As(err, &te) && te.Soft && !u.strict {
				return
			}
			problems[i] = append(problems[i], err.Error())
		}}
		pkg, _ := conf.Check(u.file.Name.Name, fset, []*ast.File{u.file}, nil) // conf.Error has the errors
		if pkg.Name() == "main" && pkg.Scope().Lookup("main") == nil {
			problems[i] = append(problems[i], "package main has no func main")
		}
	}
	return problems
}

// exportImporter imports the packages of paths from the export data that the go
// command builds for them.
func exportImporter(t *testing.T, root string, fset *token.FileSet, paths []string) types.Importer {
	t.Helper()
	args := append([]string{"list", "-e", "-export", "-deps", "-f", "{{.ImportPath}}={{.Export}}", "--"}, paths...)
	stdout, stderr, err := testbin.Go(t.Context(), root, args...)
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	exports := map[string]string{}
	for ln := range strings.Lines(string(stdout)) {
		path, file, _ := strings.Cut(strings.TrimSpace(ln), "=")
		exports[path] = file
	}
	return importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		if exports[path] == "" {
			return nil, fmt.Errorf("package %s does not exist or does not build", path)
		}
		data, err := os.ReadFile(exports[path])
		return io.NopCloser(bytes.NewReader(data)), err
	})
}

// TestGuideGoBlocksCompile guards #4001: a reader who copies a Go block of a
// guide must get code that compiles.
func TestGuideGoBlocksCompile(t *testing.T) {
	testfw.Begin(t)
	root := repoRoot(t)
	var blocks []goBlock
	for _, doc := range goGuides {
		blocks = append(blocks, goBlocks(doc, readDoc(t, root, doc))...)
	}
	const changelog = "CHANGELOG.md"
	text := readDoc(t, root, changelog)
	start := strings.Index(text, "\n## [Unreleased]")
	if start < 0 {
		t.Fatalf("%s has no [Unreleased] section", changelog)
	}
	if n := strings.Index(text[start+1:], "\n## ["); n >= 0 {
		text = text[:start+1+n]
	}
	for _, b := range goBlocks(changelog, text) {
		if b.line > strings.Count(text[:start+1], "\n") {
			blocks = append(blocks, b)
		}
	}

	problems := checkGoBlocks(t, root, blocks)
	programs, skipped := 0, 0
	for i, b := range blocks {
		if strings.HasPrefix(b.info, gateSkip) {
			skipped++
		}
		if strings.Contains(b.code, "func main()") {
			programs++
		}
		if len(problems[i]) > 0 {
			t.Errorf("%s:%d: the Go block does not compile:\n\t%s", b.doc, b.line, strings.Join(problems[i], "\n\t"))
		}
	}
	t.Logf("checked %d Go blocks, %d of them programs; skipped %d", len(blocks)-skipped, programs, skipped)
	if programs == 0 || len(blocks) == skipped {
		t.Error("no program or no block was found: the check is vacuous")
	}
}

// TestGuideGoBlocksDetector requires the check to refuse each kind of broken
// block and to accept the forms the guides may use.
func TestGuideGoBlocksDetector(t *testing.T) {
	testfw.Begin(t)
	const lpgImport = "import \"" + modulePath + "/graph/lpg\"\n"
	cases := []struct{ name, info, code, want string }{
		{"program", "", "package main\n\nfunc main() {}\n", ""},
		{"program without main", "", "package main\n", "no func main"},
		{"program with an unused variable", "", "package main\n\nfunc main() { x := 1 }\n", "declared and not used"},
		{"program with a marker", gateGiven + "ctx", "package main\n\nfunc main() {}\n", "takes no marker"},
		{"former lpg.New", "", lpgImport + "\ng := lpg.New[string, float64](lpg.Config{Weightless: true})\n_ = g\n", "not enough arguments"},
		{"statements with imports", "", lpgImport + "\n_ = lpg.Config{}\n", ""},
		{"unused import", "", lpgImport + "\n_ = 1\n", "imported and not used"},
		{"declarations", "", "type T struct{}\n\nfunc (T) M() {}\n", ""},
		{"missing import", "", "_ = lpg.Config{}\n", "undefined: lpg"},
		{"missing name", "", "_ = eng\n", "undefined: eng"},
		{"given name", gateGiven + "ctx,eng", "res, err := eng.Run(ctx, \"RETURN 1\", nil)\n", ""},
		{"given name, wrong method", gateGiven + "eng", "eng.NoSuchMethod()\n", "NoSuchMethod"},
		{"unknown given name", gateGiven + "nothing", "_ = 1\n", "no such name"},
		{"syntax error", gateGiven, "x := := 1\n", "expected"},
		{"unknown package", "", "import \"" + modulePath + "/nothing\"\n\nvar _ nothing.T\n", "does not exist"},
		{"internal package", "", "import \"" + modulePath + "/internal/testbin\"\n\nvar _ = testbin.Root\n", "internal package"},
		{"unknown marker", "gate:other", "_ = 1\n", "unknown marker"},
		{"skip", gateSkip + "a signature", "func (e *Engine) M() error\n", ""},
		{"skip without a reason", gateSkip, "x\n", "no reason"},
	}
	doc := "# Title\n\n```text\n```\n"
	for _, c := range cases {
		doc += "\n   ```go " + c.info + "\n" + c.code + "   ```\n"
	}
	blocks := goBlocks("doc.md", doc)
	if len(blocks) != len(cases) {
		t.Fatalf("found %d blocks, want %d", len(blocks), len(cases))
	}
	problems := checkGoBlocks(t, repoRoot(t), blocks)
	lines := strings.Split(doc, "\n")
	for i, c := range cases {
		got := strings.Join(problems[i], "\n")
		if (got == "") != (c.want == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: problems %q, want %q", c.name, got, c.want)
		}
		if first := strings.SplitN(c.code, "\n", 2)[0]; lines[blocks[i].line-1] != first {
			t.Errorf("%s: line %d is %q, want %q", c.name, blocks[i].line, lines[blocks[i].line-1], first)
		}
	}
	// An error names the line of the document.
	if i := slices.IndexFunc(blocks, func(b goBlock) bool { return b.code == "_ = eng\n" }); !strings.Contains(problems[i][0], fmt.Sprintf("doc.md:%d:", blocks[i].line)) {
		t.Errorf("%q does not name line %d", problems[i][0], blocks[i].line)
	}
}
