package docscheck

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

const frameworkDoc = "docs/test-framework.md"

var (
	codeSpan   = regexp.MustCompile("`([^`\n]+)`")
	envName    = regexp.MustCompile(`\b[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+\b`)
	makeCall   = regexp.MustCompile(`\bmake ([a-z][a-z0-9-]*)`)
	goName     = regexp.MustCompile(`^([a-z][a-z0-9]*)\.([A-Z]\w*)(?:\.([A-Z]\w*))?$`)
	goSelector = regexp.MustCompile(`\b([a-z][a-z0-9]*)\.([A-Z]\w*)`)
	testName   = regexp.MustCompile(`^Test[A-Z]\w*$`)
	notAnchor  = regexp.MustCompile(`[^\w\- ]`)
)

// tree is what the check reads of the module.
type tree struct {
	root string
	// dirs maps the base name of each directory with Go files to its paths.
	dirs map[string][]string
	// words holds every word, with inner hyphens, of the Go files, the Makefile
	// and the scripts; targets the targets of the Makefile.
	words, targets map[string]bool
	// names caches the declarations of a directory.
	names map[string]map[string]bool
}

// skipDirs are the top-level directories the document names nothing of, or, for
// docs, where a name proves nothing.
var skipDirs = []string{"bench", "docs", "examples", "gg-out", "release-notes", "tools"}

func readTree(t *testing.T) *tree {
	t.Helper()
	tr := &tree{
		root: repoRoot(t), dirs: map[string][]string{}, words: map[string]bool{},
		targets: map[string]bool{}, names: map[string]map[string]bool{},
	}
	makefile := readDoc(t, tr.root, "Makefile")
	addWords(tr.words, makefile)
	for _, m := range regexp.MustCompile(`(?m)^([a-z][a-z0-9-]*):`).FindAllStringSubmatch(makefile, -1) {
		tr.targets[m[1]] = true
	}
	err := filepath.WalkDir(tr.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(tr.root, p)
		if err != nil {
			return err
		}
		if d.IsDir() {
			if rel != "." && (strings.HasPrefix(d.Name(), ".") || slices.Contains(skipDirs, rel) || d.Name() == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		isGo := strings.HasSuffix(p, ".go")
		// This file names what does not exist.
		if (!isGo && filepath.Dir(rel) != "scripts") || d.Name() == "test_framework_test.go" {
			return nil
		}
		addWords(tr.words, readDoc(t, tr.root, rel))
		dir := filepath.Dir(rel)
		if base := filepath.Base(dir); isGo && !slices.Contains(tr.dirs[base], dir) {
			tr.dirs[base] = append(tr.dirs[base], dir)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk the module: %v", err)
	}
	return tr
}

// addWords adds the words of text, a hyphen between word characters included.
func addWords(words map[string]bool, text string) {
	isWord := func(c byte) bool {
		return c == '_' || c == '-' || ('0' <= c && c <= '9') || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z')
	}
	for i := 0; i < len(text); {
		if !isWord(text[i]) {
			i++
			continue
		}
		start := i
		for i < len(text) && isWord(text[i]) {
			i++
		}
		words[strings.Trim(text[start:i], "-")] = true
	}
}

// declares reports whether a package named pkg declares name ("Func", "Type",
// "Type.Method" or "Type.Field"), in any file, whatever its build tags.
func (tr *tree) declares(pkg, name string) (bool, error) {
	for _, dir := range tr.dirs[pkg] {
		names, ok := tr.names[dir]
		if !ok {
			var err error
			if names, err = declarations(filepath.Join(tr.root, dir)); err != nil {
				return false, err
			}
			tr.names[dir] = names
		}
		if names[name] {
			return true, nil
		}
	}
	return false, nil
}

func declarations(dir string) (map[string]bool, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for _, file := range files {
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				name := d.Name.Name
				if d.Recv != nil && len(d.Recv.List) == 1 {
					name = typeName(d.Recv.List[0].Type) + "." + name
				}
				names[name] = true
			case *ast.GenDecl:
				for _, s := range d.Specs {
					addSpec(names, s)
				}
			}
		}
	}
	return names, nil
}

// typeName returns the name of a receiver type, without pointer and type
// parameters.
func typeName(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.StarExpr:
		return typeName(x.X)
	case *ast.IndexExpr:
		return typeName(x.X)
	case *ast.IndexListExpr:
		return typeName(x.X)
	case *ast.Ident:
		return x.Name
	}
	return ""
}

func addSpec(names map[string]bool, s ast.Spec) {
	switch s := s.(type) {
	case *ast.ValueSpec:
		for _, n := range s.Names {
			names[n.Name] = true
		}
	case *ast.TypeSpec:
		names[s.Name.Name] = true
		var members *ast.FieldList
		switch t := s.Type.(type) {
		case *ast.StructType:
			members = t.Fields
		case *ast.InterfaceType:
			members = t.Methods
		default:
			return
		}
		for _, f := range members.List {
			for _, n := range f.Names {
				names[s.Name.Name+"."+n.Name] = true
			}
		}
	}
}

