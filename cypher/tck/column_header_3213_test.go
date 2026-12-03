package tck_test

import (
	"context"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// TestCollectActualRows_HeaderMustMatchExactly is the runner self-test for
// rmp #3213: a result whose header differs from the expected TCK header by an
// extra, a missing, a renamed or a reordered column fails the comparison, as
// the openCypher TCK reference harness requires (it compares headers as
// ordered lists). An unaliased column carries its source spelling exactly.
func TestCollectActualRows_HeaderMustMatchExactly(t *testing.T) {
	eng := cypher.NewEngineWithOptions(lpg.New[string, float64](adjlist.Config{}), tckEngineOptions())
	cases := []struct {
		name     string
		query    string
		expected []string
		wantErr  bool
	}{
		{"exact", "RETURN 1 AS a, 2 AS b", []string{"a", "b"}, false},
		{"extra column", "RETURN 1 AS a, 2 AS b", []string{"a"}, true},
		{"missing column", "RETURN 1 AS a", []string{"a", "b"}, true},
		{"renamed column", "RETURN 1 AS a, 2 AS c", []string{"a", "b"}, true},
		{"reordered columns", "RETURN 2 AS b, 1 AS a", []string{"a", "b"}, true},
		{"empty result keeps header check", "UNWIND [] AS x RETURN x AS y", []string{"x"}, true},
		{"source spelling", "RETURN cOuNt( * )", []string{"cOuNt( * )"}, false},
		{"re-spelt column", "RETURN cOuNt( * )", []string{"count(*)"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := eng.Run(context.Background(), tc.query, nil)
			if err != nil {
				t.Fatalf("Run(%q): %v", tc.query, err)
			}
			defer func() { _ = res.Close() }() // best-effort close of a read result in a test
			_, err = collectActualRows(res, tc.expected)
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "column mismatch") {
					t.Fatalf("collectActualRows(%q, %q) = %v, want a column mismatch", tc.query, tc.expected, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("collectActualRows(%q, %q): %v", tc.query, tc.expected, err)
			}
		})
	}
}
