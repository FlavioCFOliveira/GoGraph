package portalbase_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/portalbase"
)

// TestQuestionsSectionD: Q037–Q044 on the synthetic sample, every golden item.
func TestQuestionsSectionD(t *testing.T) { portalbase.RunSectionGolden(t, 'D') }
