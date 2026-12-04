package gen

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/tools/neo4jdiff/internal/dinkel/models/opencypher/schema"
	"github.com/FlavioCFOliveira/GoGraph/tools/neo4jdiff/internal/target"
)

var testSnap = target.Snapshot{
	NodeLabels: []string{"A", "B"},
	RelTypes:   []string{"T"},
	Properties: []target.SchemaRow{
		{Key: "i", Value: int64(3)}, {Key: "f", Value: 1e21}, {Key: "s", Value: `q"\`},
		{Key: "l", Value: []any{int64(1), int64(2)}}, {Key: "mixed", Value: []any{int64(1), "x"}},
	},
}

// TestGeneratorIsAPureFunctionOfTheSeed pins reproducibility: the same seed
// over the same state yields the same statements, and another seed does not.
// Not parallel: Dinkel's configuration is a package variable.
func TestGeneratorIsAPureFunctionOfTheSeed(t *testing.T) {
	draw := func(seq int64) []string {
		g := New(seq, 10000)
		out := make([]string, 0, 5)
		for range 5 {
			s, err := g.Next(testSnap)
			if err != nil {
				s = "<abort>"
			}
			out = append(out, s)
		}
		return out
	}
	a, b, c := draw(42), draw(42), draw(43)
	if strings.Join(a, "\n") != strings.Join(b, "\n") {
		t.Fatalf("same seed, different statements:\n%v\n%v", a, b)
	}
	if strings.Join(a, "\n") == strings.Join(c, "\n") {
		t.Fatal("seeds 42 and 43 produced identical statements")
	}
}

// TestSchemaTranslation pins the property-type inference and the literals.
func TestSchemaTranslation(t *testing.T) {
	t.Parallel()
	s := Schema(testSnap)
	want := map[string]schema.PropertyType{
		"i": schema.Integer, "f": schema.Float, "s": schema.String,
		"l": schema.Integer | schema.PropertyType(schema.ListMask),
	}
	for k, typ := range want {
		if got, ok := s.PropertyTypeByName[k]; !ok || got != typ {
			t.Errorf("property %s: type %v (present %t), want %v", k, got, ok, typ)
		}
	}
	if _, ok := s.PropertyTypeByName["mixed"]; ok {
		t.Error("a mixed-type list was admitted")
	}
	for _, props := range s.Properties {
		for _, p := range props {
			if p.Name == "f" && p.Value != "1e21" {
				t.Errorf("float literal %q: the openCypher exponent admits no '+'", p.Value)
			}
			if p.Name == "s" && p.Value != `"q\"\\"` {
				t.Errorf("string literal %q not escaped", p.Value)
			}
		}
	}
}
