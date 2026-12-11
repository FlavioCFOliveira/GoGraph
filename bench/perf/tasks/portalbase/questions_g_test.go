package portalbase_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/portalbase"
)

// TestQuestionsSectionG: Q097–Q099 on the synthetic sample for every golden
// item, round after round; Q100, which has no pools, runs once, after item
// 0's writes, and its check proves the restoration (TestSectionGRestored
// covers repeated rounds).
func TestQuestionsSectionG(t *testing.T) { portalbase.RunSectionGolden(t, 'G') }
