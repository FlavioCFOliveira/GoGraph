package exec

// prop_map_3180_test.go — rmp #3180.
//
// The map resolvers read each key from the parsed map, never from its printed
// text. These tests feed every resolver keys containing ':' and ',' and keys
// with leading or trailing spaces — each of which the old text split dropped,
// split or trimmed — and assert they come back unchanged with their values.

import (
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

const punctMap3180 = "{`x:y`: 1, `a,b`: 2, ` lead`: 3, `trail `: 4, `p, q: r`: 5}"

var punctKeys3180 = []string{"x:y", "a,b", " lead", "trail ", "p, q: r"}

func checkPunctProps3180(t *testing.T, props []propLiteral) {
	t.Helper()
	if got := propKeys3179(props); !slices.Equal(got, punctKeys3180) {
		t.Fatalf("keys = %q, want %q", got, punctKeys3180)
	}
	for i, p := range props {
		if want := lpg.Int64Value(int64(i + 1)); !propValueDeepEqual(p.value, want) {
			t.Errorf("value of %q = %v, want %v", p.key, p.value, want)
		}
	}
}

func TestPropMapResolversKeepPunctuatedKeys(t *testing.T) {
	t.Parallel()
	params := map[string]expr.Value{"unused": expr.IntegerValue(0)}

	t.Run("propMapDeferred", func(t *testing.T) {
		t.Parallel()
		props, err := propMapDeferred(propMapAST(t, punctMap3180))
		if err != nil {
			t.Fatal(err)
		}
		checkPunctProps3180(t, props)
	})
	t.Run("propMapWithParams", func(t *testing.T) {
		t.Parallel()
		for _, merge := range []bool{false, true} {
			props, err := propMapWithParams(propMapAST(t, punctMap3180), params, merge)
			if err != nil {
				t.Fatalf("merge=%v: %v", merge, err)
			}
			checkPunctProps3180(t, props)
		}
	})
	t.Run("propMapWithParams resolves a $param value", func(t *testing.T) {
		t.Parallel()
		ps := map[string]expr.Value{"v": expr.IntegerValue(1)}
		props, err := propMapWithParams(propMapAST(t, "{`x:y`: $v}"), ps, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(props) != 1 || props[0].key != "x:y" || !propValueDeepEqual(props[0].value, lpg.Int64Value(1)) {
			t.Errorf("props = %+v, want [{x:y 1}]", props)
		}
	})
	t.Run("propMapWithNulls", func(t *testing.T) {
		t.Parallel()
		props, nulls, err := propMapWithNulls(mapLiteralAST(t, "{`x:y`: 1, `a,b`: null, ` lead`: 3, `trail `: null}"), params)
		if err != nil {
			t.Fatal(err)
		}
		if got := propKeys3179(props); !slices.Equal(got, []string{"x:y", " lead"}) {
			t.Errorf("keys = %q, want [x:y \" lead\"]", got)
		}
		if !slices.Equal(nulls, []string{"a,b", "trail "}) {
			t.Errorf("null keys = %q, want [a,b \"trail \"]", nulls)
		}
	})
}

func TestPropMapEdgeCases(t *testing.T) {
	t.Parallel()
	var nilMap *ast.MapLiteral
	for _, props := range []ast.Expression{nil, nilMap, &ast.MapLiteral{}} {
		if got, err := propMapDeferred(props); err != nil || got != nil {
			t.Errorf("propMapDeferred(%#v) = %v, %v; want nil, nil", props, got, err)
		}
		if got, err := propMapWithParams(props, map[string]expr.Value{"x": expr.IntegerValue(1)}, true); err != nil || got != nil {
			t.Errorf("propMapWithParams(%#v) = %v, %v; want nil, nil", props, got, err)
		}
	}
	// A whole-map parameter is deferred without params and expanded with them.
	param := propMapAST(t, "$m")
	if got, err := propMapDeferred(param); err != nil || got != nil {
		t.Errorf("propMapDeferred($m) = %v, %v; want nil, nil", got, err)
	}
	got, err := propMapWithParams(param, map[string]expr.Value{"m": expr.MapValue{"x:y": expr.IntegerValue(1)}}, false)
	if err != nil || len(got) != 1 || got[0].key != "x:y" {
		t.Errorf("propMapWithParams($m) = %+v, %v; want [{x:y 1}]", got, err)
	}
	// Any other expression is not a property map.
	if _, err := propMapDeferred(propMapAST(t, "[1]")); err == nil || !strings.Contains(err.Error(), "expected map literal") {
		t.Errorf("propMapDeferred([1]) err = %v, want expected map literal", err)
	}
}

func TestPropMapHasNullLiteral(t *testing.T) {
	t.Parallel()
	cases := []struct {
		text string
		want bool
	}{
		{"", false},
		{"$m", false},
		{"{}", false},
		{"{a: 1}", false},
		{"{a: null}", true},
		{"{a: NULL}", true},
		{"{a: 1, b: null}", true},
		{"{`a: null, b`: 1}", false}, // the old text split read this key as a null entry
		{"{`k`: 'null'}", false},
		{"{a: [null]}", false}, // a list element; refused later as ErrNullListElement
	}
	for _, tc := range cases {
		if got := PropMapHasNullLiteral(propMapAST(t, tc.text)); got != tc.want {
			t.Errorf("PropMapHasNullLiteral(%s) = %v, want %v", tc.text, got, tc.want)
		}
	}
	var nilMap *ast.MapLiteral
	if PropMapHasNullLiteral(nilMap) {
		t.Error("PropMapHasNullLiteral(typed nil) = true, want false")
	}
}
