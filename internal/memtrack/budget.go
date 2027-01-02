package memtrack

import (
	"fmt"
	"iter"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// MaxAccounts bounds the number of metadata accounts one [Budget] hands out.
// Accounts are created at store open, one per RAM-metadata structure (page
// table, frame metadata, commit-status table, caches), so the bound is never
// reached by a correct caller; it exists so the account list is not unbounded.
const MaxAccounts = 64

// Budget metrics (sprint 382 task 3472, catalogue need N89), emitted by
// [Budget.Publish]:
//
//   - memtrack.budget.total_bytes (gauge): the whole budget, 0 when tracking only;
//   - memtrack.budget.shared_bytes (gauge): the remainder shared by query memory
//     and metadata, 0 when tracking only;
//   - memtrack.budget.reserved_bytes{consumer} (gauge): bytes each consumer
//     holds — consumer "page_cache" (the fixed reservation), "query" (open
//     statements, [Budget.QueryUsed]) and one value per metadata [Account] name;
//   - memtrack.budget.refused{consumer} (counter): reservations refused with
//     [ErrPoolExhausted] — "query" ([Pool.Refused]) and one value per account.
const (
	metricBudgetTotal    = "memtrack.budget.total_bytes"
	metricBudgetShared   = "memtrack.budget.shared_bytes"
	metricBudgetReserved = "memtrack.budget.reserved_bytes"
	metricBudgetRefused  = "memtrack.budget.refused"

	// ConsumerPageCache and ConsumerQuery are the consumer label values of the
	// page-cache reservation and of query memory; no [Account] may take them.
	ConsumerPageCache = "page_cache"
	ConsumerQuery     = "query"
)

// Label sets of the two built-in consumers, built once (internal/metrics Labels).
var (
	labelsPageCache = consumerLabels(ConsumerPageCache)
	labelsQuery     = consumerLabels(ConsumerQuery)
)

// consumerLabels returns the label set {consumer=name}.
func consumerLabels(name string) metrics.Labels {
	return metrics.NewLabels(metrics.Label{Name: "consumer", Value: name})
}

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
// [Budget.Publish] exports the budget's capacity, each consumer's usage and
// each consumer's refusals as memtrack.budget.* metrics.
//
// Budget is safe for concurrent use by any number of goroutines.
type Budget struct {
	total     int64
	pageCache int64
	pool      *Pool

	mu       sync.Mutex
	accounts []*Account // guarded by mu; append-only, at most MaxAccounts

	// changes keeps the accounts and the pool in step for [Budget.QueryUsed], which
	// takes it exclusively; an account holds it shared while it changes both. The
	// statements, whose admission is the hot path, take no part (rmp #3976).
	changes sync.RWMutex

	pubMu        sync.Mutex // serialises Publish
	lastQueryRef uint64     // guarded by pubMu: Pool.Refused published last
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
// structure. The name is the account's consumer label in metrics, so it must
// come from a closed set fixed in code. It fails, wrapping [ErrPoolExhausted],
// once [MaxAccounts] accounts exist, and with a plain error when name is empty,
// is [ConsumerPageCache] or [ConsumerQuery], or names an existing account (two
// accounts of one name would share one gauge series).
func (b *Budget) Account(name string) (*Account, error) {
	if name == "" || name == ConsumerPageCache || name == ConsumerQuery {
		return nil, fmt.Errorf("memtrack: account name %q is empty or reserved", name)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.accounts) >= MaxAccounts {
		return nil, errTooManyAccounts
	}
	for _, a := range b.accounts {
		if a.name == name {
			return nil, fmt.Errorf("memtrack: account %q already exists", name)
		}
	}
	a := &Account{b: b, name: name, labels: consumerLabels(name)}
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

// QueryUsed returns the bytes query statements currently hold: what the pool holds
// without what the metadata accounts hold. No account changes while it reads, so one
// halfway through a change never shows in the result: with no statement open it is 0
// (rmp #3953). It holds up the accounts for one load of each, and no statement.
func (b *Budget) QueryUsed() int64 {
	b.changes.Lock()
	defer b.changes.Unlock()
	b.mu.Lock()
	defer b.mu.Unlock()
	used := b.pool.Used()
	for _, a := range b.accounts {
		used -= a.used.Load()
	}
	return used
}

// Publish emits the budget metrics through the current internal/metrics
// backend: the memtrack.budget.total_bytes, memtrack.budget.shared_bytes and
// memtrack.budget.reserved_bytes{consumer} gauges, and the
// memtrack.budget.refused{consumer} counter as the delta since the previous
// publication. Calls
// are serialised; run it from one metrics.Publisher per Budget. It allocates
// nothing and holds b's account lock only to read the account list's length.
func (b *Budget) Publish() {
	b.pubMu.Lock()
	defer b.pubMu.Unlock()
	b.mu.Lock()
	// accounts is append-only: the first n entries never change, so they are
	// read below without the lock.
	accounts := b.accounts[:len(b.accounts):len(b.accounts)]
	b.mu.Unlock()

	metrics.SetGauge(metricBudgetTotal, float64(b.total))
	metrics.SetGauge(metricBudgetShared, float64(b.pool.Limit()))
	metrics.SetGaugeLabelled(metricBudgetReserved, labelsPageCache, float64(b.pageCache))

	for _, a := range accounts {
		used := a.used.Load()
		metrics.SetGaugeLabelled(metricBudgetReserved, a.labels, float64(used))
		if r := a.refused.Load(); r > a.lastRefused {
			metrics.IncCounterLabelled(metricBudgetRefused, a.labels, r-a.lastRefused)
			a.lastRefused = r
		}
	}
	metrics.SetGaugeLabelled(metricBudgetReserved, labelsQuery, float64(b.QueryUsed()))
	if r := b.pool.Refused(); r > b.lastQueryRef {
		metrics.IncCounterLabelled(metricBudgetRefused, labelsQuery, r-b.lastQueryRef)
		b.lastQueryRef = r
	}
}

// Account is the memory account of one RAM-metadata structure, drawing from its
// Budget's shared pool. Reservations never wait: a refusal returns at once, the
// structure's operation fails with the error, and nothing is allocated.
//
// Account is safe for concurrent use by any number of goroutines; Reserve and
// Release change the shared pool's counter and the account's own with atomics, and
// exclude only [Budget.QueryUsed].
type Account struct {
	b       *Budget
	name    string
	labels  metrics.Labels // {consumer=name}, built once
	used    atomic.Int64
	refused atomic.Uint64 // reservations refused; touched only on refusal

	lastRefused uint64 // guarded by b.pubMu: refused published last
}

// Name returns the account's metrics label.
func (a *Account) Name() string { return a.name }

// Used returns the bytes the account currently holds.
func (a *Account) Used() int64 { return a.used.Load() }

// Refused returns the number of reservations the account had refused.
func (a *Account) Refused() uint64 { return a.refused.Load() }

// Reserve charges n bytes to the shared pool before the caller allocates them.
// It returns an error wrapping [ErrPoolExhausted] when the pool cannot supply
// them; nothing is charged then. A non-positive n is a no-op.
func (a *Account) Reserve(n int64) error {
	if n <= 0 {
		return nil
	}
	if a.reserve(n) {
		return nil
	}
	if p := a.b.pool; p.spares.ever.Load() {
		done := p.reclaim() // no metadata is refused for what a statement only keeps to save work
		ok := a.reserve(n)
		done()
		if ok {
			return nil
		}
	}
	a.refused.Add(1)
	return fmt.Errorf("memtrack: %s: reserve %d bytes: %w", a.name, n, ErrPoolExhausted)
}

func (a *Account) reserve(n int64) bool {
	a.b.changes.RLock()
	defer a.b.changes.RUnlock()
	if !a.b.pool.tryReserve(n) {
		return false
	}
	a.used.Add(n)
	return true
}

// Release returns n bytes previously reserved, which may admit queued
// statements. A non-positive n is a no-op. Releasing more than the account holds
// is a caller defect; the excess is clamped so the shared pool never goes
// negative on this account's behalf.
func (a *Account) Release(n int64) {
	if n <= 0 {
		return
	}
	a.b.changes.RLock()
	defer a.b.changes.RUnlock()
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
