package memtrack

import (
	"fmt"
	"iter"
	"sync"
	"sync/atomic"
)

// MaxAccounts bounds the number of metadata accounts one [Budget] hands out.
// Accounts are created at store open, one per RAM-metadata structure (page
// table, frame metadata, commit-status table, caches), so the bound is never
// reached by a correct caller; it exists so the account list is not unbounded.
const MaxAccounts = 64

// Budget is the one memory budget of a store with a page cache (sprint 382
// D17a). The page cache's frame memory is reserved once, at open, and never
// changes; the remainder is shared, through one [Pool], by query memory (the
// statements admitted with [Pool.Begin]) and by RAM metadata (each structure
// charging its [Account]).
//
// A Budget whose total is zero tracks every consumer without refusing any.
// Exceeding the shared remainder returns [ErrPoolExhausted] (statements and
// metadata accounts) or [ErrStatementExceeded] (a statement over its own cap),
// wrapped; spilling to disk is deferred (D14a).
//
// Budget is safe for concurrent use by any number of goroutines.
type Budget struct {
	total     int64
	pageCache int64
	pool      *Pool

	mu       sync.Mutex
	accounts []*Account // guarded by mu; at most MaxAccounts
}

// NewBudget returns a Budget of total bytes of which pageCacheBytes are reserved
// for the page cache. The shared remainder, total − pageCacheBytes, bounds the
// Pool that query memory and metadata accounts draw from.
//
// total == 0 tracks without refusing. Otherwise total must exceed
// pageCacheBytes, so that some memory is left for metadata and queries; both
// must be non-negative.
func NewBudget(total, pageCacheBytes int64) (*Budget, error) {
	if total < 0 || pageCacheBytes < 0 {
		return nil, fmt.Errorf("memtrack: negative budget (total %d, page cache %d)", total, pageCacheBytes)
	}
	shared := int64(0)
	if total > 0 {
		if pageCacheBytes >= total {
			return nil, fmt.Errorf("memtrack: page cache %d bytes leaves no room in a %d-byte budget",
				pageCacheBytes, total)
		}
		shared = total - pageCacheBytes
	}
	return &Budget{total: total, pageCache: pageCacheBytes, pool: NewPool(shared)}, nil
}

// Total returns the whole budget in bytes, 0 when the Budget only tracks.
func (b *Budget) Total() int64 { return b.total }

// PageCacheBytes returns the fixed page-cache reservation.
func (b *Budget) PageCacheBytes() int64 { return b.pageCache }

// Shared returns the bytes shared by query memory and metadata, 0 when the
// Budget only tracks.
func (b *Budget) Shared() int64 { return b.pool.Limit() }

// Pool returns the shared pool. Query execution admits statements against it
// with [Pool.Begin]; metadata accounts draw from the same counter.
func (b *Budget) Pool() *Pool { return b.pool }

// errTooManyAccounts reports that a Budget already handed out MaxAccounts
// accounts. It wraps ErrPoolExhausted: the caller's structure cannot be
// accounted, so it cannot be built.
var errTooManyAccounts = fmt.Errorf("memtrack: more than %d metadata accounts: %w", MaxAccounts, ErrPoolExhausted)

// Account returns a new metadata account named name, for one RAM-metadata
// structure. The name labels the account's usage in metrics. It fails, wrapping
// [ErrPoolExhausted], once [MaxAccounts] accounts exist.
func (b *Budget) Account(name string) (*Account, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.accounts) >= MaxAccounts {
		return nil, errTooManyAccounts
	}
	a := &Account{b: b, name: name}
	b.accounts = append(b.accounts, a)
	return a, nil
}

// Accounts yields every metadata account's name and current usage in bytes, in
// creation order, for metrics. Usage read during concurrent reservations is a
// point-in-time value per account.
func (b *Budget) Accounts() iter.Seq2[string, int64] {
	return func(yield func(string, int64) bool) {
		b.mu.Lock()
		list := append([]*Account(nil), b.accounts...)
		b.mu.Unlock()
		for _, a := range list {
			if !yield(a.name, a.used.Load()) {
				return
			}
		}
	}
}

// MetadataUsed returns the bytes all metadata accounts currently hold.
func (b *Budget) MetadataUsed() int64 {
	var n int64
	for _, used := range b.Accounts() {
		n += used
	}
	return n
}

// QueryUsed returns the bytes query statements currently hold: the shared pool's
// usage minus the metadata accounts'. Under concurrent change it is approximate
// and never reported below zero.
func (b *Budget) QueryUsed() int64 {
	return max(b.pool.Used()-b.MetadataUsed(), 0)
}

// Account is the memory account of one RAM-metadata structure, drawing from its
// Budget's shared pool. Reservations never wait: a refusal returns at once, the
// structure's operation fails with the error, and nothing is allocated.
//
// Account is safe for concurrent use by any number of goroutines; Reserve and
// Release touch the shared pool's padded counter and the account's own counter
// with atomics only.
type Account struct {
	b    *Budget
	name string
	used atomic.Int64
}

// Name returns the account's metrics label.
func (a *Account) Name() string { return a.name }

// Used returns the bytes the account currently holds.
func (a *Account) Used() int64 { return a.used.Load() }

// Reserve charges n bytes to the shared pool before the caller allocates them.
// It returns an error wrapping [ErrPoolExhausted] when the pool cannot supply
// them; nothing is charged then. A non-positive n is a no-op.
func (a *Account) Reserve(n int64) error {
	if n <= 0 {
		return nil
	}
	if !a.b.pool.tryReserve(n) {
		return fmt.Errorf("memtrack: %s: reserve %d bytes: %w", a.name, n, ErrPoolExhausted)
	}
	a.used.Add(n)
	return nil
}

// Release returns n bytes previously reserved, which may admit queued
// statements. A non-positive n is a no-op. Releasing more than the account holds
// is a caller defect; the excess is clamped so the shared pool never goes
// negative on this account's behalf.
func (a *Account) Release(n int64) {
	if n <= 0 {
		return
	}
	for {
		u := a.used.Load()
		r := min(n, u)
		if r <= 0 {
			return
		}
		if a.used.CompareAndSwap(u, u-r) {
			a.b.pool.release(r)
			return
		}
	}
}
