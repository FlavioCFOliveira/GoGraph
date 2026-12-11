package portalbase_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/portalbase"
)

// TestQuestionsSectionE: Q045–Q084 on the synthetic sample, every golden item.
func TestQuestionsSectionE(t *testing.T) { portalbase.RunSectionGolden(t, 'E') }
