package paged

import "github.com/FlavioCFOliveira/GoGraph/store/index"

// UndoRecordsWalked returns the undo records purge has read to find what replaced the
// versions it retired, in the records and in the indexes.
func (c *Components) UndoRecordsWalked() uint64 {
	return c.slotPurger.Stats().Walked + c.purgeActions.(*index.Purger).Stats().Walked
}

// IndexPurgeStats returns the counters of the index purger.
func (c *Components) IndexPurgeStats() index.PurgerStats {
	return c.purgeActions.(*index.Purger).Stats()
}
