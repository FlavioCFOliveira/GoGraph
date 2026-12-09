package portalbase_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/portalbase"
)

// TestQuestionsSectionF: Q085–Q096 on the synthetic sample, every golden item.
func TestQuestionsSectionF(t *testing.T) { portalbase.RunSectionGolden(t, 'F') }
