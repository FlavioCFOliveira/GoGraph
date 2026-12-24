package datasets

// CacheReads returns the number of CSRs served from a cached csrfile since
// the process started.
func CacheReads() int64 { return cacheReads.Load() }
