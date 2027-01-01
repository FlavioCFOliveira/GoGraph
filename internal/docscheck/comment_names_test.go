package docscheck

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// acceptedNames lists the names in comments that no code of the module has and
// that are right all the same, each with the reason.
const acceptedNames = "internal/docscheck/testdata/comment_names.txt"

var (
	// A link stands alone, as in go/doc: an index expression is none.
	commentLink = regexp.MustCompile(`(?:^|[^\w\])}-])\[\*?((?:[\w-]+/)*[A-Za-z_]\w*(?:\.[A-Za-z_]\w*){0,2})\](?:$|[^\w\[({:])`)
	commentSpan = regexp.MustCompile("`([A-Za-z_]\\w*(?:\\.[A-Za-z_]\\w*){0,2})(?:\\(\\))?`")
	stringWord  = regexp.MustCompile(`[A-Za-z_]\w*`)
	pathVersion = regexp.MustCompile(`^v\d+$`)
	// A label is a finding of an audit or a work-log entry ([D1], [c4278]); a file
	// name is for the reader to open.
	labelOrFile = regexp.MustCompile(`^[A-Za-z]{1,2}\d+$|\.(?:go|md)$`)
)

// codeNames is what the Go files of the module declare and use.
type codeNames struct {
	// idents holds every identifier and every word of a string literal.
	idents map[string]bool
	// packages maps a package name to what its files declare: "Name" and
	// "Type.Member". Packages of one name are one entry.
	packages map[string]map[string]bool
	// types maps a type name to its methods and fields; embeds holds the types
	// that embed another, whose promoted members are not listed.
	types  map[string]map[string]bool
	embeds map[string]bool
	// external holds the names under which packages of other modules, the
	// standard library included, are imported.
	external map[string]bool
	// aliases maps other names under which packages of the module are imported to
	// the packages' own names.
	aliases map[string]map[string]bool
}

// commentName is a name a comment refers to.
type commentName struct {
	name string
	link bool
	pos  token.Position
}

func newCodeNames() *codeNames {
	return &codeNames{
		idents: map[string]bool{}, packages: map[string]map[string]bool{},
		types: map[string]map[string]bool{}, embeds: map[string]bool{}, external: map[string]bool{},
		aliases: map[string]map[string]bool{},
	}
}

// packageBase returns the name a package has by its import path.
func packageBase(p string) string {
	if pathVersion.MatchString(path.Base(p)) {
		p = path.Dir(p)
	}
	return path.Base(p)
}

func (c *codeNames) member(pkg, typ, name string) {
	if c.types[typ] == nil {
		c.types[typ] = map[string]bool{}
	}
	c.types[typ][name] = true
	c.packages[pkg][typ+"."+name] = true
}

// add takes the names of one parsed file.
func (c *codeNames) add(f *ast.File) {
	pkg := strings.TrimSuffix(f.Name.Name, "_test")
	if c.packages[pkg] == nil {
		c.packages[pkg] = map[string]bool{}
	}
	for _, im := range f.Imports {
		p := strings.Trim(im.Path.Value, `"`)
		base := packageBase(p)
		name := base
		if im.Name != nil {
			name = im.Name.Name
		}
		if !strings.HasPrefix(p, "github.com/FlavioCFOliveira/GoGraph") {
			c.external[name] = true
		} else if name != base {
			if c.aliases[name] == nil {
				c.aliases[name] = map[string]bool{}
			}
			c.aliases[name][base] = true
		}
	}
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil {
				c.packages[pkg][d.Name.Name] = true
			} else if len(d.Recv.List) == 1 {
				c.member(pkg, typeName(d.Recv.List[0].Type), d.Name.Name)
			}
		case *ast.GenDecl:
			for _, s := range d.Specs {
				c.spec(pkg, s)
			}
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CommentGroup:
			return false
		case *ast.Ident:
			c.idents[n.Name] = true
		case *ast.BasicLit:
			if n.Kind == token.STRING {
				for _, w := range stringWord.FindAllString(n.Value, -1) {
					c.idents[w] = true
				}
			}
		}
		return true
	})
}

