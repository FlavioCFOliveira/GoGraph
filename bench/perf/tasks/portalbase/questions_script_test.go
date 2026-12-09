package portalbase_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/perftest"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/portalbase"
)

// runSectionScript runs portalbase.SectionScript(section) twice through the
// gograph-bench registry: every question executes once per run through
// PortalBaseQuestion or PortalBaseWrite, its result is checked against the
// section's golden file in Teardown, and the two runs must do identical work.
func runSectionScript(t *testing.T, section byte) {
	t.Helper()
	path := filepath.Join(t.TempDir(), fmt.Sprintf("section-%c.bench", section))
	if err := os.WriteFile(path, []byte(portalbase.SectionScript(t, section)), 0o600); err != nil {
		t.Fatal(err)
	}
	a := perftest.Run(t, path)
	b := perftest.Run(t, path)
	perftest.RequireIdenticalWork(t, a, b)
}
