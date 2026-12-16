package cypher

import (
	"context"
	"testing"
)

// mustRun runs q through RunInTx, drains it, and fails t on any error.
func mustRun(t *testing.T, eng *Engine, q string) {
	t.Helper()
	r, err := eng.RunInTx(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("RunInTx(%q): %v", q, err)
	}
	// Drain so any lazy work completes; write results are materialised already.
	for r.Next() {
	}
	if err := r.Err(); err != nil {
		t.Fatalf("RunInTx(%q) drain: %v", q, err)
	}
	_ = r.Close()
}
