package paged

import (
	"errors"
	"syscall"

	"github.com/FlavioCFOliveira/GoGraph/internal/memlimit"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// cachesize.go — the default page cache of an in-memory graph (rmp #4019).
//
// A store on disk is as large as its files when it opens, and store.Open sizes the cache from
// them. An in-memory graph is empty when it opens and may grow to any size; what the cache
// does not hold is written to its temporary directory and read back. So the default is a share
// of the memory of the host, and the operating system gives the memory only as pages are used.

const (
	// inMemoryCacheShare is the part of the host's memory, or of the container's limit, that
	// the default cache of one in-memory graph may take: a quarter.
	inMemoryCacheShare = 4
	// maxInMemoryCacheBytes bounds that default: 4 GiB. The bookkeeping of its frames takes
	// about 16 MiB, allocated at open.
	maxInMemoryCacheBytes int64 = 4 << 30
)

// inMemoryCacheBytes returns the page cache of an in-memory graph opened with o, on a host of
// host bytes of memory (known only if ok). A size the caller set stays, and so does
// [DefaultPageCacheBytes] under a memory budget, which the caller shared out with that size in
// mind; the default is never below it. The race build keeps it too: its arena is heap memory,
// which the race detector shadows at once.
func inMemoryCacheBytes(o *Options, host int64, ok bool) int64 {
	switch {
	case o.PageCacheBytes != 0:
		return o.PageCacheBytes
	case !ok || raceBuild || o.MemoryBudgetBytes != 0:
		return DefaultPageCacheBytes
	}
	share := min(host/inMemoryCacheShare, maxInMemoryCacheBytes)
	return max(share/pagefile.PageSize*pagefile.PageSize, DefaultPageCacheBytes)
}

// openInMemorySized calls open with the page cache for o. Where the system refuses to map a cache
// of the default's choice — strict overcommit, a limit of the address space — it opens with
// [DefaultPageCacheBytes].
func openInMemorySized[T any](o *Options, open func(cache int64) (T, error)) (T, error) {
	host, ok := memlimit.Host()
	size := inMemoryCacheBytes(o, host, ok)
	v, err := open(size)
	if o.PageCacheBytes == 0 && size > DefaultPageCacheBytes && errors.Is(err, syscall.ENOMEM) {
		return open(DefaultPageCacheBytes)
	}
	return v, err
}
