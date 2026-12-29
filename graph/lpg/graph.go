// Package lpg implements the Labelled Property Graph model: nodes keyed by a
// user key of type N, each with a set of labels and a bag of typed
// properties, and directed relationships of weight type W, each with an
// optional type and its own properties.
//
// Every Graph is backed by the paged storage engine (graph/lpg/paged): [New]
// and [NewCtx] build one over a private temporary store run without fsync
// (the in-memory mode, D3a), and [NewWithBackend] wraps a store the caller
// opened (store.OpenCtx). The methods of Graph route to that engine; the
// property-value model lives in graph/lpg/value and is re-exported here.
//
// # Reads and writes
//
// A read opens a snapshot ([Graph.BeginRead], [Graph.ReadAt]) and sees
// exactly the transactions committed before it. The error-returning readers
// (the Ctx forms) report storage failures; the error-less readers are lossy: a
// storage failure yields the empty result (D564). A direct mutator runs as one
// implicit storage transaction ([BackendData.WriteImplicit]) that commits when
// the write succeeds and leaves nothing otherwise; a write-write conflict a
// fresh snapshot can cure is retried by the engine, while a conflict with an
// explicit transaction still in flight is returned as an error wrapping
// *mvcc.Conflict, and retries past the engine's wait budget return an error
// wrapping mvcc.ErrWaitBudgetExceeded. A batch bracket ([Graph.ApplyVersioned] and its relatives)
// runs as one transaction that commits when its function returns nil and
// leaves nothing otherwise.
//
// # Lifetime
//
// The caller owns the graph and must close it with [Graph.Close] or
// [Graph.CloseCtx]: an unclosed graph leaks the engine's goroutines, its
// mappings and, for a graph built by [New], its temporary directory.
//
// # Concurrency
//
// Graph is safe for concurrent use by any number of goroutines; the engine
// bounds the write transactions alive at once (writers past the bound wait in
// arrival order, bounded by their context).
package lpg

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
)

// Errors of the graph's lifecycle; each is the paged engine's sentinel, so
// errors.Is matches either name.
var (
	// ErrInvalidConfig reports a constructor call the engine refuses: a nil
	// key codec, or Weightless disagreeing with a nil weight codec.
	ErrInvalidConfig = paged.ErrInvalidConfig
	// ErrInvalidOptions reports a [Config] sizing field out of range.
	ErrInvalidOptions = paged.ErrInvalidOptions
	// ErrClosed reports a use of a graph after Close began. Every read and
	// write of this package and of package cypher matches it then, also through
	// a view, a transaction or a result that was open when Close gave up
	// waiting; the error of the storage layer that refused stays wrapped. A
	// store that stopped before it was closed matches [ErrStoreUnavailable] too.
	ErrClosed = paged.ErrClosed
	// ErrCommitted is wrapped by an error met after a write was committed: it is stored, and
	// whoever repeats it writes it twice.
	ErrCommitted = paged.ErrCommitted
	// ErrCommitUnknown is wrapped by the error of a write of which it is not known whether it is
	// committed: the store has stopped, and the next open finds out. After every error of a write
	// that matches neither this nor [ErrCommitted], nothing is stored.
	ErrCommitUnknown = paged.ErrCommitUnknown
	// ErrTransactionsRemain reports a Close whose context ended while
	// transactions or readers were still open; the store is released anyway.
	ErrTransactionsRemain = paged.ErrTransactionsRemain
)

// Graph is a labelled property graph over the paged storage engine.
//
// Graph is safe for concurrent use by any number of goroutines. It must not
// be copied.
type Graph[N comparable, W any] struct {
	// backend is the storage engine; bdata is the same value as its label,
	// property and keyed-write capability. Both are set at construction.
	backend Backend[N, W]
	bdata   BackendData[N, W]
	// edgeOps pools the *edgePropOp of [Graph.AddEdgeLabeledWithProperty],
	// so the write allocates no closure per call (task 3530).
	edgeOps sync.Pool
	// keySeq is the graph's synthetic node-key sequence ([Graph.KeySequence]).
	keySeq KeySequence
}

// New returns an empty graph over a fresh in-memory store (the paged
// engine's in-memory mode: a private temporary directory, no fsync, deleted
// by Close). keys encodes the node keys and is required; weights encodes the
// edge weights and must be nil exactly when cfg.Weightless is set. It is
// [NewCtx] with context.Background.
//
// The caller owns the graph and must close it ([Graph.Close]).
func New[N comparable, W any](cfg Config, keys codec.Codec[N], weights codec.WeightCodec[W]) (*Graph[N, W], error) {
	return NewCtx[N, W](context.Background(), cfg, keys, weights)
}

// NewCtx is [New] with ctx bounding the creation of the store only; the
// graph's lifetime is not tied to ctx. Invalid arguments are refused with
// [ErrInvalidConfig] or [ErrInvalidOptions] before any file is created.
func NewCtx[N comparable, W any](ctx context.Context, cfg Config, keys codec.Codec[N], weights codec.WeightCodec[W]) (*Graph[N, W], error) {
	if keys == nil {
		return nil, fmt.Errorf("%w: a key codec is required", ErrInvalidConfig)
	}
	if cfg.Weightless != (weights == nil) {
		return nil, fmt.Errorf("%w: Weightless must equal a nil weight codec", ErrInvalidConfig)
	}
	pg, err := paged.OpenInMemory[N, W](ctx, paged.Config[N, W]{Codec: keys, WeightCodec: weights, Weightless: cfg.Weightless}, pagedOptions(cfg))
	if err != nil {
		return nil, err
	}
	g, err := NewWithBackend[N, W](pg)
	if err != nil {
		return nil, errors.Join(err, pg.Close(context.WithoutCancel(ctx)))
	}
	return g, nil
}

