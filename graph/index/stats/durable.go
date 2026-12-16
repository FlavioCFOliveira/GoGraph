package stats

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Durable statistics (sprint 382 task 3443, sprint DECISION 545;
// docs/storage-format-v1.md §12.1 tree 9, §12.8): the bridge between the
// in-RAM [Collector] and the persisted statistics set of the paged store,
// record.StatsStore, which owns the on-disk generation swap (keys, chains,
// the current-generation meta slot, retirement). This file encodes and
// decodes the bundles, bounds and charges what is loaded, and orders
// persistence before publication.

// Bounds of a [Store] (UNMEASURED: to be confirmed by the benchmark tasks).
const (
	// DefaultMaxBundles bounds the bundles one load reads and one
	// replacement writes: the (label, property) vocabulary of a store.
	DefaultMaxBundles = 1 << 16
	// DefaultMaxBundleBytes bounds the size of one bundle a load accepts and
	// a replacement writes. A bundle holds inline values only (each VE1 value
	// at most pagefile.BigValueBytes), so a dense HLL, 32 MCV values and two
	// histogram domains of at most 2·256 buckets stay near 1.1 MiB.
	DefaultMaxBundleBytes = 4 << 20
	// bundleOverheadBytes approximates the Go heap a decoded bundle holds
	// beyond its encoded size (maps, slice headers, interface values);
	// memtrack's bound is approximate by design.
	bundleOverheadBytes = 1024
	// loadAttempts bounds the reads of one load that a concurrent
	// publication of a new generation supersedes (record.ErrStatsSuperseded).
	loadAttempts = 3
)

// Errors of the durable statistics store.
var (
	// ErrInvalidStoreConfig reports a [StoreConfig] that misses a dependency
	// or holds a bound out of range.
	ErrInvalidStoreConfig = errors.New("stats: invalid durable statistics configuration")
	// ErrStatsBudget reports a load or a replacement refused by a bound:
	// more bundles than MaxBundles, a bundle above MaxBundleBytes, or memory
	// the account refused. Nothing is published and nothing stays charged.
	ErrStatsBudget = errors.New("stats: statistics load exceeds its bound")
	// ErrStatsBusy reports a load superseded by concurrent publications of
	// new generations on every one of its attempts; the next call retries.
	ErrStatsBusy = errors.New("stats: statistics replaced during every load attempt")
)

// StoreConfig configures [NewStore]. Persisted, Converter and Account are
// required; a zero bound takes its default.
//
// A StoreConfig is a plain value; NewStore keeps the objects it names, not the
// struct.
type StoreConfig[T any] struct {
	// Persisted is the persisted statistics set of the paged store.
	Persisted *record.StatsStore
	// Converter maps T to and from the stored property values.
	Converter ValueConverter[T]
	// Account is the statistics' memory account in the store's shared
	// budget (D17a): every loaded bundle is charged to it.
	Account *memtrack.Account
	// MaxBundles bounds the bundles one load reads and one replacement
	// writes (default DefaultMaxBundles).
	MaxBundles int
	// MaxBundleBytes bounds one bundle's encoded size (default
	// DefaultMaxBundleBytes).
	MaxBundleBytes int
}

// Store is the durable statistics set of a paged store: it reads the persisted
// bundles and publishes them into a [Collector] lazily, on the first
// [Store.EnsureLoaded] — never at open, so opening a store costs no
// statistics I/O — and it persists a refreshed set before publishing it
// ([Store.ReplaceStats]). A load reads only the bundles of the current
// generation, at most MaxBundles bundles of at most MaxBundleBytes each, and
// charges every decoded bundle to the account; a refused bound fails the load
// with [ErrStatsBudget], publishing nothing. A load always sees one complete
// generation: a read that a concurrent replacement supersedes is discarded and
// repeated.
//
// Store is safe for concurrent use by any number of goroutines: after the
// first load, EnsureLoaded is one atomic load; loads and publications
// serialise on an internal mutex, so a load never overwrites a set a refresh
// published; replacements serialise on a semaphore whose wait honours ctx, so
// sets are published in the order they are persisted. It spawns no goroutine.
type Store[T any] struct {
	persisted *record.StatsStore
	conv      ValueConverter[T]
	account   *memtrack.Account
	maxN      int
	maxBytes  int
	replace   chan struct{} // capacity 1: serialises ReplaceStats
	mu        sync.Mutex    // serialises Load, EnsureLoaded's load and Publish
	published atomic.Bool
	charged   int64 // guarded by mu: bytes charged for the published set
}

// NewStore returns the durable statistics store over cfg. It fails with an
// error wrapping [ErrInvalidStoreConfig] for a missing dependency or a
// negative bound.
func NewStore[T any](cfg StoreConfig[T]) (*Store[T], error) {
	switch {
	case cfg.Persisted == nil, cfg.Converter == nil, cfg.Account == nil:
		return nil, fmt.Errorf("%w: missing dependency", ErrInvalidStoreConfig)
	case cfg.MaxBundles < 0, cfg.MaxBundleBytes < 0:
		return nil, fmt.Errorf("%w: negative bound", ErrInvalidStoreConfig)
	}
	s := &Store[T]{
		persisted: cfg.Persisted,
		conv:      cfg.Converter,
		account:   cfg.Account,
		maxN:      cfg.MaxBundles,
		maxBytes:  cfg.MaxBundleBytes,
		replace:   make(chan struct{}, 1),
	}
	if s.maxN == 0 {
		s.maxN = DefaultMaxBundles
	}
	if s.maxBytes == 0 {
		s.maxBytes = DefaultMaxBundleBytes
	}
	return s, nil
}

// EnsureLoaded publishes the persisted statistics into c the first time it is
// called, and is a single atomic load afterwards. A failed load publishes
// nothing and is retried by the next call; its error is returned. When c
// already tracks statistics (a refresh published first), the persisted set is
// not read. The planner calls it before its first [Collector.Lookup].
func (s *Store[T]) EnsureLoaded(ctx context.Context, c *Collector[T]) error {
	if s.published.Load() {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.published.Load() {
		return nil
	}
	if c.Tracking() {
		s.published.Store(true)
		return nil
	}
	set, charged, err := s.load(ctx)
	if err != nil {
		return err
	}
	c.Publish(set)
	s.charged = charged
	s.published.Store(true)
	return nil
}

// Publish publishes set into c as the current statistics and marks the store
// loaded, so a later EnsureLoaded never replaces it with the persisted set.
// The memory of the set it replaces is returned to the account; set itself is
// not charged (its size was bounded by the refresh that built it). A refresh
// of the paged store calls [Store.ReplaceStats], which persists first.
func (s *Store[T]) Publish(c *Collector[T], set map[Key]*Stats[T]) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c.Publish(set)
	s.account.Release(s.charged)
	s.charged = 0
	s.published.Store(true)
}

// ReplaceStats persists set as the new statistics generation of the paged
// store (record.StatsStore.Replace: all-or-nothing on disk), then publishes it
// into c. Replacements serialise, so the set published last is the set
// persisted last.
//
// When persisting fails nothing is published and the previous persisted set
// stays current. An error wrapping record.ErrStatsCleanup means set was
// persisted and published and only the retirement of the replaced generation
// is pending. Errors also include [ErrStatsBudget] for a set above MaxBundles
// or a bundle above MaxBundleBytes (checked before anything is written),
// [ErrBundleValue] for a value without a stored form, and ctx's error.
//
// It encodes one bundle at a time into one reusable buffer, so its memory
// beyond set is one bundle. It spawns no goroutine.
func (s *Store[T]) ReplaceStats(ctx context.Context, c *Collector[T], set map[Key]*Stats[T]) error {
	if len(set) > s.maxN {
		return fmt.Errorf("%w: %d bundles, limit %d", ErrStatsBudget, len(set), s.maxN)
	}
	select {
	case s.replace <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-s.replace }()
	keys := make([]Key, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b Key) int {
		if a.Label != b.Label {
			return cmp.Compare(a.Label, b.Label)
		}
		return cmp.Compare(a.Prop, b.Prop)
	})
	bundles := func(yield func(record.StatsBundle, error) bool) {
		var buf []byte
		for _, k := range keys {
			var err error
			if buf, err = AppendBundle(buf[:0], set[k], s.conv); err != nil {
				yield(record.StatsBundle{}, fmt.Errorf("stats: bundle of %d/%d: %w", k.Label, k.Prop, err))
				return
			}
			if len(buf) > s.maxBytes {
				yield(record.StatsBundle{}, fmt.Errorf("%w: bundle of %d/%d is %d bytes", ErrStatsBudget, k.Label, k.Prop, len(buf)))
				return
			}
			if !yield(record.StatsBundle{Label: k.Label, Prop: k.Prop, Data: buf}, nil) {
				return
			}
		}
	}
	err := s.persisted.Replace(ctx, bundles)
	if err != nil && !errors.Is(err, record.ErrStatsCleanup) {
		return fmt.Errorf("stats: persisting statistics: %w", err)
	}
	s.Publish(c, set)
	return err
}

