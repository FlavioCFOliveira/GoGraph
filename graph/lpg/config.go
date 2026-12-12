package lpg

// Config is the storage-neutral configuration of a graph (sprint 382 D30):
// the weight encoding and the sizing of the in-memory mode of the paged
// engine (D3a, an in-memory graph is the paged engine over a temporary store
// run without fsync). No field names a type of a storage package, so the
// public constructors can take it without exposing one.
//
// graph/lpg/paged.OptionsFromConfig maps the sizing fields onto the paged
// engine's options; validation happens there, at open, with typed errors.
// [New] keeps its adjlist.Config parameter in this pass: task 3497 (Retire
// the old in-memory engine) switches it to Config.
//
// Config is a plain value and safe for concurrent use once built; the
// constructors that take it do not retain it.
type Config struct {
	// Weightless builds a graph whose edges carry no weight: the store's
	// weight encoding is none. It must agree with the absence of a weight
	// codec.
	Weightless bool
	// PageCacheBytes is the page-cache arena in bytes, fixed at open and
	// rounded down to whole pages; zero selects the paged engine's default
	// (64 MiB); at least 64 pages.
	PageCacheBytes int64
	// MemoryBudgetBytes is the one memory budget in bytes (D17a): the arena
	// plus the remainder shared by query memory and RAM metadata. Zero tracks
	// memory without refusing; otherwise it must exceed PageCacheBytes by at
	// least the WAL buffer (16 MiB by default).
	MemoryBudgetBytes int64
	// PageSize is the data-file page size in bytes. The storage format fixes
	// it at compile time (16 KiB, D15b); zero selects it and any other value
	// is refused at open.
	PageSize int
	// EvictionReserve is the number of free page frames the background evictor
	// keeps available; zero selects the page cache's default; at most half the
	// frames (at least 1).
	EvictionReserve int
}
