package cypher_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// parallelTimeNodes sizes the rmp #3379 fixture: large enough that the parallel
// phase costs milliseconds, against the microseconds PROFILE reported for it
// before the fix.
const parallelTimeNodes = 20000

// profiledTime returns the time= cell of the first plan line naming operator.
func profiledTime(t *testing.T, plan, operator string) time.Duration {
	t.Helper()
	for _, line := range strings.Split(plan, "\n") {
		trimmed := strings.TrimLeft(line, "│└├─ ")
		if !strings.HasPrefix(trimmed, operator) {
			continue
		}
		f, ok := profiledFields(trimmed)
		if !ok {
			t.Fatalf("unparseable plan line %q", line)
		}
		d, err := time.ParseDuration(f["time"])
		if err != nil {
			t.Fatalf("time cell of %q: %v", line, err)
		}
		return d
	}
	t.Fatalf("no %s in the plan, so this arm covers nothing:\n%s", operator, plan)
	return 0
}

// TestProfile_ParallelTierReportsItsPhaseTime is the regression gate for
// rmp #3379 (portalbase-results.md P9). A morsel-parallel leaf walks its source
// and starts its workers in Init, and joins them in rowCountHint before the first
// Next; PROFILE timed neither, and reported
//
//	ParallelScanProject [parallel tier; ...] (rows=200, dbhits=20000, time=4µs)
//
// for a query a plain Run executed in 1.86 ms. Each arm asserts:
//
//   - the leaf's rows are the exact result cardinality;
//   - the leaf's time is at least a tenth of the fastest of three plain Runs of
//     the same query. The leaf phase is the bulk of that Run, so the fixed figure
//     is near 1x; the defect is three orders of magnitude below, so the factor of
//     ten absorbs scheduling noise without admitting the defect;
//   - every ancestor's time is at least the leaf's, the inclusive-time contract
//     that timing the leaf alone would break.
//
// The aggregate arm fails on the pre-fix wrapper. The scan arm does not always:
// when the leaf takes its inline path the work runs in Next, which was already
// timed. The deterministic gate on the wrapper itself is
// cypher/exec's TestProfile_TimesInitAndRowCountHint.
func TestProfile_ParallelTierReportsItsPhaseTime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := lpg.New[string, float64](adjlist.Config{})
	eng := cypher.NewEngineWithOptions(g, cypher.EngineOptions{ParallelScanThreshold: 10})
	t.Cleanup(func() { _ = eng.Close() })
	const batch = 1000
	for i := 0; i < parallelTimeNodes; i += batch {
		q := fmt.Sprintf("UNWIND range(%d, %d) AS i CREATE (:B {v: i %% 100, k: i})", i, i+batch-1)
		if _, err := eng.RunInTx(ctx, q, nil); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	for _, tc := range []struct {
		name      string
		query     string
		leaf      string
		wantRows  int64
		ancestors []string
	}{
		{
			name:     "ParallelScanProject",
			query:    "MATCH (n:B) WHERE n.v = 0 RETURN n.k + 1",
			leaf:     "ParallelScanProject",
			wantRows: parallelTimeNodes / 100,
		},
		{
			name:      "ParallelAggregateScan",
			query:     "MATCH (n) RETURN n.v AS g, count(*) AS c ORDER BY g",
			leaf:      "ParallelAggregateScan",
			wantRows:  100,
			ancestors: []string{"Sort", "Project"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fastest := time.Duration(1<<63 - 1)
			for range 3 {
				start := time.Now()
				if _, err := eng.Run(ctx, tc.query, nil); err != nil {
					t.Fatalf("Run: %v", err)
				}
				fastest = min(fastest, time.Since(start))
			}
			plan, err := eng.Profile(ctx, tc.query, nil)
			if err != nil {
				t.Fatalf("Profile: %v", err)
			}
			rows, _, _, ok := profiledCells(plan, tc.leaf)
			if !ok || rows != tc.wantRows {
				t.Fatalf("%s rows=%d (found=%v), want %d:\n%s", tc.leaf, rows, ok, tc.wantRows, plan)
			}
			t.Logf("fastest plain Run %v; PROFILE:\n%s", fastest, plan)
			leaf := profiledTime(t, plan, tc.leaf)
			if leaf < fastest/10 {
				t.Errorf("%s time=%v, below a tenth of the fastest plain Run (%v): the "+
					"parallel phase is not attributed to the leaf (rmp #3379):\n%s",
					tc.leaf, leaf, fastest, plan)
			}
			for _, a := range tc.ancestors {
				if at := profiledTime(t, plan, a); at < leaf {
					t.Errorf("%s time=%v is below its descendant %s time=%v; times must be "+
						"inclusive:\n%s", a, at, tc.leaf, leaf, plan)
				}
			}
		})
	}
}