func (c *codeNames) spec(pkg string, s ast.Spec) {
	switch s := s.(type) {
	case *ast.ValueSpec:
		for _, n := range s.Names {
			c.packages[pkg][n.Name] = true
		}
	case *ast.TypeSpec:
		c.packages[pkg][s.Name.Name] = true
		if c.types[s.Name.Name] == nil {
			c.types[s.Name.Name] = map[string]bool{}
		}
		var fields *ast.FieldList
		switch t := s.Type.(type) {
		case *ast.StructType:
			fields = t.Fields
		case *ast.InterfaceType:
			fields = t.Methods
		default: // an alias or a defined type has the members of the other type
			c.embeds[s.Name.Name] = true
			return
		}
		for _, f := range fields.List {
			if len(f.Names) == 0 {
				c.embeds[s.Name.Name] = true
				c.member(pkg, s.Name.Name, typeName(f.Type))
			}
			for _, n := range f.Names {
				c.member(pkg, s.Name.Name, n.Name)
			}
		}
	}
}

// has reports whether typ has the member name, or may have it by embedding.
func (c *codeNames) has(typ, name string) bool {
	return c.types[typ][name] || c.embeds[typ] && c.idents[name]
}

// resolves reports whether n names something. A span is a looser reference than a
// link: its first parts may be a variable or a column.
func (c *codeNames) resolves(n commentName) bool {
	parts := strings.Split(n.name[strings.LastIndex(n.name, "/")+1:], ".")
	if dir := path.Dir(n.name); dir != "." && len(parts) > 1 {
		parts[0] = packageBase(path.Join(dir, parts[0]))
	}
	last := parts[len(parts)-1]
	if len(parts) == 1 {
		return c.idents[last] || c.packages[last] != nil
	}
	first := parts[0]
	if c.external[first] {
		return true
	}
	for _, pkg := range append(slices.Collect(maps.Keys(c.aliases[first])), first) {
		if c.packages[pkg][strings.Join(parts[1:], ".")] || c.packages[pkg] != nil && len(parts) == 3 && c.has(parts[1], last) {
			return true
		}
	}
	if len(parts) == 2 && c.has(first, last) {
		return true
	}
	return !n.link && c.packages[first] == nil && c.types[first] == nil && c.idents[last]
}

// namesInComment returns the links of a comment, and the code spans that look like
// Go names: a word with a capital and a small letter. Lines of code are left out.
func namesInComment(fset *token.FileSet, cm *ast.Comment) []commentName {
	var out []commentName
	pos := fset.Position(cm.Pos())
	for i, line := range strings.Split(cm.Text, "\n") {
		text := strings.TrimPrefix(strings.TrimPrefix(line, "//"), "/*")
		if strings.HasPrefix(text, "\t") || strings.HasPrefix(line, "//nolint") {
			continue
		}
		at := pos
		at.Line += i
		for _, m := range commentLink.FindAllStringSubmatch(text, -1) {
			if !labelOrFile.MatchString(m[1]) {
				out = append(out, commentName{name: m[1], link: true, pos: at})
			}
		}
		for _, m := range commentSpan.FindAllStringSubmatch(text, -1) {
			last := m[1][strings.LastIndex(m[1], ".")+1:]
			if strings.ContainsFunc(last, unicode.IsUpper) && strings.ContainsFunc(last, unicode.IsLower) {
				out = append(out, commentName{name: m[1], pos: at})
			}
		}
	}
	return out
}

// readModule parses every Go file below root and returns the names of the code and
// of the comments. Files under testdata are no code of the module.
func readModule(root string) (*codeNames, []commentName, error) {
	var files []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && p != root && (strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata"):
			return filepath.SkipDir
		case !d.IsDir() && strings.HasSuffix(p, ".go"):
			files = append(files, p)
		}
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("walk the module: %w", err)
	}
	fset := token.NewFileSet()
	parsed, errs := make([]*ast.File, len(files)), make([]error, len(files))
	var wg sync.WaitGroup
	slots := make(chan struct{}, runtime.GOMAXPROCS(0))
	for i, p := range files {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; wg.Done() }()
			parsed[i], errs[i] = parser.ParseFile(fset, p, nil, parser.ParseComments|parser.SkipObjectResolution)
		}()
	}
	wg.Wait()
	code := newCodeNames()
	var names []commentName
	for i, f := range parsed {
		if errs[i] != nil {
			return nil, nil, fmt.Errorf("parse a Go file: %w", errs[i])
		}
		code.add(f)
		for _, g := range f.Comments {
			for _, cm := range g.List {
				names = append(names, namesInComment(fset, cm)...)
			}
		}
	}
	return code, names, nil
}

