// Package storeproj runs the store-backed entry points of the whole-graph
// (class B and C) algorithms of package search and its subpackages over a
// budgeted projection of the paged store (sprint 382 task 3467, catalogue need
// N84; docs/research/sprint-382/phase2-gap-analysis.md §4.2 classes B and C,
// §15; decision D11a).
//
// # Responsibility
//
// storeproj owns the lifecycle of one store-backed algorithm run: building the
// CSR projection of the store under the shared memory budget, reserving the
// algorithm's working state before the algorithm allocates it, and returning
// both reservations on every exit path. It does not implement any algorithm
// (the *csr.CSR functions of search, search/centrality and search/community
// do), does not estimate an algorithm's state (each entry point declares it
// through a [WorkingSet]), and does not build CSRs itself (package csr does).
// It is internal so that only the <Algo>Store entry points are public.
//
// A class-B or class-C algorithm reads the whole graph, so on the paged engine
// it first needs an in-RAM CSR projection of the store, and then allocates
// O(V) to O(V²) working state over it. Both are charged to the shared budget
// before they are allocated; a refusal returns the budget's error, wrapping
// memtrack.ErrPoolExhausted, and nothing is allocated past it.
//
// Prior art: docs/research/sprint-382/phase1b-prior-art.md §1.4 — Kùzu
// charges an algorithm's frontier and state arrays to its buffer manager
// before allocating them (MIT; insight only, no code copied).
//
// Out-of-core execution, for graphs whose projection or working state does
// not fit the budget, is recorded on tasks 3391 (FINDINGs 4243, 4245) and 3467
// and is not implemented this sprint (D11a: page-cache-backed arrays are
// deferred).
package storeproj

import (
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"

	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
)

var (
	// ErrNoBudget is returned by [Run] given a nil memory account: algorithm
	// state must be charged to the shared budget (D11a). Package search
	// re-exports it as search.ErrNoBudget.
	ErrNoBudget = errors.New("search: nil memory account")
	// ErrProjection is returned by [Run] given a [Projection] outside the
	// declared constants. Package search re-exports it as
	// search.ErrProjection.
	ErrProjection = errors.New("search: invalid store projection")
)

// Projection selects the CSR [Run] builds from the store's relationships.
// Its values equal those of search.Projection, which converts to it.
//
// A Projection is a plain value and safe for concurrent use.
type Projection uint8

const (
	// Outgoing projects each relationship as one arc from its source to its
	// target ([storecsr.Build]).
	Outgoing Projection = iota
	// Incoming projects each relationship as one arc from its target to its
	// source ([csr.CSR.BuildReverseBudget] of the outgoing projection).
	Incoming
	// Undirected projects each relationship as an arc in both directions
	// ([csr.CSR.BuildSymmetricBudget] of the outgoing projection);
	// reciprocal relationships become parallel arcs.
	Undirected
)

// String returns the projection's name.
func (p Projection) String() string {
	switch p {
	case Outgoing:
		return "outgoing"
	case Incoming:
		return "incoming"
	case Undirected:
		return "undirected"
	default:
		return fmt.Sprintf("Projection(%d)", uint8(p))
	}
}

// WorkingSet sums the bytes of the working arrays an algorithm allocates over
// a projection, so that [Run] reserves them before the algorithm runs. Every
// product and sum is overflow-checked: a size that does not fit an int64
// makes [WorkingSet.Bytes] return an error wrapping memtrack.ErrPoolExhausted,
// because no budget can admit it.
//
// The sizes are upper bounds of the algorithm's peak working memory, not
// exact counts: an append-grown slice is charged at twice its final length
// ([WorkingSet.Grown]) and a map at twice its entries plus control bytes
// ([WorkingSet.Map]).
//
// A WorkingSet is owned by one goroutine and is not safe for concurrent use.
// Its zero value is an empty set.
type WorkingSet struct {
	bytes int64
	err   error
}

// Array adds an array of n elements of elem bytes each.
func (s *WorkingSet) Array(n, elem uint64) { s.Matrix(1, n, elem) }

// Matrix adds rows·cols elements of elem bytes each: a dense matrix, or one
// array of cols elements for each of rows workers.
func (s *WorkingSet) Matrix(rows, cols, elem uint64) {
	if s.err != nil || rows == 0 || cols == 0 || elem == 0 {
		return
	}
	if cols > math.MaxInt64/elem || rows > math.MaxInt64/(cols*elem) {
		s.err = fmt.Errorf("search: working state of %d × %d × %d bytes: %w", rows, cols, elem, memtrack.ErrPoolExhausted)
		return
	}
	s.add(int64(rows * cols * elem)) // ≤ MaxInt64, checked above
}

// Grown adds a slice that append grows to at most n elements of elem bytes:
// 2n elements are charged for the capacity doubling of append.
func (s *WorkingSet) Grown(n, elem uint64) { s.Matrix(2, n, elem) }

