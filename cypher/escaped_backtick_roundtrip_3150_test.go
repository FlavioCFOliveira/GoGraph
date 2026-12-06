package cypher_test

// escaped_backtick_roundtrip_3150_test.go — rmp #3150, engine round trip.
//
// A doubled backtick inside a backtick-quoted name is one escaped backtick
// (openCypher 1.0.0-M23 grammar/basic-grammar.xml, EscapedSymbolicName). This
// test writes names carrying the escape in every identifier position, reads them
// back through the engine, and matches them again by the same escaped spelling,
// so the decoded name is the one stored and the one looked up.

import (
	"context"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// runEscaped runs q in a transaction and returns its rows, each as the values
// of its columns, together with the column names.
func runEscaped(t *testing.T, eng *cypher.Engine, q string) ([]string, [][]expr.Value) {
	t.Helper()
	res, err := eng.RunInTx(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("RunInTx(%q): %v", q, err)
	}
	defer func() {
		if err := res.Close(); err != nil {
			t.Fatalf("Close(%q): %v", q, err)
		}
	}()
	cols := res.Columns()
	var rows [][]expr.Value
	for res.Next() {
		row := make([]expr.Value, len(cols))
		for i := range cols {
			row[i] = res.ValueAt(i)
		}
		rows = append(rows, row)
	}
	if err := res.Err(); err != nil {
		t.Fatalf("Err(%q): %v", q, err)
	}
	return cols, rows
}

// stringsOf converts a list of strings to a sorted []string.
func stringsOf(t *testing.T, v expr.Value) []string {
	t.Helper()
	l, ok := v.(expr.ListValue)
	if !ok {
		t.Fatalf("got %T (%v), want a list", v, v)
	}
	out := make([]string, 0, len(l))
	for _, e := range l {
		s, ok := e.(expr.StringValue)
		if !ok {
			t.Fatalf("list element %T (%v), want a string", e, e)
		}
		out = append(out, string(s))
	}
	slices.Sort(out)
	return out
}

func TestEscapedBacktickEngineRoundTrip(t *testing.T) {
	eng := cypher.NewEngine(lpg.New[string, float64](adjlist.Config{}))

	runEscaped(t, eng, "CREATE (:`L``1` {`k``1`: 1})-[:`T``1` {`p``1`: 2}]->(:M)")

	// Labels, property keys and relationship types are stored decoded.
	_, rows := runEscaped(t, eng,
		"MATCH (n:`L``1`)-[r:`T``1`]->() RETURN labels(n), keys(n), type(r), keys(r), n.`k``1`, r.`p``1`")
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	r := rows[0]
	if got := stringsOf(t, r[0]); !slices.Equal(got, []string{"L`1"}) {
		t.Errorf("labels(n) = %q, want [L`1]", got)
	}
	if got := stringsOf(t, r[1]); !slices.Equal(got, []string{"k`1"}) {
		t.Errorf("keys(n) = %q, want [k`1]", got)
	}
	if got, ok := r[2].(expr.StringValue); !ok || string(got) != "T`1" {
		t.Errorf("type(r) = %v, want T`1", r[2])
	}
	if got := stringsOf(t, r[3]); !slices.Equal(got, []string{"p`1"}) {
		t.Errorf("keys(r) = %q, want [p`1]", got)
	}
	if got, ok := r[4].(expr.IntegerValue); !ok || got != 1 {
		t.Errorf("n.`k``1` = %v, want 1", r[4])
	}
	if got, ok := r[5].(expr.IntegerValue); !ok || got != 2 {
		t.Errorf("r.`p``1` = %v, want 2", r[5])
	}

	// Pattern property maps match by the decoded key.
	if _, rows := runEscaped(t, eng, "MATCH (n {`k``1`: 1})-[{`p``1`: 2}]->() RETURN n"); len(rows) != 1 {
		t.Errorf("property-map match: rows = %d, want 1", len(rows))
	}

	// Variables, aliases and map literal keys.
	cols, rows := runEscaped(t, eng,
		"MATCH (`x``y`:`L``1`) WITH `x``y` AS `a``s` RETURN `a``s`.`k``1` AS `c``d`, keys({`m``k`: 1}) AS mk")
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	if cols[0] != "c`d" {
		t.Errorf("column = %q, want c`d", cols[0])
	}
	if got, ok := rows[0][0].(expr.IntegerValue); !ok || got != 1 {
		t.Errorf("projected value = %v, want 1", rows[0][0])
	}
	if got := stringsOf(t, rows[0][1]); !slices.Equal(got, []string{"m`k"}) {
		t.Errorf("map literal keys = %q, want [m`k]", got)
	}

	// SET and REMOVE address the decoded label and key.
	runEscaped(t, eng, "MATCH (n:`L``1`) SET n:`S``1` REMOVE n.`k``1`")
	_, rows = runEscaped(t, eng, "MATCH (n:`S``1`) RETURN labels(n), keys(n)")
	if len(rows) != 1 {
		t.Fatalf("after SET: rows = %d, want 1", len(rows))
	}
	if got := stringsOf(t, rows[0][0]); !slices.Equal(got, []string{"L`1", "S`1"}) {
		t.Errorf("labels after SET = %q, want [L`1 S`1]", got)
	}
	if got := stringsOf(t, rows[0][1]); len(got) != 0 {
		t.Errorf("keys after REMOVE = %q, want none", got)
	}
}