// Load reads every bundle of the current persisted generation and returns
// them, without publishing. The memory charged for the returned set is
// released before Load returns: a caller that keeps the set owns its bound.
// Errors: [ErrStatsBudget], [ErrStatsBusy], a corrupt entry or bundle
// (wrapping pagefile.ErrCorrupt), the persisted store's errors, and ctx's.
func (s *Store[T]) Load(ctx context.Context) (map[Key]*Stats[T], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	set, charged, err := s.load(ctx)
	s.account.Release(charged)
	return set, err
}

// load reads the current generation, repeating a read that a concurrent
// publication superseded at most loadAttempts times. On success it returns
// the set and the bytes charged for it; on failure it releases what it
// charged. The caller holds s.mu.
func (s *Store[T]) load(ctx context.Context) (map[Key]*Stats[T], int64, error) {
	for range loadAttempts {
		set, charged, err := s.loadOnce(ctx)
		if err == nil {
			return set, charged, nil
		}
		if !errors.Is(err, record.ErrStatsSuperseded) {
			return nil, 0, err
		}
	}
	return nil, 0, ErrStatsBusy
}

// loadOnce is one read of the current generation.
func (s *Store[T]) loadOnce(ctx context.Context) (map[Key]*Stats[T], int64, error) {
	var charged int64
	set := make(map[Key]*Stats[T])
	err := s.persisted.Read(ctx, uint64(s.maxBytes), func(b record.StatsBundle) error {
		if len(set) >= s.maxN {
			return fmt.Errorf("%w: more than %d bundles", ErrStatsBudget, s.maxN)
		}
		cost := int64(len(b.Data)) + bundleOverheadBytes
		if err := s.account.Reserve(cost); err != nil {
			return fmt.Errorf("%w: %w", ErrStatsBudget, err)
		}
		charged += cost
		st, err := DecodeBundle(b.Data, s.conv)
		if err != nil {
			return fmt.Errorf("stats: bundle of %d/%d: %w", b.Label, b.Prop, err)
		}
		set[Key{Label: b.Label, Prop: b.Prop}] = st
		return nil
	})
	if err != nil {
		s.account.Release(charged)
		if errors.Is(err, record.ErrStatsBundleBound) {
			return nil, 0, fmt.Errorf("%w: %w", ErrStatsBudget, err)
		}
		return nil, 0, err
	}
	return set, charged, nil
}

// PopulationDrift returns |live − N0|: the absolute change of the label's
// exact live population since the bundle was built. The write-path counters
// ([Stats.Delta], [Stats.Deletes]) restart at their persisted values when a
// store reopens and miss every write made after the last refresh, so a
// staleness check over a loaded bundle adds this term; unlike a shrinkage-only
// term it also sees growth. Negative inputs, which no count produces, count as
// zero, so the difference of two non-negative int64 values cannot overflow.
func (s *Stats[T]) PopulationDrift(live int64) int64 {
	live, n0 := max(live, 0), max(s.n0, 0)
	if live >= n0 {
		return live - n0
	}
	return n0 - live
}
