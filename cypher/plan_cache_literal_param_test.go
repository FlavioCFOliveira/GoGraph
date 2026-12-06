package cypher_test

import (
	"context"
	"testing"
)

// TestPlanCache_LiteralVsParam_SeparateCacheEntries verifies that a
// query embedding a literal and a query using a named USER parameter are
// distinct cache entries: literal extraction (rmp #2399) rewrites a literal
// to a reserved parameter name, never to the caller's.
//
// The parametric variant uses a String param to satisfy the sema
// KindString inference pass (n.prop = $name is always inferred as
// expecting a String value).
//
// NOT parallel: installs a global metrics backend.
func TestPlanCache_LiteralVsParam_SeparateCacheEntries(t *testing.T) {
	eng := newEmptyEngine(t)
	ctx := context.Background()

	const (
		qLiteral = `MATCH (n) WHERE n.x = 42 RETURN n`
		qParam   = `MATCH (n) WHERE n.name = $name RETURN n`
	)

	p := withCacheProbe(t, func() {
		// Compile the literal variant.
		res, err := eng.RunAny(ctx, qLiteral, nil)
		if err != nil {
			t.Fatalf("Run(literal): %v", err)
		}
		drainCacheResult(t, res)

		// Compile the parametric variant with a String param.
		res, err = eng.RunAny(ctx, qParam, map[string]any{"name": "foo"})
		if err != nil {
			t.Fatalf("Run(param): %v", err)
		}
		drainCacheResult(t, res)
	})

	// Both queries are cold on first access: two misses, zero hits.
	if got := p.misses.Load(); got != 2 {
		t.Errorf("cache misses = %d; want 2 (different text — separate cache keys)",
			got)
	}
	if got := p.hits.Load(); got != 0 {
		t.Errorf("cache hits = %d; want 0", got)
	}
}

// TestPlanCache_LiteralVariants_ShareOneEntry confirms that N queries
// differing only in a hoistable literal share ONE cache entry since literal
// extraction (rmp #2399): the first is a miss and every other a hit.
//
// NOT parallel: installs a global metrics backend.
func TestPlanCache_LiteralVariants_ShareOneEntry(t *testing.T) {
	const N = 4
	eng := newEmptyEngine(t)
	ctx := context.Background()

	queries := [N]string{
		`MATCH (n) WHERE n.x = 1 RETURN n`,
		`MATCH (n) WHERE n.x = 2 RETURN n`,
		`MATCH (n) WHERE n.x = 3 RETURN n`,
		`MATCH (n) WHERE n.x = 4 RETURN n`,
	}

	p := withCacheProbe(t, func() {
		for _, q := range queries {
			res, err := eng.RunAny(ctx, q, nil)
			if err != nil {
				t.Fatalf("Run %q: %v", q, err)
			}
			drainCacheResult(t, res)
		}
	})

	if got := p.misses.Load(); got != 1 {
		t.Errorf("cache misses = %d; want 1 (the literals share one entry)", got)
	}
	if got := p.hits.Load(); got != N-1 {
		t.Errorf("cache hits = %d; want %d", got, N-1)
	}
}
