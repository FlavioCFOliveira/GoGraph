package stats

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
)

// Durable statistics (sprint 382 task 3443, docs/storage-format-v1.md §12.1
// tree 9, §12.8): the read side of the STATS system tree of the paged store.
// Entry key = labelID u32 BE ‖ propKeyID u32 BE; value = a bundle v1 inline,
// or, with btree.FlagValueChain, chainRef u64 + totalBytes u64 naming the
// overflow chain that holds it (§10.3, §11.3).

// Bounds of a [Store] (UNMEASURED: to be confirmed by the benchmark tasks).
const (
	// DefaultMaxBundles bounds the bundles one load reads: the (label,
	// property) vocabulary of a store.
	DefaultMaxBundles = 1 << 16
	// DefaultMaxBundleBytes bounds the size of one bundle a load accepts.
	// A bundle holds inline values only (each VE1 value at most
	// pagefile.BigValueBytes), so a dense HLL, 32 MCV values and two
	// histogram domains of at most 2·256 buckets stay near 1.1 MiB.
	DefaultMaxBundleBytes = 4 << 20
	// bundleOverheadBytes approximates the Go heap a decoded bundle holds
	// beyond its encoded size (maps, slice headers, interface values);
	// memtrack's bound is approximate by design.
	bundleOverheadBytes = 1024
	// statsKeyBytes is the STATS key: labelID u32 BE, propKeyID u32 BE.
	statsKeyBytes = 8
	// chainValueBytes is a VAL_CHAIN value: chainRef u64, totalBytes u64.
	chainValueBytes = 16
)

// Errors of the durable statistics store.
var (
	// ErrInvalidStoreConfig reports a [StoreConfig] that misses a dependency
	// or holds a bound out of range.
	ErrInvalidStoreConfig = errors.New("stats: invalid durable statistics configuration")
	// ErrStatsBudget reports a load refused by a bound: more bundles than
	// MaxBundles, a bundle above MaxBundleBytes, or memory the account
	// refused. Nothing is published and nothing stays charged.
	ErrStatsBudget = errors.New("stats: statistics load exceeds its bound")
)

// ChainReader reads the overflow chain of a STATS entry stored with
// btree.FlagValueChain: the chain at chainRef holding totalBytes bytes,
// written for the bundle of key. It appends the bytes to dst and returns the
// extended slice; a chain that fails validation returns an error wrapping
// pagefile.ErrCorrupt. The paged store implements it over record.ChainStore,
// with the chain owner its STATS write protocol assigns to key.
//
// Implementations must be safe for concurrent use.
type ChainReader interface {
	ReadStatsChain(ctx context.Context, key Key, chainRef, totalBytes uint64, dst []byte) ([]byte, error)
}

// StoreConfig configures [NewStore]. Tree, Chains, Converter and Account are
// required; a zero bound takes its default.
//
// A StoreConfig is a plain value; NewStore keeps the objects it names, not the
// struct.
type StoreConfig[T any] struct {
	// Tree is the STATS system tree of index.bin (tree id 9, §12.1).
	Tree *btree.Tree
	// Chains reads the bundles stored out of line.
	Chains ChainReader
	// Converter maps T to and from the stored property values.
	Converter ValueConverter[T]
	// Account is the statistics' memory account in the store's shared
	// budget (D17a): every loaded bundle is charged to it.
	Account *memtrack.Account
	// MaxBundles bounds the bundles one load reads (default
	// DefaultMaxBundles).
	MaxBundles int
	// MaxBundleBytes bounds one bundle's encoded size (default
	// DefaultMaxBundleBytes).
	MaxBundleBytes int
}

// Store is the durable statistics set of a paged store: it reads the bundles
// of the STATS tree and publishes them into a [Collector] lazily, on the
// first [Store.EnsureLoaded] — never at open, so opening a store costs no
// statistics I/O. A load reads only the STATS tree and the chains of its
// entries, at most MaxBundles bundles of at most MaxBundleBytes each, and
// charges every decoded bundle to the account; a refused bound fails the
// load with [ErrStatsBudget], publishing nothing.
//
// Store is safe for concurrent use by any number of goroutines: after the
// first load, EnsureLoaded is one atomic load; loads and publications
// serialise on an internal mutex, so a load never overwrites a set a refresh
// published through [Store.Publish]. It spawns no goroutine.
type Store[T any] struct {
	tree      *btree.Tree
	chains    ChainReader
	conv      ValueConverter[T]
	account   *memtrack.Account
	maxN      int
	maxBytes  int
	mu        sync.Mutex // serialises Load, EnsureLoaded's load and Publish
	published atomic.Bool
	charged   int64 // guarded by mu: bytes charged for the published set
}

