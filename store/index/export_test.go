package index

// SetRecheckHookForTest installs f as the hook of purge's re-check of no-flip
// records on x (nil removes it): f runs on the purge goroutine as a re-check
// starts, and the function it returns runs as the re-check ends.
func SetRecheckHookForTest(x *Indexes, f func() func()) {
	if f == nil {
		x.seam.hook.Store(nil)
		return
	}
	x.seam.hook.Store(&f)
}

// RecheckStatsForTest returns the number of re-checks of no-flip records that
// walked an entity, and of undo records their walks read, on x.
func RecheckStatsForTest(x *Indexes) (rechecks, reads uint64) {
	return x.seam.rechecks.Load(), x.seam.reads.Load()
}