// parseAccepted reads the list of accepted names: a name, a space and the reason.
func parseAccepted(text string) (map[string]bool, error) {
	out := map[string]bool{}
	for i, line := range strings.Split(text, "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, why, _ := strings.Cut(line, " ")
		if strings.TrimSpace(why) == "" || out[name] {
			return nil, fmt.Errorf("line %d: %q has no reason, or is listed twice", i+1, name)
		}
		out[name] = true
	}
	return out, nil
}

// unresolved returns one message for each name that is neither in the code nor
// accepted, and one for each accepted name that is not needed.
func unresolved(code *codeNames, names []commentName, accepted map[string]bool, root string) []string {
	var out []string
	unused := maps.Clone(accepted)
	for _, n := range names {
		if code.resolves(n) {
			continue
		}
		if accepted[n.name] {
			delete(unused, n.name)
			continue
		}
		file, err := filepath.Rel(root, n.pos.Filename)
		if err != nil {
			file = n.pos.Filename
		}
		out = append(out, fmt.Sprintf("%s:%d: the comment names %s, which the module does not have", file, n.pos.Line, n.name))
	}
	for _, name := range slices.Sorted(maps.Keys(unused)) {
		out = append(out, fmt.Sprintf("%s: %s is not needed any more", acceptedNames, name))
	}
	return out
}

// TestCommentNamesResolve requires every doc link ([Name], [pkg.Name],
// [Type.Method]) and every Go name in backticks in the comments of the module to
// name something that exists. Names in plain text are not checked: nothing tells
// them from other words. Correct a comment that fails; add a name to the list only
// when it belongs to another project, a file format or a query.
func TestCommentNamesResolve(t *testing.T) {
	testfw.Begin(t)
	root := repoRoot(t)
	accepted, err := parseAccepted(readDoc(t, root, acceptedNames))
	if err != nil {
		t.Fatalf("%s: %v", acceptedNames, err)
	}
	code, names, err := readModule(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, msg := range unresolved(code, names, accepted, root) {
		t.Error(msg)
	}
	t.Logf("checked %d names in comments, %d accepted", len(names), len(accepted))
	if len(names) < 5000 {
		t.Errorf("only %d names found in the comments: the check is vacuous", len(names))
	}
}

// TestCommentNamesDetector plants comments in a module of one file and requires
// exactly the names that do not exist to be reported.
func TestCommentNamesDetector(t *testing.T) {
	env := testfw.Begin(t)
	const src = "package shop\n\n" +
		"import \"context\"\n\n" +
		"// Cart holds items. See [Cart.Add], [*Cart], [shop.Cart], [context.Canceled] and `NewCart`.\n" +
		"// Gone: [Basket], [Cart.Remove], [shop.Basket] and `NewBasket()`. Accepted: `HashMap`.\n" +
		"// No names: items[Index], P[nM][nD], `MATCH`, `price` and\n" +
		"//\n" +
		"//\t[Table] uint64\n" +
		"type Cart struct{ items []int }\n\n" +
		"// Add adds. In the deleted text form Basket is not checked.\n" +
		"func (c *Cart) Add(ctx context.Context) { c.items = append(c.items, 1) /* [Shelf] */ }\n\n" +
		"// NewCart makes one.\nfunc NewCart() *Cart { return nil }\n"
	root := env.TempDir()
	if err := os.WriteFile(filepath.Join(root, "shop.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	code, names, err := readModule(root)
	if err != nil {
		t.Fatal(err)
	}
	got := unresolved(code, names, map[string]bool{"HashMap": true, "TreeMap": true}, root)
	missing := []string{"6 Basket", "6 Cart.Remove", "6 shop.Basket", "6 NewBasket", "13 Shelf"}
	want := make([]string, 0, len(missing)+1)
	for _, n := range missing {
		line, name, _ := strings.Cut(n, " ")
		want = append(want, fmt.Sprintf("shop.go:%s: the comment names %s, which the module does not have", line, name))
	}
	want = append(want, acceptedNames+": TreeMap is not needed any more")
	if !slices.Equal(got, want) {
		t.Errorf("reported:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, bad := range []string{"HashMap", "HashMap Java\nHashMap Java"} {
		if _, err := parseAccepted(bad); err == nil {
			t.Errorf("the list %q was accepted", bad)
		}
	}
}