// Map adds a Go map of at most n entries whose key and value occupy entry
// bytes together: one control byte per slot, and twice the slots for the
// table's load factor and growth.
func (s *WorkingSet) Map(n, entry uint64) {
	if entry == math.MaxUint64 {
		s.Matrix(2, n, entry) // records the overflow
		return
	}
	s.Matrix(2, n, entry+1)
}

// add sums n bytes, recording an overflow.
func (s *WorkingSet) add(n int64) {
	if s.bytes > math.MaxInt64-n {
		s.err = fmt.Errorf("search: working state above %d bytes: %w", int64(math.MaxInt64), memtrack.ErrPoolExhausted)
		return
	}
	s.bytes += n
}

// Bytes returns the total, or the error of the first overflow.
func (s *WorkingSet) Bytes() (int64, error) {
	if s.err != nil {
		return 0, s.err
	}
	return s.bytes, nil
}

// Run runs a whole-graph algorithm over a budgeted projection of the paged
// store. It is the one implementation of every store-backed class-B/C entry
// point.
//
// Steps, in order:
//
//  1. builds the outgoing projection of src through filter with
//     [storecsr.Build], charged to budget;
//  2. for [Incoming] or [Undirected], builds the reverse or the symmetric
//     projection with [csr.CSR.BuildReverseBudget] or
//     [csr.CSR.BuildSymmetricBudget], charged to budget, and then releases
//     the outgoing projection;
//  3. calls state with the projection, sums the working set it declares and
//     reserves that many bytes from budget;
//  4. calls run with the projection;
//  5. releases the working-state reservation and the projection before
//     returning, on every path, error and panic included.
//
// state must declare every array run allocates over the projection, as an
// upper bound; run must not retain the projection beyond its return. The
// value run produces is not charged once Run returns: it belongs to the
// caller.
//
// Errors: a nil budget returns [ErrNoBudget]; an undeclared proj returns
// [ErrProjection]; a refused reservation — of the projection or of the
// working state — returns an error wrapping memtrack.ErrPoolExhausted, and
// run is not called; the projection's other errors (cancellation, a revoked
// snapshot wrapping mvcc.ErrSnapshotTooOld, a nil kernel wrapping
// [csr.ErrProjectionConfig]) are returned wrapped; run's error is returned
// unchanged.
//
// Concurrency: Run is safe to call concurrently with itself and with writers
// of the store, as [storecsr.Build] is; budget is safe for concurrent
// use. state and run are called on the calling goroutine.
func Run[W any](ctx context.Context, src storecsr.Source[W], filter storecsr.Filter, proj Projection,
	budget *memtrack.Account, state func(c *csr.CSR[W], ws *WorkingSet), run func(c *csr.CSR[W]) error) error {
	if budget == nil {
		return ErrNoBudget
	}
	if proj > Undirected {
		return fmt.Errorf("%w: %s", ErrProjection, proj)
	}
	c, err := storecsr.Build(ctx, src, filter, budget)
	if err != nil {
		return fmt.Errorf("search: project store: %w", err)
	}
	// A projection built by storecsr.Build is never marked symmetric, so the
	// reverse and symmetric builders below allocate (and charge) their own
	// arrays and the outgoing projection can be released at once.
	switch proj {
	case Incoming:
		rv, err := c.BuildReverseBudget(budget)
		c.Release()
		if err != nil {
			return fmt.Errorf("search: project store (incoming): %w", err)
		}
		c = rv
	case Undirected:
		sym, err := c.BuildSymmetricBudget(budget)
		c.Release()
		if err != nil {
			return fmt.Errorf("search: project store (undirected): %w", err)
		}
		c = sym
	}
	defer c.Release()

	var ws WorkingSet
	if state != nil {
		state(c, &ws)
	}
	n, err := ws.Bytes()
	if err != nil {
		return err
	}
	if err := budget.Reserve(n); err != nil {
		return fmt.Errorf("search: working state of %d bytes: %w", n, err)
	}
	defer budget.Release(n)
	return run(c)
}

// Dims returns the three sizes a [WorkingSet] is computed from: n, the
// projection's node-id range (MaxNodeID, the length of every NodeID-indexed
// array); live, an upper bound of the nodes with an incident arc (the
// projected node count, capped at n); and e, the number of arcs.
//
// Dims only reads c and is safe for concurrent use.
func Dims[W any](c *csr.CSR[W]) (n, live, e uint64) {
	n = uint64(c.MaxNodeID())
	return n, min(c.Order(), n), uint64(len(c.EdgesSlice()))
}

// Workers returns the worker count a parallel algorithm runs with for a
// requested numWorkers: GOMAXPROCS when numWorkers ≤ 0, capped at limit (when
// limit > 0) and never below 1. Entry points size per-worker state with it.
//
// Workers is safe for concurrent use.
func Workers(numWorkers int, limit uint64) uint64 {
	w := uint64(runtime.GOMAXPROCS(0))
	if numWorkers > 0 {
		w = uint64(numWorkers)
	}
	if limit > 0 && w > limit {
		w = limit
	}
	return max(w, 1)
}
