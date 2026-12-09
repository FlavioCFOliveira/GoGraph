package portalbase_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/perftest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testlayers"
)

// Shipped question scripts, run at scale tiny through the gograph-bench
// registry: every one of the 100 questions executes through
// PortalBaseQuestion or PortalBaseWrite, and Teardown checks each result
// against the section's golden file.
const (
	questionsScript = "../../scripts/portalbase/questions.bench"
	sweepScript     = "../../scripts/portalbase/questions-sweep.bench"
)

// TestQuestionScript runs questions.bench once. A second run would only
// repeat the check: every execution counts 1 and Teardown pins its digest to
// the golden file, so two passing runs always do identical work.
func TestQuestionScript(t *testing.T) {
	t.Parallel()
	perftest.Run(t, questionsScript, "scale=tiny")
}

// TestQuestionSweepScript runs questions-sweep.bench once at 1 and 2 workers
// (five rounds), so the parallel blocks and feed items beyond 0 are checked
// through the task path too. Soak layer: it costs about 55 s under -race,
// and RunSectionGolden already checks items 0–15 of every question with pools.
func TestQuestionSweepScript(t *testing.T) {
	testlayers.RequireSoak(t)
	t.Parallel()
	perftest.Run(t, sweepScript, "scale=tiny", "workers=sweep(w: 1, 2)")
}