// checkSpan returns why a code span of the document names nothing that exists,
// "" when it does.
func (tr *tree) checkSpan(span string) (string, error) {
	if m := goName.FindStringSubmatch(span); m != nil {
		name := m[2]
		if m[3] != "" {
			name += "." + m[3]
		}
		if ok, err := tr.declares(m[1], name); err != nil || ok {
			return "", err
		}
		return fmt.Sprintf("no package %s declares %s", m[1], name), nil
	}
	switch {
	case testName.MatchString(span):
		if !tr.words[span] {
			return "no such test", nil
		}
	case strings.HasPrefix(span, "make "), envName.MatchString(span):
		// Targets and variables are checked wherever they occur.
	case strings.HasPrefix(span, "go test"), strings.HasPrefix(span, "-"), strings.HasPrefix(span, "package x"):
		// Commands and flags of the go tool.
	case span == "Makefile", strings.Contains(span, "/"):
		path, _, _ := strings.Cut(span, "<") // a placeholder ends the path
		_, err := os.Stat(filepath.Join(tr.root, path))
		if errors.Is(err, fs.ErrNotExist) {
			return "no such path", nil
		}
		return "", err
	default: // a word or a value of the sources
		for _, w := range strings.FieldsFunc(span, func(r rune) bool { return strings.ContainsRune(" =:.<>*…,()", r) }) {
			if !tr.words[w] {
				return fmt.Sprintf("the sources never write %q", w), nil
			}
		}
	}
	return "", nil
}

// TestTestFrameworkDoc requires every Go identifier, test, path, environment
// variable, make target and link of docs/test-framework.md to exist, and no
// restated layer budget (rmp #3694).
func TestTestFrameworkDoc(t *testing.T) {
	testfw.Begin(t)
	tr := readTree(t)
	doc := readDoc(t, tr.root, frameworkDoc)
	prose, blocks := splitFences(doc)
	missing := func(name, why string) {
		t.Helper()
		t.Errorf("%s names %q: %s", frameworkDoc, name, why)
	}

	spans := codeSpan.FindAllStringSubmatch(prose, -1)
	for _, m := range spans {
		why, err := tr.checkSpan(m[1])
		if err != nil {
			t.Fatalf("%s: %v", m[1], err)
		}
		if why != "" {
			missing(m[1], why)
		}
	}
	envs := envName.FindAllString(doc, -1)
	for _, name := range envs {
		if !tr.words[name] {
			missing(name, "no such variable")
		}
	}
	targets := makeCall.FindAllStringSubmatch(doc, -1)
	for _, m := range targets {
		if !tr.targets[m[1]] {
			missing("make "+m[1], "no such target")
		}
	}
	selectors := 0
	for _, m := range goSelector.FindAllStringSubmatch(blocks, -1) {
		if m[1] == "testing" {
			continue
		}
		selectors++
		ok, err := tr.declares(m[1], m[2])
		if err != nil {
			t.Fatal(err)
		}
		if !ok && len(tr.dirs[m[1]]) > 0 {
			missing(m[0], "no such declaration")
		}
	}
	links := mdLink.FindAllStringSubmatch(stripCode(doc), -1)
	for _, m := range links {
		path, anchor, _ := strings.Cut(m[1], "#")
		switch {
		case path == "" && !slices.Contains(anchors(prose), anchor):
			missing(m[1], "no such heading")
		case path != "" && !strings.Contains(path, "://"):
			if _, err := os.Stat(filepath.Join(tr.root, "docs", path)); err != nil {
				missing(m[1], "the link resolves to no file")
			}
		}
	}
	if m := regexp.MustCompile(`\b(60|240) s\b`).FindString(doc); m != "" {
		t.Errorf("%s restates the budget figure %q, which docs/test-layers.md owns", frameworkDoc, m)
	}
	t.Logf("checked %d code spans, %d variables, %d make targets, %d selectors, %d links", len(spans), len(envs), len(targets), selectors, len(links))
	if len(spans) < 100 || len(envs) == 0 || len(targets) == 0 || selectors == 0 || len(links) == 0 {
		t.Error("a kind of name was not found in the document: the check is vacuous")
	}
}

// TestTestFrameworkDocDetector requires the check to refuse one name of each kind
// that does not exist.
func TestTestFrameworkDocDetector(t *testing.T) {
	testfw.Begin(t)
	tr := readTree(t)
	for span, want := range map[string]bool{
		"testfw.Begin": true, "testfw.Env.TempDir": true, "faultfs.Config.DiskQuota": true, "tpoint.Install": true,
		"testfw.Began": false, "testfw.Env.TempDirs": false, "nopackage.Begin": false,
		"TestDetectors": true, "TestNoSuchDetector": false, "internal/testfw": true, "internal/nothing": false,
		"cit-Patents": true, "no-such-value-anywhere": false,
	} {
		why, err := tr.checkSpan(span)
		if err != nil {
			t.Fatal(err)
		}
		if (why == "") != want {
			t.Errorf("%q: accepted %t, want %t (%s)", span, why == "", want, why)
		}
	}
	for name, want := range map[string]bool{"GOGRAPH_TEST_SEED": true, "GOGRAPH_TEST_NOTHING": false} {
		if tr.words[name] != want {
			t.Errorf("variable %s: found %t, want %t", name, tr.words[name], want)
		}
	}
	for name, want := range map[string]bool{"test-fw": true, "test-nothing": false} {
		if tr.targets[name] != want {
			t.Errorf("make target %s: found %t, want %t", name, tr.targets[name], want)
		}
	}
}

// splitFences returns doc without its fenced code blocks, and the blocks.
func splitFences(doc string) (prose, blocks string) {
	var out [2]strings.Builder
	in := 0
	for line := range strings.Lines(doc) {
		if strings.HasPrefix(line, fencedToggle) {
			in = 1 - in
			continue
		}
		out[in].WriteString(line)
	}
	return out[0].String(), out[1].String()
}

// anchors returns the anchors GitHub gives the second-level headings of prose.
func anchors(prose string) []string {
	var out []string
	for line := range strings.Lines(prose) {
		if title, ok := strings.CutPrefix(line, "## "); ok {
			title = notAnchor.ReplaceAllString(strings.ToLower(strings.TrimSpace(title)), "")
			out = append(out, strings.ReplaceAll(title, " ", "-"))
		}
	}
	return out
}
