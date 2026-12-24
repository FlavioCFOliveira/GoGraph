package cypherfront_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/cypher/tck"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/cyphergen"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// corpusPath is the examples corpus, relative to this package's directory.
const corpusPath = "../../../../cypher/parser/testdata/examples-corpus.json"

// corpusStatements returns the text of every statement of the examples corpus.
func corpusStatements(t testing.TB) []string {
	t.Helper()
	raw, err := os.ReadFile(corpusPath)
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Statements []struct{ Text string }
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("decode %s: %v", corpusPath, err)
	}
	if len(f.Statements) == 0 {
		t.Fatalf("%s holds no statement", corpusPath)
	}
	out := make([]string, len(f.Statements))
	for i, s := range f.Statements {
		out[i] = s.Text
	}
	return out
}

// tckScenarios loads the TCK scenarios once.
var tckScenarios = sync.OnceValues(tck.LoadScenarios)

// tckQueries returns the distinct queries of the TCK, in file order.
func tckQueries(t testing.TB) []string {
	t.Helper()
	all, err := tckScenarios()
	if err != nil {
		t.Fatal(err)
	}
	seen := make(map[string]struct{}, len(all))
	var out []string
	for _, s := range all {
		if _, dup := seen[s.Query]; dup || s.SkipReason != tck.SkipNone {
			continue
		}
		seen[s.Query] = struct{}{}
		out = append(out, s.Query)
	}
	if len(out) < 1000 {
		t.Fatalf("the TCK yields %d distinct queries", len(out))
	}
	return out
}

// parsed is the outcome of parser.Parse for one statement.
type parsed struct {
	tree ast.Query
	err  error
}

// tckParsed parses the statements of the TCK once: several tests read their ASTs,
// and parsing them is most of the time of this package.
var tckParsed = sync.OnceValue(func() map[string]parsed {
	all, err := tckScenarios()
	if err != nil {
		return nil // tckQueries reports it
	}
	out := make(map[string]parsed, len(all))
	for _, s := range all {
		if _, dup := out[s.Query]; !dup {
			tree, err := parser.Parse(s.Query)
			out[s.Query] = parsed{tree, err}
		}
	}
	return out
})

// parse is parser.Parse with the ASTs of the TCK shared between tests. The caller
// must only read the AST: ir.FromAST, which names the anonymous entities of its
// argument, needs one of its own.
func parse(q string) (ast.Query, error) {
	if p, ok := tckParsed()[q]; ok {
		return p.tree, p.err
	}
	return parser.Parse(q)
}

// schema is the vocabulary of the generated statements and of the engine
// fixture of the AutoParam test.
var schema = cyphergen.Schema{
	Labels:   []string{"A", "B"},
	RelTypes: []string{"T", "U"},
	PropKeys: []cyphergen.PropKey{
		{Name: "b", Kinds: []value.PropertyKind{value.PropBool}},
		{Name: "f", Kinds: []value.PropertyKind{value.PropFloat64}},
		{Name: "i", Kinds: []value.PropertyKind{value.PropInt64}},
		{Name: "s", Kinds: []value.PropertyKind{value.PropString}},
	},
	Indexes: []paged.IndexSpec{{Name: "ix_a_i", Token: "A", PropKey: "i", Entity: record.SchemaNodes, Kind: 2}},
}

// generated returns n statements, three of the Full profile to one of the
// Adversarial one, which takes several times as long to parse.
func generated(r *rand.Rand, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i], _ = cyphergen.Gen(r, schema, testfw.Pick(r, []cyphergen.Profile{cyphergen.Full, cyphergen.Full, cyphergen.Full, cyphergen.Adversarial}))
	}
	return out
}

// source is one named list of inputs.
type source struct {
	name    string
	queries []string
}

// sources returns the inputs of the parser properties: the corpus, the TCK and n
// generated statements.
func sources(t testing.TB, r *rand.Rand, n int) []source {
	t.Helper()
	return []source{{"corpus", corpusStatements(t)}, {"tck", tckQueries(t)}, {"generated", generated(r, n)}}
}