// pagedOptions returns the paged-engine options cfg selects (D30): the page
// cache, memory budget, page size and eviction reserve; every other field is
// zero, selecting its default.
func pagedOptions(cfg Config) *paged.Options {
	return &paged.Options{
		PageCacheBytes:    cfg.PageCacheBytes,
		MemoryBudgetBytes: cfg.MemoryBudgetBytes,
		PageSize:          cfg.PageSize,
		EvictionReserve:   cfg.EvictionReserve,
	}
}

// NewWithBackend returns a graph over the storage backend b, which must also
// implement [BackendData] (the paged engine's *paged.Graph does). The graph
// takes ownership of b: [Graph.Close] closes it.
func NewWithBackend[N comparable, W any](b Backend[N, W]) (*Graph[N, W], error) {
	if b == nil {
		return nil, fmt.Errorf("%w: nil storage backend", ErrInvalidConfig)
	}
	d, ok := b.(BackendData[N, W])
	if !ok {
		return nil, fmt.Errorf("%w: storage backend %T does not store labels and properties", ErrInvalidConfig, b)
	}
	return &Graph[N, W]{backend: b, bdata: d}, nil
}

// Close closes the graph's store: it waits for every reader and write
// transaction to end, then stops the engine's goroutines and releases its
// files. It is [Graph.CloseCtx] with context.Background, so it waits for a
// transaction the caller never ends; use CloseCtx to bound the wait.
func (g *Graph[N, W]) Close() error { return g.CloseCtx(context.Background()) }

// CloseCtx is [Graph.Close] with ctx bounding the wait for open transactions:
// when ctx ends first the store is released anyway and the error wraps
// [ErrTransactionsRemain] and ctx's error. A reader, a writer or a result that is
// still at work then ends with [ErrClosed]; the memory of the page cache is given
// back at once and its address space when nothing refers to the graph any more
// (docs/persistence.md §8). It is idempotent: a repeated call
// returns the first call's result. Every later use of the graph fails with
// [ErrClosed]. Safe for concurrent use.
func (g *Graph[N, W]) CloseCtx(ctx context.Context) error { return g.backend.Close(ctx) }

// InMemory reports whether g's store runs in the paged engine's in-memory
// mode ([New], [NewCtx], or [NewWithBackend] over paged.OpenInMemory): g owns
// that store outright and [Graph.Close] deletes it. It reports false for a
// store opened by store.Open, whose shutdown belongs to the store.DB that
// opened it, and for a backend that does not report its mode. A component
// holding g without owning it — a Cypher engine — closes g only when this
// reports true (rmp #3753).
//
// The result is fixed at construction and never changes; safe for concurrent
// use.
func (g *Graph[N, W]) InMemory() bool {
	m, ok := g.backend.(interface{ InMemory() bool })
	return ok && m.InMemory()
}

// Backend returns g's storage backend. Safe for concurrent use.
func (g *Graph[N, W]) Backend() Backend[N, W] { return g.backend }

// Paged returns what the backend's [Backend.PagedView] returns for a nil
// snapshot — nil, since a view needs a registered snapshot. A reader that
// needs a view opens a snapshot and uses [ReadView.Paged]. Safe for
// concurrent use.
func (g *Graph[N, W]) Paged() any { return g.backend.PagedView(nil) }

// SharedMemoryBudget returns the backend's memory budget (D17a). Safe for
// concurrent use.
func (g *Graph[N, W]) SharedMemoryBudget() *memtrack.Budget { return g.backend.SharedMemoryBudget() }

// KeySequence returns the graph's synthetic node-key sequence. Safe for
// concurrent use.
func (g *Graph[N, W]) KeySequence() *KeySequence { return &g.keySeq }

// SetValidator installs v as the schema validator every later property write
// runs before it writes anything; nil clears it. It is a no-op on a backend
// that runs no validator. Safe for concurrent use.
func (g *Graph[N, W]) SetValidator(v SchemaValidator) {
	if bv, ok := g.backend.(BackendValidation); ok {
		bv.SetValidator(v)
	}
}

// Validator returns the installed [SchemaValidator], or nil. Safe for
// concurrent use.
func (g *Graph[N, W]) Validator() SchemaValidator {
	if bv, ok := g.backend.(BackendValidation); ok {
		return bv.Validator()
	}
	return nil
}

// ValidateProperty runs the installed validator against one property value
// without writing anything, returning nil when none is installed. A caller
// that buffers a write uses it to refuse the write before it becomes
// durable. Safe for concurrent use.
func (g *Graph[N, W]) ValidateProperty(propKey string, v PropertyValue) error {
	if val := g.Validator(); val != nil {
		return val.Validate(propKey, v)
	}
	return nil
}
