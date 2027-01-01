package cypher_test

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestPlanCache_WritingLiterals_MissOnce_4248 checks that statements that differ only in
// an admitted value cause one miss of the plan cache, and hits after it.
//
// NOT parallel: installs a global metrics backend.
func TestPlanCache_WritingLiterals_MissOnce_4248(t *testing.T) {
	env := testfw.Begin(t)
	for _, form := range []string{
		"CREATE (:T {k: %})",
		"CREATE (:T {k: 'x', v: %})-[:R {w: %}]->(:Order {limit: %})",
		"MERGE (n:N {k: %}) SET n.v = %",
		"MERGE (n:N {k: %}) ON CREATE SET n.v = % ON MATCH SET n.w = %",
		"MATCH (n:N) SET n.v = %, n.w = 'y'",
		"MATCH (n:N) WHERE n.k = % RETURN n.k AS k",
		"MATCH (n:N) WHERE % < n.k OR n.k IN [%, 7] RETURN n.k AS k",
	} {
		for _, values := range [][]string{{"5", "-6", "- 7"}, {"1.5", "-2.5", "0.0"}, {"'a'", `"b"`, "''"}} {
			eng := newEmptyEngine(t)
			env.Rand().Shuffle(len(values), func(i, j int) { values[i], values[j] = values[j], values[i] })
			p := withCacheProbe(t, func() {
				for _, v := range values {
					q := strings.ReplaceAll(form, "%", v)
					res, err := eng.RunAny(t.Context(), q, nil)
					if err != nil {
						t.Fatalf("%s: %v", q, err)
					}
					drainResult(t, res)
				}
			})
			if m, h := p.misses.Load(), p.hits.Load(); m != 1 || h != uint64(len(values)-1) {
				t.Errorf("%s with %q: %d misses and %d hits, want 1 and %d", form, values, m, h, len(values)-1)
			}
		}
	}
}
