package store

import (
	"fmt"
	"math"
	"os"
	"path/filepath"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/memlimit"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// paged_cache_size.go — the store-sized default page cache (task 3602,
// DECISIONs 6181, 6184-6186). When neither store.Options nor the paged
// options of an open set PageCacheBytes, the open sizes the arena to the
// store it opens:
//
//	size = clamp(1.2 × data-page bytes, floor, ceiling), rounded down to whole pages
//
// The data-page bytes are the sizes of the six files under pages/ at open.
// The floor is paged.DefaultPageCacheBytes (64 MiB). The ceiling is
// (MemoryBudgetBytes − WALBufferBytes) / 2 when a budget is set, so the
// shared remainder keeps at least as much for query memory and metadata
// as the cache takes; otherwise half of memlimit.Host (the smaller of
// physical RAM and the cgroup limit), or paged.DefaultPageCacheBytes when
// the host memory is unreadable. A ceiling below the floor wins over the
// floor; the result is never below paged.MinPageCacheBytes, and an
// impossible budget is still refused by paged.Options.Validate. Prior art:
// Neo4j's sizing advice of store plus native indexes plus about 20 %
// (MemoryRecommendationsCommand, release/2026.11), measured in GoGraph by
// task 3585.

// hostMemory is the host memory bound of one open: bytes when ok.
type hostMemory struct {
	bytes int64
	ok    bool
}

// readHostMemory returns the host memory bound ([memlimit.Host]).
func readHostMemory() hostMemory {
	n, ok := memlimit.Host()
	return hostMemory{bytes: n, ok: ok}
}

// defaultPageCacheBytes returns the page cache of an open whose
// PageCacheBytes is 0, for dataBytes of data pages under the options po
// (MemoryBudgetBytes and WALBufferBytes are read) and the host bound host.
func defaultPageCacheBytes(dataBytes int64, po *paged.Options, host hostMemory) int64 {
	want := paged.DefaultPageCacheBytes
	switch {
	case dataBytes > math.MaxInt64/6*5:
		want = math.MaxInt64
	case dataBytes > 0:
		want = max(want, dataBytes+dataBytes/5) // 1.2 × dataBytes
	}
	size := min(want, pageCacheCeiling(po, host))
	size = max(size/pagefile.PageSize*pagefile.PageSize, paged.MinPageCacheBytes)
	return size
}

// pageCacheCeiling returns the largest default page cache under po and host.
func pageCacheCeiling(po *paged.Options, host hostMemory) int64 {
	if po.MemoryBudgetBytes > 0 {
		walBuffer := po.WALBufferBytes
		if walBuffer == 0 {
			walBuffer = wal.DefaultBufferBytes
		}
		return max(po.MemoryBudgetBytes-walBuffer, 0) / 2
	}
	if host.ok && host.bytes > 0 {
		return host.bytes / 2
	}
	return paged.DefaultPageCacheBytes
}

// dataPageBytes returns the total size in bytes of the data files of the
// store in dir (storage format §3.1: pages/nodes.bin … pages/undo.bin).
func dataPageBytes(dir string) (int64, error) {
	var total int64
	for _, k := range pagefile.FileKinds() {
		fi, err := os.Stat(filepath.Join(dir, pagefile.PagesDir, k.String()))
		if err != nil {
			return 0, fmt.Errorf("store: open %q: size data file: %w", dir, err)
		}
		if n := fi.Size(); n > 0 {
			if total > math.MaxInt64-n {
				return math.MaxInt64, nil
			}
			total += n
		}
	}
	return total, nil
}
