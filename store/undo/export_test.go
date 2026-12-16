package undo

// SetPurgeLoadFault installs f as the purge worker's page-load fault: every
// undo page purge copies afterwards first calls f and fails with its error.
// A nil f removes it. Test-only seam (task 3498).
func SetPurgeLoadFault(p *Purger, f func(page uint64) error) {
	if f == nil {
		p.loadFault.Store(nil)
		return
	}
	p.loadFault.Store(&f)
}

// SetPurgeReadyFault installs f as the purge worker's readiness fault: a head
// transaction whose txid f reports true is treated as not yet having released
// its stream (the window between a commit's publication and its release). A
// nil f removes it. Test-only seam (task 3474).
func SetPurgeReadyFault(p *Purger, f func(txid uint64) bool) {
	if f == nil {
		p.readyFault.Store(nil)
		return
	}
	p.readyFault.Store(&f)
}

// SetPurgeHoldFrees installs f as the purge worker's leftover-free hold: a
// pass skips the leftover frees, and the frees under a deferred head advance
// (D646), of every stream f reports true for, as a purge that lags behind its
// head advances. A nil f removes it. Test-only seam (tasks 3523, 3532).
func SetPurgeHoldFrees(p *Purger, f func(stream int) bool) {
	if f == nil {
		p.holdFrees.Store(nil)
		return
	}
	p.holdFrees.Store(&f)
}
