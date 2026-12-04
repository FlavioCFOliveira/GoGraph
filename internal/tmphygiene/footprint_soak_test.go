package tmphygiene

// footprint_soak_test.go — the full temp-area byte accounting, moved out of the
// short layer by rmp #2550. See sizeForeignInShortLayer for what the short layer
// gave up and why this report is where it went.

import (
	"os"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testlayers"
)

// TestTempArea_ForeignFootprintReport sizes EVERY family in the system temp
// area, the module's own and everyone else's, and logs the table. It is the
// observation that corrected the #2527 diagnosis — this module's 533 MB against
// the go tool's 10.0 GB — kept where a walk of a multi-gigabyte foreign tree
// costs nothing that matters.
//
// It reaches no verdict, by design: no gate ever depended on a foreign byte
// total. The verdicts stay in the short layer (owned count, owned age, and free
// space on the repository volume).
func TestTempArea_ForeignFootprintReport(t *testing.T) {
	testlayers.RequireSoak(t)
	t.Parallel()

	scan, err := scanTempAreaWith(os.TempDir(), time.Now(), true)
	if err != nil {
		t.Skipf("cannot read the system temp area: %v", err)
	}
	t.Logf("%s", scan.report())
}
