package main

import (
	"context"
	"testing"
)

// writeOne runs a write Cypher statement against ds, draining and closing
// the result.
func writeOne(t *testing.T, ds *dataStore, cypher string) {
	t.Helper()
	res, err := ds.engine.RunAny(context.Background(), cypher, nil)
	if err != nil {
		t.Fatalf("write %q: %v", cypher, err)
	}
	for res.Next() {
	}
	if err := res.Err(); err != nil {
		_ = res.Close()
		t.Fatalf("write %q iterate: %v", cypher, err)
	}
	if err := res.Close(); err != nil {
		t.Fatalf("write %q close: %v", cypher, err)
	}
}

// TestLifecycleCheckpointSurvives proves committed state survives a
// close/reopen when a checkpoint is forced before closing.
func TestLifecycleCheckpointSurvives(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	ds1, err := openStore(ctx, dir)
	if err != nil {
		t.Fatalf("open #1: %v", err)
	}
	if _, err := seedFixture(ds1.txnStore); err != nil {
		t.Fatalf("seed: %v", err)
	}
	writeOne(t, ds1, "CREATE (d:Developer:People {key:'dev:zoe', name:'Zoe'})")
	if _, err := ds1.checkpointNow(ctx); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	if err := ds1.Close(); err != nil {
		t.Fatalf("close #1: %v", err)
	}

	ds2, err := openStore(ctx, dir)
	if err != nil {
		t.Fatalf("open #2: %v", err)
	}
	t.Cleanup(func() { _ = ds2.Close() })
	if !hasSeed(ds2.graph) {
		t.Error("seed did not survive checkpoint reopen")
	}
	if n, _ := queryRows(t, ds2, "MATCH (n:Developer) RETURN n", nil); n != 7 {
		t.Errorf("Developer count after checkpoint reopen = %d, want 7", n)
	}
}

// TestLifecycleWALReplaySurvives proves committed state survives a
// close/reopen with NO explicit checkpoint: only the close's final
// checkpoint and the WAL carry the seed and the write. (Recovery that redoes
// the WAL after a kill -9, with no final checkpoint, is proven by the
// cross-process test.)
func TestLifecycleWALReplaySurvives(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	ds1, err := openStore(ctx, dir)
	if err != nil {
		t.Fatalf("open #1: %v", err)
	}
	if _, err := seedFixture(ds1.txnStore); err != nil {
		t.Fatalf("seed: %v", err)
	}
	writeOne(t, ds1, "CREATE (d:Developer:People {key:'dev:zoe', name:'Zoe'})")
	// No checkpointNow: the close's final checkpoint and the WAL carry the
	// seed and the write.
	if err := ds1.Close(); err != nil {
		t.Fatalf("close #1: %v", err)
	}

	ds2, err := openStore(ctx, dir)
	if err != nil {
		t.Fatalf("open #2: %v", err)
	}
	t.Cleanup(func() { _ = ds2.Close() })
	if !hasSeed(ds2.graph) {
		t.Error("seed did not survive WAL-replay reopen")
	}
	if n, _ := queryRows(t, ds2, "MATCH (n:Developer) RETURN n", nil); n != 7 {
		t.Errorf("Developer count after WAL-replay reopen = %d, want 7", n)
	}
}
