package exec

// map_key_backtick_3179_test.go — rmp #3179.
//
// The opaque map strings these parsers read are MapLiteral.String(), whose keys
// the parser has already decoded once (unescapeSymbolicName). Each parser then
// ran strings.Trim(key, "`") over the decoded key, which removed backticks that
// belong to the name: the key `a (written ```a` in Cypher) was stored as a.
// These tests feed each of the three sites a decoded key carrying backticks at
// its edges and in its middle, and assert it comes back unchanged.

import (
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// backtickKeyMap is the MapLiteral.String() of the Cypher map literal
//
//	{```a`: 1, `b```: 2, `c``d`: 3, ```e```: 4}
//
// whose decoded keys are listed in backtickKeys.
const backtickKeyMap = "{`a: 1, b`: 2, c`d: 3, `e`: 4}"

var backtickKeys = []string{"`a", "b`", "c`d", "`e`"}

func propKeys3179(props []propLiteral) []string {
	out := make([]string, len(props))
	for i, p := range props {
		out[i] = p.key
	}
	return out
}

func TestMapKeyBackticksSurviveEveryParseSite(t *testing.T) {
	t.Parallel()
	params := map[string]expr.Value{"unused": expr.IntegerValue(0)}

	t.Run("parsePropLiteralDeferred", func(t *testing.T) {
		t.Parallel()
		props, err := parsePropLiteral(backtickKeyMap)
		if err != nil {
			t.Fatalf("parsePropLiteral: %v", err)
		}
		if got := propKeys3179(props); !slices.Equal(got, backtickKeys) {
			t.Errorf("keys = %q, want %q", got, backtickKeys)
		}
	})
	t.Run("parsePropLiteralWithParamsCtx", func(t *testing.T) {
		t.Parallel()
		for _, merge := range []bool{false, true} {
			props, err := parsePropLiteralWithParamsCtx(backtickKeyMap, params, merge)
			if err != nil {
				t.Fatalf("parsePropLiteralWithParamsCtx(merge=%v): %v", merge, err)
			}
			if got := propKeys3179(props); !slices.Equal(got, backtickKeys) {
				t.Errorf("merge=%v: keys = %q, want %q", merge, got, backtickKeys)
			}
		}
	})
	t.Run("parseMapWithNulls", func(t *testing.T) {
		t.Parallel()
		props, nulls, err := parseMapWithNulls("{`a: 1, b`: null, c`d: 3, `e`: null}", params)
		if err != nil {
			t.Fatalf("parseMapWithNulls: %v", err)
		}
		if got, want := propKeys3179(props), []string{"`a", "c`d"}; !slices.Equal(got, want) {
			t.Errorf("keys = %q, want %q", got, want)
		}
		if want := []string{"b`", "`e`"}; !slices.Equal(nulls, want) {
			t.Errorf("null keys = %q, want %q", nulls, want)
		}
	})
}
