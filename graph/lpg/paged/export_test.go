package paged

import (
	"time"

	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// PurgeActionsForTest returns the record purger chain c's purge worker runs
// (index → user keys → dense → records → schema). A test calls it only after
// [undo.Purger.Close] stopped that worker: the chain's scratch memory serves
// one goroutine at a time. Test-only seam (sprint decision D558: a re-walk of
// a rolled-back transaction's purge, as a restart runs it).
func PurgeActionsForTest(c *Components) undo.RecordPurger { return c.purgeActions }

// SetCloseQuiesceWaitForTest replaces DefaultCloseQuiesceWait for c, so a test
// can prove Close's bound without waiting the default (task 3488).
func SetCloseQuiesceWaitForTest(c *Components, d time.Duration) { c.quiesceWait = d }
