package canon

import (
	"math"
	"testing"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j/dbtype"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// TestBothSidesRenderIdentically pins that a value carrying the same data
// renders to the same text from GoGraph and from the Neo4j driver, and that
// entity identity never enters the text.
func TestBothSidesRenderIdentically(t *testing.T) {
	t.Parallel()
	ggA := expr.NodeValue{ID: 7, Labels: []string{"B", "A"}, Properties: expr.MapValue{"k": expr.IntegerValue(1), "s": expr.StringValue("it's")}}
	ggB := expr.NodeValue{ID: 9, Labels: []string{"C"}}
	ggR := expr.RelationshipValue{ID: 3, Type: "T", StartID: 9, EndID: 7, Properties: expr.MapValue{"w": expr.FloatValue(2)}}
	n4A := dbtype.Node{ElementId: "a", Labels: []string{"A", "B"}, Props: map[string]any{"s": "it's", "k": int64(1)}}
	n4B := dbtype.Node{ElementId: "b", Labels: []string{"C"}, Props: map[string]any{}}
	n4R := dbtype.Relationship{ElementId: "r", Type: "T", StartElementId: "b", EndElementId: "a", Props: map[string]any{"w": 2.0}}
	cases := []struct {
		name string
		gg   expr.Value
		n4   any
		want string
	}{
		{"null", expr.Null, nil, "null"},
		{"bool", expr.BoolValue(true), true, "true"},
		{"int", expr.IntegerValue(-3), int64(-3), "-3"},
		{"float-integral", expr.FloatValue(2), 2.0, "2.0"},
		{"float-small", expr.FloatValue(1e-143), 1e-143, "1e-143"},
		{"float-nan", expr.FloatValue(math.NaN()), math.NaN(), "NaN"},
		{"string-escapes", expr.StringValue(`a'b\c`), `a'b\c`, `'a\'b\\c'`},
		{"list", expr.ListValue{expr.IntegerValue(1), expr.StringValue("x")}, []any{int64(1), "x"}, "[1, 'x']"},
		{"map", expr.MapValue{"b": expr.IntegerValue(2), "a": expr.BoolValue(false)}, map[string]any{"a": false, "b": int64(2)}, "{a: false, b: 2}"},
		{"node", ggA, n4A, `(:A:B {k: 1, s: 'it\'s'})`},
		{"rel", ggR, n4R, "[:T {w: 2.0}]"},
		{"path-backward", expr.PathValue{Nodes: []expr.NodeValue{ggA, ggB}, Relationships: []expr.RelationshipValue{ggR}},
			dbtype.Path{Nodes: []dbtype.Node{n4A, n4B}, Relationships: []dbtype.Relationship{n4R}},
			`<(:A:B {k: 1, s: 'it\'s'})<-[:T {w: 2.0}]-(:C)>`},
		{"path-forward", expr.PathValue{Nodes: []expr.NodeValue{ggB, ggA}, Relationships: []expr.RelationshipValue{ggR}},
			dbtype.Path{Nodes: []dbtype.Node{n4B, n4A}, Relationships: []dbtype.Relationship{n4R}},
			`<(:C)-[:T {w: 2.0}]->(:A:B {k: 1, s: 'it\'s'})>`},
	}
	for _, c := range cases {
		if got := GoGraph(c.gg); got != c.want {
			t.Errorf("%s: GoGraph rendered %q, want %q", c.name, got, c.want)
		}
		if got := Neo4j(c.n4); got != c.want {
			t.Errorf("%s: Neo4j rendered %q, want %q", c.name, got, c.want)
		}
	}
}

// TestFloatAbsorbsOnlyLastBitNoise pins the 15-significant-digit rule: two
// floats one ulp apart render the same, two that differ in the 14th digit do
// not.
func TestFloatAbsorbsOnlyLastBitNoise(t *testing.T) {
	t.Parallel()
	a := 0.1 + 0.2
	if Float(a) != Float(0.3) {
		t.Errorf("one-ulp noise not absorbed: %s vs %s", Float(a), Float(0.3))
	}
	if Float(1.0000000000001) == Float(1.0000000000002) {
		t.Error("a 14th-digit difference was absorbed")
	}
}
