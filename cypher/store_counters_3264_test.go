package cypher_test

// store_counters_3264_test.go — rmp #3264: the store-backed engine reports the
// write counters of a successful statement, autocommit (RunInTx, RunAny) and
// explicit transaction alike, exactly as the in-memory engine does.
//
// Layer: short.

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestStoreEngineWriteCounters_3264 runs one CREATE per entry point on an
// engine over store.Open and requires the counters the statement produced,
// read before and after Close.
func TestStoreEngineWriteCounters_3264(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o, err := store.Open(t.TempDir(), openedOptions())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := o.Close(); err != nil && !errors.Is(err, wal.ErrWriterClosed) {
			t.Errorf("store.Close: %v", err)
		}
	})
	eng := cypher.NewEngineWithOpened(o)
	const stmt = `CREATE (a:X {v: 1})-[:R]->(b:X {v: 2})`
	want := exec.QueryCounters{NodesCreated: 2, RelationshipsCreated: 1, PropertiesSet: 2, LabelsAdded: 2}

	check := func(name string, res *cypher.Result) {
		t.Helper()
		for res.Next() {
		}
		if err := res.Err(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if c := res.Counters(); c == nil || *c != want {
			t.Fatalf("%s: Counters() before Close = %+v, want %+v", name, c, want)
		}
		if err := res.Close(); err != nil {
			t.Fatalf("%s: Close: %v", name, err)
		}
		if c := res.Counters(); c == nil || *c != want {
			t.Fatalf("%s: Counters() after Close = %+v, want %+v", name, c, want)
		}
	}

	res, err := eng.RunInTx(ctx, stmt, nil)
	if err != nil {
		t.Fatalf("RunInTx: %v", err)
	}
	check("RunInTx", res)

	res, err = eng.RunAny(ctx, stmt, nil)
	if err != nil {
		t.Fatalf("RunAny: %v", err)
	}
	check("RunAny", res)

	tx, err := eng.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	res, err = tx.Exec(stmt, nil)
	if err != nil {
		_ = tx.Rollback() // the Exec error is the failure reported
		t.Fatalf("Exec: %v", err)
	}
	check("ExplicitTx.Exec", res)
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
}