var (
	positionType = reflect.TypeFor[ast.Position]()
	itemType     = reflect.TypeFor[ast.ProjectionItem]()
	binaryType   = reflect.TypeFor[ast.BinaryOp]()
)

// dump renders every field of an AST, so two ASTs are equal exactly when their
// dumps are. With source unset it leaves out what records the spelling of the
// source and not the structure: the positions, ProjectionItem.Text and
// BinaryOp.Parenthesized, which Print sets by writing every parenthesis.
func dump(q ast.Query, source bool) string {
	var b strings.Builder
	dumpValue(&b, reflect.ValueOf(q), source)
	return b.String()
}

func dumpValue(b *strings.Builder, v reflect.Value, source bool) {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			b.WriteString("nil")
			return
		}
		dumpValue(b, v.Elem(), source)
	case reflect.Struct:
		t := v.Type()
		b.WriteString(t.Name())
		b.WriteByte('{')
		for i := range t.NumField() {
			f := t.Field(i)
			if !source && (f.Type == positionType || t == itemType && f.Name == "Text" || t == binaryType && f.Name == "Parenthesized") {
				continue
			}
			b.WriteString(f.Name)
			b.WriteByte(':')
			dumpValue(b, v.Field(i), source)
			b.WriteByte(' ')
		}
		b.WriteByte('}')
	case reflect.Slice:
		if v.IsNil() {
			b.WriteString("nil")
			return
		}
		b.WriteByte('[')
		for i := range v.Len() {
			dumpValue(b, v.Index(i), source)
			b.WriteByte(' ')
		}
		b.WriteByte(']')
	case reflect.String:
		b.WriteString(strconv.Quote(v.String()))
	case reflect.Bool:
		b.WriteString(strconv.FormatBool(v.Bool()))
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		b.WriteString(strconv.FormatInt(v.Int(), 10))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		b.WriteString(strconv.FormatUint(v.Uint(), 10))
	case reflect.Float64:
		b.WriteString(strconv.FormatFloat(v.Float(), 'g', -1, 64))
	default:
		panic(fmt.Sprintf("dump: AST field of kind %s: extend the dump", v.Kind()))
	}
}

// firstDifference returns the stretch around the first byte where a and b differ.
func firstDifference(a, b string) string {
	i := 0
	for i < len(a) && i < len(b) && a[i] == b[i] {
		i++
	}
	around := func(s string) string { return s[min(max(0, i-60), len(s)):min(len(s), i+60)] }
	return fmt.Sprintf("at byte %d:\n  %s\n  %s", i, around(a), around(b))
}

// typedParseError reports why err is not an error Parse may return, or "".
// A panic the parser converted to a ParseError is a defect.
func typedParseError(err error) string {
	var pe *parser.ParseError
	var se *parser.SemaError
	switch {
	case errors.As(err, &pe):
		if strings.Contains(pe.Message, "parser panic") {
			return "the generated parser panicked: " + pe.Message
		}
		return ""
	case errors.As(err, &se):
		return ""
	}
	return fmt.Sprintf("untyped error %T: %v", err, err)
}

// checkEach runs check on every query of src. check returns "" or what is wrong; the
// first few failures are reported.
func checkEach(t *testing.T, src source, check func(q string) string) {
	t.Helper()
	const maxReported = 10
	failed := 0
	for _, q := range src.queries {
		if msg := check(q); msg != "" {
			failed++
			if failed <= maxReported {
				t.Errorf("%s\n  query %s", msg, abbreviate(q))
			}
		}
	}
	t.Logf("%s: %d of %d checked statements pass", src.name, len(src.queries)-failed, len(src.queries))
}

func abbreviate(q string) string {
	if len(q) > 600 {
		return strconv.Quote(q[:600]) + fmt.Sprintf(" … (%d bytes)", len(q))
	}
	return strconv.Quote(q)
}
