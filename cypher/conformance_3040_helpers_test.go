package cypher_test

// conformance_3040_helpers_test.go — shared helpers for the regression tests of
// the openCypher conformance defects found by the #3040 differential run
// against Neo4j 5.26 (rmp #3204–#3214, docs/neo4jdiff/run-3040-2026-12-02.md).

import (
	"context"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// newEngine3040 returns an engine over a fresh, empty in-memory graph.
func newEngine3040() *cypher.Engine {
	return cypher.NewEngine(lpg.New[string, float64](adjlist.Config{}))
}

// run3040 executes q through the write-capable entry point, drains it, and
// returns the result header and a copy of every row. err is the first error the
// statement raised, at planning or during iteration.
func run3040(t *testing.T, eng *cypher.Engine, q string) (cols []string, rows []map[string]expr.Value, err error) {
	t.Helper()
	res, err := eng.RunInTxAny(context.Background(), q, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if cerr := res.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}()
	cols = append(cols, res.Columns()...)
	for res.Next() {
		rec := res.Record()
		row := make(map[string]expr.Value, len(rec))
		for k, v := range rec {
			ev, ok := v.(expr.Value)
			if !ok {
				t.Fatalf("%s: column %q holds %T, not an expr.Value", q, k, v)
			}
			row[k] = ev
		}
		rows = append(rows, row)
	}
	return cols, rows, res.Err()
}

// mustRun3040 is run3040 that fails the test on any error.
func mustRun3040(t *testing.T, eng *cypher.Engine, q string) ([]string, []map[string]expr.Value) {
	t.Helper()
	cols, rows, err := run3040(t, eng, q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return cols, rows
}

// singleValue3040 runs q, which must return exactly one row, and returns the
// value of column col.
func singleValue3040(t *testing.T, eng *cypher.Engine, q, col string) expr.Value {
	t.Helper()
	_, rows := mustRun3040(t, eng, q)
	if len(rows) != 1 {
		t.Fatalf("%s: got %d rows, want 1", q, len(rows))
	}
	v, ok := rows[0][col]
	if !ok {
		t.Fatalf("%s: no column %q in %v", q, col, rows[0])
	}
	return v
}

// equalCols3040 reports whether got and want are the same header, in order.
func equalCols3040(got, want []string) bool {
	return slices.Equal(got, want)
}
