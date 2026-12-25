package cypher_test

// string_memory_4021_test.go — EngineOptions.MaxStatementMemory bounds the strings an
// expression holds, not the sum of those it builds (rmp #4021).
//
// Layer: short.

import (
	"errors"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestStatementMemoryBoundsHeldStrings(t *testing.T) {
	testfw.Begin(t).Parallel()
	const limit = 4 << 20
	chunk := strings.Repeat("a", 1<<10)
	for _, tc := range []struct {
		name, query string
		refused     bool // under the limit; every statement passes without it
	}{
		{"one string above the limit", "RETURN size(reduce(s = $chunk, i IN range(1, 13) | s + s)) AS x", true},
		{"two halves above the limit", "RETURN size(reduce(s = $chunk, i IN range(1, 12) | s + s)) AS x", true},
		{"strings kept in a list", "RETURN size([i IN range(1, 5000) | $chunk + toString(i)]) AS x", true},
		{"half a gigabyte built, two megabytes held", "RETURN size(reduce(s = '', i IN range(1, 1000) | s + $chunk)) AS x", false},
		{"strings dropped", "RETURN size([i IN range(1, 5000) WHERE size($chunk + toString(i)) > 0]) AS x", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			params, err := cypher.BindParams(map[string]any{"chunk": chunk})
			if err != nil {
				t.Fatal(err)
			}
			for _, bound := range []int64{0, limit} {
				e := cypher.NewEngineWithOptions(lpgtest.StringFloat64(t), cypher.EngineOptions{MaxStatementMemory: bound})
				err := finishShape(e.Run(t.Context(), tc.query, params))
				switch refused := tc.refused && bound > 0; {
				case refused && !errors.Is(err, cypher.ErrStatementMemoryExceeded):
					t.Errorf("limit %d: %v, want ErrStatementMemoryExceeded", bound, err)
				case !refused && err != nil:
					t.Errorf("limit %d: %v", bound, err)
				}
			}
		})
	}
}
