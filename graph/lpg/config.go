package lpg

// Config is the storage-neutral configuration of a graph (sprint 382 D30):
// the weight encoding and the sizing of the paged engine's in-memory mode
// ([New]). No field names a type of a storage package. Validation happens at
// construction, with errors wrapping [ErrInvalidOptions].
//
// Config is a plain value and safe for concurrent use once built; the
// constructors that take it do not retain it.
type Config struct {
	// Weightless builds a graph whose edges carry no weight: the store's
	// weight encoding is none. It must agree with a nil weight codec.
	Weightless bool
	// PageCacheBytes is the page-cache arena in bytes, fixed at open and
	// rounded down to whole pages; at least 64 pages. Zero selects a quarter
	// of the host's memory, or of the container's limit, at least 64 MiB and
	// at most 4 GiB for each graph; with a MemoryBudgetBytes, and in a race
	// build, 64 MiB. The system gives the memory as the graph uses it. A
	// larger graph writes pages to its temporary directory.
	PageCacheBytes int64
	// MemoryBudgetBytes is the one memory budget in bytes (D17a): the arena
	// plus the remainder shared by query memory and RAM metadata. Zero tracks
	// memory without refusing; otherwise it must exceed PageCacheBytes by at
	// least the WAL buffer (16 MiB by default).
	MemoryBudgetBytes int64
	// PageSize is the data-file page size in bytes. The storage format fixes
	// it at compile time (16 KiB, D15b); zero selects it and any other value
	// is refused.
	PageSize int
	// EvictionReserve is the number of free page frames the background evictor
	// keeps available; zero selects the page cache's default; at most half the
	// frames (at least 1).
	EvictionReserve int
}
