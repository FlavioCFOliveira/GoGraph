package exec

// map_key_backtick_3179_test.go — rmp #3179.
//
// The map keys these sites read are already decoded by the parser once
// (unescapeSymbolicName). Each site used to run strings.Trim(key, "`") over the
// decoded key, which removed backticks that belong to the name: the key `a
// (written ```a` in Cypher) was stored as a. These tests feed each of the three
// map resolvers (which replaced the text parsers in rmp #3180) a decoded key
// carrying backticks at its edges and in its middle, and assert it comes back
// unchanged.

import (
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// backtickKeyMap is the Cypher map literal whose decoded keys are listed in
// backtickKeys. Since rmp #3180 the write operators read these keys from the
// parsed map, never from its printed text.
const backtickKeyMap = "{```a`: 1, `b```: 2, `c``d`: 3, ```e```: 4}"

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

	t.Run("propMapDeferred", func(t *testing.T) {
		t.Parallel()
		props, err := propMapDeferred(propMapAST(t, backtickKeyMap))
		if err != nil {
			t.Fatalf("propMapDeferred: %v", err)
		}
		if got := propKeys3179(props); !slices.Equal(got, backtickKeys) {
			t.Errorf("keys = %q, want %q", got, backtickKeys)
		}
	})
	t.Run("propMapWithParams", func(t *testing.T) {
		t.Parallel()
		for _, merge := range []bool{false, true} {
			props, err := propMapWithParams(propMapAST(t, backtickKeyMap), params, merge)
			if err != nil {
				t.Fatalf("propMapWithParams(merge=%v): %v", merge, err)
			}
			if got := propKeys3179(props); !slices.Equal(got, backtickKeys) {
				t.Errorf("merge=%v: keys = %q, want %q", merge, got, backtickKeys)
			}
		}
	})
	t.Run("propMapWithNulls", func(t *testing.T) {
		t.Parallel()
		props, nulls, err := propMapWithNulls(mapLiteralAST(t, "{```a`: 1, `b```: null, `c``d`: 3, ```e```: null}"), params)
		if err != nil {
			t.Fatalf("propMapWithNulls: %v", err)
		}
		if got, want := propKeys3179(props), []string{"`a", "c`d"}; !slices.Equal(got, want) {
			t.Errorf("keys = %q, want %q", got, want)
		}
		if want := []string{"b`", "`e`"}; !slices.Equal(nulls, want) {
			t.Errorf("null keys = %q, want %q", nulls, want)
		}
	})
}
