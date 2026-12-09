package portalbase_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/portalbase"
)

// TestQuestionsSectionB: Q009–Q030 on the synthetic sample, every golden item.
func TestQuestionsSectionB(t *testing.T) { portalbase.RunSectionGolden(t, 'B') }
