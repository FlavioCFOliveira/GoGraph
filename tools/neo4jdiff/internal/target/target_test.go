package target

import (
	"context"
	"slices"
	"testing"
	"time"
)

// TestGoGraphRun pins the adapter: canonical rows come back sorted, writes
// persist across statements within a sequence, Reset empties the graph, and an
// invalid statement is an error rather than an empty result.
func TestGoGraphRun(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g, err := NewGoGraph()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = g.Close() }()
	o := g.Run(ctx, "UNWIND [3, 1, 2] AS x RETURN x, x * 1.5 AS y", time.Minute)
	if o.Err != nil || !slices.Equal(o.Columns, []string{"x", "y"}) ||
		!slices.Equal(o.Rows, []string{"1 | 1.5", "2 | 3.0", "3 | 4.5"}) {
		t.Fatalf("got %+v", o)
	}
	if o := g.Run(ctx, "CREATE (:A {k: 'v'})", time.Minute); o.Err != nil {
		t.Fatalf("create: %v", o.Err)
	}
	if o := g.Run(ctx, "MATCH (n) RETURN n", time.Minute); !slices.Equal(o.Rows, []string{"(:A {k: 'v'})"}) {
		t.Fatalf("write not visible to the next statement: %+v", o)
	}
	if err := g.Reset(ctx); err != nil {
		t.Fatal(err)
	}
	if o := g.Run(ctx, "MATCH (n) RETURN count(n) AS c", time.Minute); !slices.Equal(o.Rows, []string{"0"}) {
		t.Fatalf("Reset left state behind: %+v", o)
	}
	if o := g.Run(ctx, "RETURN RETURN", time.Minute); o.Err == nil {
		t.Fatal("a syntax error came back as success")
	}
}
