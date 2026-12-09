package portalbase_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/portalbase"
)

// TestQuestionsSectionC: Q031–Q036 on the synthetic sample, every golden item.
func TestQuestionsSectionC(t *testing.T) { portalbase.RunSectionGolden(t, 'C') }