// NewStore returns the durable statistics store over cfg. It fails with an
// error wrapping [ErrInvalidStoreConfig] for a missing dependency or a
// negative bound.
func NewStore[T any](cfg StoreConfig[T]) (*Store[T], error) {
	switch {
	case cfg.Tree == nil, cfg.Chains == nil, cfg.Converter == nil, cfg.Account == nil:
		return nil, fmt.Errorf("%w: missing dependency", ErrInvalidStoreConfig)
	case cfg.MaxBundles < 0, cfg.MaxBundleBytes < 0:
		return nil, fmt.Errorf("%w: negative bound", ErrInvalidStoreConfig)
	}
	if d := cfg.Tree.Descriptor(); d.Layout != btree.LayoutSlotted || d.KeyFormat != btree.KeyBytes {
		return nil, fmt.Errorf("%w: tree is not SLOTTED BYTES", ErrInvalidStoreConfig)
	}
	s := &Store[T]{
		tree:     cfg.Tree,
		chains:   cfg.Chains,
		conv:     cfg.Converter,
		account:  cfg.Account,
		maxN:     cfg.MaxBundles,
		maxBytes: cfg.MaxBundleBytes,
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

// Publish publishes set into c as the current statistics — the step a
// refresh takes after its set is persisted — and marks the store loaded, so a
// later EnsureLoaded never replaces it with the older persisted set. The memory
// of the set it replaces is returned to the account; set itself is not charged
// (its size was bounded by the refresh that built it).
func (s *Store[T]) Publish(c *Collector[T], set map[Key]*Stats[T]) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c.Publish(set)
	s.account.Release(s.charged)
	s.charged = 0
	s.published.Store(true)
}

// Load reads every bundle of the STATS tree and returns them, without
// publishing. The memory charged for the returned set is released before Load
// returns: a caller that keeps the set owns its bound. Errors: [ErrStatsBudget],
// a corrupt entry or bundle (wrapping pagefile.ErrCorrupt), the tree's and the
// chain reader's errors, and ctx's.
func (s *Store[T]) Load(ctx context.Context) (map[Key]*Stats[T], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	set, charged, err := s.load(ctx)
	s.account.Release(charged)
	return set, err
}

// load reads the STATS tree. On success it returns the set and the bytes
// charged for it; on failure it releases what it charged. The caller holds
// s.mu.
func (s *Store[T]) load(ctx context.Context) (map[Key]*Stats[T], int64, error) {
	var charged int64
	fail := func(err error) (map[Key]*Stats[T], int64, error) {
		s.account.Release(charged)
		return nil, 0, err
	}
	set := make(map[Key]*Stats[T])
	cur := s.tree.Seek(ctx, nil, nil)
	defer cur.Close()
	var chainBuf []byte
	for cur.Next() {
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		if len(set) >= s.maxN {
			return fail(fmt.Errorf("%w: more than %d bundles", ErrStatsBudget, s.maxN))
		}
		kb := cur.Key()
		if len(kb) != statsKeyBytes {
			return fail(bundleCorrupt("STATS key of the wrong length"))
		}
		key := Key{Label: binary.BigEndian.Uint32(kb[0:4]), Prop: binary.BigEndian.Uint32(kb[4:8])}
		val := cur.Value()
		switch cur.Flags() {
		case 0:
		case btree.FlagValueChain:
			if len(val) != chainValueBytes {
				return fail(bundleCorrupt("STATS chain reference of the wrong length"))
			}
			ref := binary.LittleEndian.Uint64(val[0:8])
			total := binary.LittleEndian.Uint64(val[8:16])
			if total == 0 || total > uint64(s.maxBytes) {
				return fail(fmt.Errorf("%w: bundle of %d bytes", ErrStatsBudget, total))
			}
			var err error
			if chainBuf, err = s.chains.ReadStatsChain(ctx, key, ref, total, chainBuf[:0]); err != nil {
				return fail(fmt.Errorf("stats: reading the bundle of %d/%d: %w", key.Label, key.Prop, err))
			}
			if uint64(len(chainBuf)) != total {
				return fail(bundleCorrupt("STATS chain length differs from its reference"))
			}
			val = chainBuf
		default:
			return fail(bundleCorrupt("STATS entry flags not 0 or VAL_CHAIN"))
		}
		if len(val) > s.maxBytes {
			return fail(fmt.Errorf("%w: bundle of %d bytes", ErrStatsBudget, len(val)))
		}
		cost := int64(len(val)) + bundleOverheadBytes
		if err := s.account.Reserve(cost); err != nil {
			return fail(fmt.Errorf("%w: %w", ErrStatsBudget, err))
		}
		charged += cost
		st, err := DecodeBundle(val, s.conv)
		if err != nil {
			return fail(fmt.Errorf("stats: bundle of %d/%d: %w", key.Label, key.Prop, err))
		}
		set[key] = st
	}
	if err := cur.Err(); err != nil {
		return fail(err)
	}
	return set, charged, nil
}

// AppendKey appends the STATS key of k (labelID u32 BE ‖ propKeyID u32 BE,
// §12.1) to dst.
func AppendKey(dst []byte, k Key) []byte {
	dst = binary.BigEndian.AppendUint32(dst, k.Label)
	return binary.BigEndian.AppendUint32(dst, k.Prop)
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
