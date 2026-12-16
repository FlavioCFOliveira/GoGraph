package cypher

// min_label_scan_count_3370_test.go — the min-label re-anchor counter is never
// written by a production engine (rmp #3370).
//
// Layer: short.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// TestMinLabelScanCount_NotWrittenWithoutTestFlag pins rmp #3370: an engine
// that leaves countMemoHitsForTest false — every production engine — builds
// the re-anchored plan without writing the process-global
// minLabelScanBuildCount, on the read path and on the write path. The control
// arm runs the same statements with the flag set and requires one count per
// build, so the zero is not vacuous.
//
// Not parallel on purpose: the counter is process-global, and a top-level test
// that does not call t.Parallel runs while no parallel test of the package
// does, so nothing else can move it between the snapshots.
func TestMinLabelScanCount_NotWrittenWithoutTestFlag(t *testing.T) {
	const (
		read       = `MATCH (n:Person:Admin) WHERE n.age > 1 RETURN n.name AS name`
		write      = `MATCH (n:Person:Admin) SET n.seen = true`
		executions = 4
	)
	run := func(t *testing.T, counting bool) uint64 {
		t.Helper()
		g := lpgtest.StringFloat64(t)
		runWrite(t, NewEngine(g), `CREATE (:Person:Admin {name:'a', age: 30}), (:Person {name:'b', age: 31})`)
		// The paged label intersection (task 3531) pre-empts the re-anchor on
		// this shape; disabling it keeps the re-anchor the plan under test (D657
		// amended, rmp #3532).
		e := NewEngineWithOptions(g, EngineOptions{DisableBitmapIntersection: true})
		e.countMemoHitsForTest = counting
		before := minLabelScanBuildCount.Load()
		for i := 0; i < executions; i++ {
			if rows := drainRows(t, e, read); len(rows) != 1 || rows[0] != `name="a"` {
				t.Fatalf("execution %d: rows %v, want [name=\"a\"]", i, rows)
			}
			runWrite(t, e, write)
		}
		return minLabelScanBuildCount.Load() - before
	}

	if n := run(t, false); n != 0 {
		t.Errorf("minLabelScanBuildCount advanced by %d with countMemoHitsForTest off, want 0", n)
	}
	if n := run(t, true); n < 2*executions {
		t.Errorf("minLabelScanBuildCount advanced by %d with countMemoHitsForTest on, want at least %d: "+
			"the control does not exercise the re-anchor on both paths", n, 2*executions)
	}
}
