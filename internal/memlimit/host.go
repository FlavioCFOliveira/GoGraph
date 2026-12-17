package memlimit

// Host returns the memory of the host the process runs on, in bytes: the
// smaller of the physical RAM and the cgroup memory limit (v2 memory.max,
// else v1 memory.limit_in_bytes) when either is readable, and whether one
// was found at all.
//
// Unlike [Available], Host ignores the Go soft memory limit, which bounds
// the Go heap only: it sizes off-heap memory such as the page-cache arena
// (store.Options.PageCacheBytes). Physical RAM is read on linux
// (sysinfo(2)) and darwin (sysctl hw.memsize); on other platforms only a
// cgroup limit can be found.
//
// Host reads the system on every call and caches nothing; it is meant for a
// store open, never a query path.
//
// Safe for concurrent use.
func Host() (int64, bool) {
	phys, ok := physicalMemory()
	return hostFrom(phys, ok, cgroupV2Max, cgroupV1Max)
}

// hostFrom is the body of [Host] over the physical memory phys (valid when
// physOK) and the cgroup v2 and v1 limit files, split out for the tests.
func hostFrom(phys int64, physOK bool, v2, v1 string) (int64, bool) {
	limit, ok := readCgroupLimit(v2)
	if !ok {
		limit, ok = readCgroupLimit(v1)
	}
	switch {
	case physOK && phys > 0 && ok:
		return min(phys, limit), true
	case physOK && phys > 0:
		return phys, true
	case ok:
		return limit, true
	}
	return 0, false
}
