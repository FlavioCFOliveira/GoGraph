package randgen

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"path/filepath"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/shapegen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// valuePkgDir is the source directory of graph/lpg/value.
const valuePkgDir = "../../../graph/lpg/value"

// propertyKindConsts returns the names of the constants of type PropertyKind
// declared in graph/lpg/value, read from its source: a typed constant, and
// each untyped constant that follows one in the same iota block.
func propertyKindConsts(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(valuePkgDir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	fset := token.NewFileSet()
	for _, path := range files {
		if filepath.Ext(path) != ".go" || len(path) > 8 && path[len(path)-8:] == "_test.go" {
			continue
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			inKind := false
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				switch {
				case vs.Type != nil:
					id, ok := vs.Type.(*ast.Ident)
					inKind = ok && id.Name == "PropertyKind"
				case len(vs.Values) > 0:
					inKind = false // an explicit untyped value leaves the block's type
				}
				if inKind {
					for _, n := range vs.Names {
						names = append(names, n.Name)
					}
				}
			}
		}
	}
	return names
}

// kindNames maps each PropertyKind constant to its name in graph/lpg/value.
var kindNames = map[value.PropertyKind]string{
	value.PropString: "PropString", value.PropInt64: "PropInt64", value.PropFloat64: "PropFloat64",
	value.PropBool: "PropBool", value.PropTime: "PropTime", value.PropBytes: "PropBytes",
	value.PropList: "PropList", value.PropTemporal: "PropTemporal", value.PropPoint: "PropPoint",
}

// TestEveryPropertyKindProduced enumerates the PropertyKind constants from the
// value package's source and checks that Kinds lists exactly them and that
// PropertyValue produces each, so a kind added to the value package without
// generator support fails here.
func TestEveryPropertyKindProduced(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	consts := propertyKindConsts(t)
	if len(consts) == 0 {
		t.Fatal("no PropertyKind constant found in the value package source")
	}
	listed := make([]string, 0, len(allKinds))
	for _, k := range Kinds() {
		listed = append(listed, kindNames[k])
	}
	slices.Sort(consts)
	slices.Sort(listed)
	if !slices.Equal(consts, listed) {
		t.Fatalf("value package constants %v, Kinds lists %v", consts, listed)
	}
	seen := map[value.PropertyKind]bool{}
	for range 2000 {
		seen[PropertyValue(r, nil, 64).Kind()] = true
	}
	for _, k := range Kinds() {
		if !seen[k] {
			t.Errorf("%s never produced", kindNames[k])
		}
	}
}

// TestPropertyValueRoundTrip checks that every generated value is accepted by
// the store's VE1 codec (store/record AppendValue) and decodes to an equal
// value, that string and byte payloads respect maxBytes, that lists are flat,
// and that the requested kinds are honoured.
func TestPropertyValueRoundTrip(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	cases := []struct {
		name     string
		kinds    []value.PropertyKind
		maxBytes int
		draws    int
	}{
		{"all", nil, 300, 1500},
		{"zero-bytes", nil, 0, 1500},
		{"list-only", []value.PropertyKind{value.PropList}, 200, 1500},
		{"strings-and-lists", []value.PropertyKind{value.PropString, value.PropList}, 2000, 1500},
		{"strings", []value.PropertyKind{value.PropString}, 64, 2000},
		{"big", []value.PropertyKind{value.PropString, value.PropBytes}, 1 << 21, 40},
	}
	advStrs := shapegen.AdversarialStrings()[:9] // the 1 MiB entry is last
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			adversarial := 0
			for range tc.draws {
				v := PropertyValue(r, tc.kinds, tc.maxBytes)
				if tc.kinds != nil && !slices.Contains(tc.kinds, v.Kind()) {
					t.Fatalf("kind %d not requested", v.Kind())
				}
				if n := totalPayload(v); n > tc.maxBytes {
					t.Fatalf("payload %d bytes > maxBytes %d", n, tc.maxBytes)
				}
				if str, ok := v.String(); ok && slices.Contains(advStrs, str) && str != "" && str != "ascii" {
					adversarial++
				}
				checkRoundTrip(t, v)
			}
			// String draws only: 1/10 adversarial, 7 of the 9 entries within
			// 64 bytes are counted (the empty and "ascii" ones are not
			// distinctive): about 1.6 % of 2000 draws.
			if tc.name == "strings" && adversarial == 0 {
				t.Error("no shapegen adversarial string drawn")
			}
		})
	}
}

// totalPayload is the string and byte-slice length of v, its elements' for a
// list.
func totalPayload(v value.PropertyValue) int {
	if l, ok := v.List(); ok {
		n := 0
		for _, e := range l {
			n += totalPayload(e)
		}
		return n
	}
	return payloadLen(v)
}

// checkRoundTrip fails t unless v encodes with record.AppendValue and decodes
// to an equal value.
func checkRoundTrip(t testing.TB, v value.PropertyValue) {
	t.Helper()
	b, err := record.AppendValue(nil, v)
	if err != nil {
		t.Fatalf("AppendValue(kind %d): %v", v.Kind(), err)
	}
	back, err := record.DecodeValue(record.Kind(b[0]), b[1:])
	if err != nil {
		t.Fatalf("DecodeValue(kind %d): %v", v.Kind(), err)
	}
	if !sameValue(v, back) {
		t.Fatalf("round trip changed kind %d value", v.Kind())
	}
}

// sameValue compares property values exactly: floats bitwise (NaN equals
// itself), times by instant.
func sameValue(a, b value.PropertyValue) bool {
	if a.Kind() != b.Kind() {
		return false
	}
	switch a.Kind() {
	case value.PropString:
		x, _ := a.String()
		y, _ := b.String()
		return x == y
	case value.PropInt64:
		x, _ := a.Int64()
		y, _ := b.Int64()
		return x == y
	case value.PropFloat64:
		x, _ := a.Float64()
		y, _ := b.Float64()
		return math.Float64bits(x) == math.Float64bits(y)
	case value.PropBool:
		x, _ := a.Bool()
		y, _ := b.Bool()
		return x == y
	case value.PropTime:
		x, _ := a.Time()
		y, _ := b.Time()
		return x.Equal(y)
	case value.PropBytes:
		x, _ := a.Bytes()
		y, _ := b.Bytes()
		return bytes.Equal(x, y)
	case value.PropList:
		x, _ := a.List()
		y, _ := b.List()
		return slices.EqualFunc(x, y, sameValue)
	case value.PropTemporal:
		x, _ := a.Temporal()
		y, _ := b.Temporal()
		return x == y
	case value.PropPoint:
		x, _ := a.Point()
		y, _ := b.Point()
		return samePoint(x, y)
	}
	return false
}
