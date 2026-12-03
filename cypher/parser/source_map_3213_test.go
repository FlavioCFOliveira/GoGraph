package parser

// source_map_3213_test.go — rmp #3213: an unaliased projection item carries its
// source text as written, through every rewrite the parser applies first.
//
// Layer: short.

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
)

func TestProjectionItemSourceText_3213(t *testing.T) {
	t.Parallel()
	cases := []struct {
		q    string
		want []string // Text of each RETURN item; "" for an aliased or variable item
	}{
		{"RETURN cOuNt( * )", []string{"cOuNt( * )"}},
		{"RETURN 'x', \"y\"", []string{"'x'", `"y"`}},
		{"WITH 2 AS a RETURN a-1, a - 1", []string{"a-1", "a - 1"}},
		{"RETURN -0x1A, 0o17", []string{"-0x1A", "0o17"}},
		{"RETURN 1.0e-3, .5, 0.5", []string{"1.0e-3", ".5", "0.5"}},
		{"RETURN NOT NOT true", []string{"NOT NOT true"}},
		{"MATCH (m) RETURN m:TYPE, m", []string{"m:TYPE", "m"}},
		{"MATCH (n) RETURN n.v AS v, size( [1, 2] )", []string{"", "size( [1, 2] )"}},
		{"RETURN 1 /* c */ + 2", []string{"1 /* c */ + 2"}},
		{"RETURN 'é' + 'ü'", []string{"'é' + 'ü'"}},
	}
	for _, tc := range cases {
		q, _, err := ParseStatement(tc.q)
		if err != nil {
			t.Fatalf("%s: %v", tc.q, err)
		}
		items := lastReturnItems(t, q)
		if len(items) != len(tc.want) {
			t.Fatalf("%s: %d items, want %d", tc.q, len(items), len(tc.want))
		}
		for i, it := range items {
			if it.Text != tc.want[i] {
				t.Errorf("%s: item %d Text = %q, want %q", tc.q, i, it.Text, tc.want[i])
			}
		}
	}
}

// lastReturnItems returns the RETURN items of a parsed single query.
func lastReturnItems(t *testing.T, q ast.Query) []*ast.ProjectionItem {
	t.Helper()
	sq, ok := q.(*ast.SingleQuery)
	if !ok || sq.Return == nil || sq.Return.Projection == nil {
		t.Fatalf("not a single query with RETURN: %T", q)
	}
	return sq.Return.Projection.Items
}

func TestSourceMapAlignment_3213(t *testing.T) {
	t.Parallel()
	orig := "RETURN a-1, 'x', -0x1A"
	norm := "RETURN a - 1, \"x\", (-26)"
	m := newSourceMap(orig, norm)
	for _, tc := range []struct{ norm, want string }{
		{"a - 1", "a-1"},
		{`"x"`, "'x'"},
		{"(-26)", "-0x1A"},
		{"RETURN", "RETURN"},
	} {
		start := strings.Index(norm, tc.norm)
		got := m.text(start, start+len([]rune(tc.norm))-1)
		if got != tc.want {
			t.Errorf("span %q maps to %q, want %q", tc.norm, got, tc.want)
		}
	}
	if got := m.text(-1, 2); got != "" {
		t.Errorf("an out-of-range span maps to %q, want \"\"", got)
	}
}
