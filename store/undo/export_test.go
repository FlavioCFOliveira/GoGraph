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
