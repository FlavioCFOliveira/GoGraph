package portalbase_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/portalbase"
)

// TestQuestionsSectionA: Q001–Q008 on the synthetic sample, every golden item.
func TestQuestionsSectionA(t *testing.T) { portalbase.RunSectionGolden(t, 'A') }

// TestQuestionTasksSectionA: Q001–Q008 through PortalBaseQuestion in a
// script, checked against the goldens, two runs doing identical work.
func TestQuestionTasksSectionA(t *testing.T) { runSectionScript(t, 'A') }
