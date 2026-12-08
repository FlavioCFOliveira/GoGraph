package portalbase_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/perftest"
)

// TestScriptsDoIdenticalWork runs the shipped scripts on the synthetic
// sample through the gograph-bench registry, every Verify included (exact
// volumes per label and type after ingest and after reopening, every schema
// object reported by SHOW). ingest.bench is the full-dataset script; at scale
// tiny it reads the synthetic sample, as the soak coverage gate runs it, so no
// network is used; two runs of it must record identical count and digest
// columns. ingest-tiny.bench adds the txn path.
func TestScriptsDoIdenticalWork(t *testing.T) {
	const full = "../../scripts/portalbase/ingest.bench"
	a := perftest.Run(t, full, "scale=tiny")
	b := perftest.Run(t, full, "scale=tiny")
	perftest.RequireIdenticalWork(t, a, b)
	perftest.Run(t, "../../scripts/portalbase/ingest-tiny.bench")
}
