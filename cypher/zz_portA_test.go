package cypher

// zz_portA_test.go — helpers shared by the test files ported to the paged
// engine in lane A of rmp #3532. Every identifier carries the portA prefix.

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// portARun runs q as an autocommit statement, drains it, and returns the first
// error the run, the drain, or the close produced.
func portARun(eng *Engine, q string) error {
	r, err := eng.RunInTxAny(context.Background(), q, nil)
	if err != nil {
		return err
	}
	for r.Next() {
	}
	rerr := r.Err()
	if cerr := r.Close(); cerr != nil && rerr == nil {
		rerr = cerr
	}
	return rerr
}

// portAMust is [portARun] failing t on error.
func portAMust(t *testing.T, eng *Engine, q string) {
	t.Helper()
	if err := portARun(eng, q); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// portARows returns the rows of read query q as sorted "v1|v2|…|" strings.
func portARows(t *testing.T, eng *Engine, q string) []string {
	t.Helper()
	r, err := eng.Run(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer func() { _ = r.Close() }()
	var out []string
	n := len(r.Columns())
	for r.Next() {
		var b strings.Builder
		for i := 0; i < n; i++ {
			fmt.Fprintf(&b, "%v|", r.ValueAt(i))
		}
		out = append(out, b.String())
	}
	if err := r.Err(); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	sort.Strings(out)
	return out
}

// portAPlanUsesRelIndex reports whether eng's physical plan for q uses a
// relationship index access path (EXPLAIN names operators by concrete type).
func portAPlanUsesRelIndex(t *testing.T, eng *Engine, q string) bool {
	t.Helper()
	plan, err := eng.Explain(q, nil)
	if err != nil {
		t.Fatalf("Explain(%q): %v", q, err)
	}
	return strings.Contains(plan, "DirectedRelationship")
}

// portAView returns a view of g at a snapshot registered now and released in
// t.Cleanup. The paged engine serves reads only through a view bound to a
// registered snapshot: a nil-snapshot view carries no paged read view.
func portAView(t *testing.T, g *lpg.Graph[string, float64]) *lpg.ReadView[string, float64] {
	t.Helper()
	snap := g.BeginRead()
	t.Cleanup(func() { g.EndRead(snap) })
	return g.ReadAt(snap)
}
