package csr

// budget.go — budgeted CSR construction (sprint 382 task 3460, catalogue need
// N77; docs/research/sprint-382/phase2-gap-analysis.md §4.3, §4.4; decisions
// D11a, D17a).
//
// Whole-graph (class B/C) algorithms run over an in-RAM CSR whose arrays are
// O(V + E) of RAM that the shared memory budget must see (D11a: the O(V) state
// of a whole-graph algorithm is charged to the budget, with a typed error when
// it does not fit). Every array a budgeted builder allocates is charged to a
// memtrack account BEFORE it is allocated; a refusal returns the account's
// typed error and releases what was already charged, so no partial CSR exists.
//
// This file holds the reservation, the budgeted derived builders
// ([CSR.BuildReverseBudget], [CSR.BuildSymmetricBudget]) and the assembly
// hook ([FromRunsBudget]) a builder outside this package uses. The projection
// of the paged store lives in graph/csr/storecsr, so that this package depends
// on no store package (task 3460 coordinator DECISION 4891: store/txn tests
// import store/snapshot, which imports this package).
//
// Prior art: docs/research/sprint-382/phase1b-prior-art.md §9.4 (the CSR as an
// analytic projection of the store) and §1.4 (Kùzu charges its frontier and
// state arrays to its buffer manager; MIT, insight only).

import (
	"errors"
	"fmt"
	"math"
	"sync/atomic"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
)

// ErrProjectionConfig reports a budgeted build called with a missing input: a
// nil memory account, or (graph/csr/storecsr) a nil kernel.
var ErrProjectionConfig = errors.New("csr: invalid projection configuration")

// sizeU64 is the size of one uint64 or graph.NodeID element.
const sizeU64 = 8

// sizeOf returns the in-memory size of one W.
//
// unsafe.Sizeof is used only to size a reservation; no pointer is converted.
func sizeOf[W any]() uintptr {
	var zero W
	return unsafe.Sizeof(zero)
}

// arrayBytes returns n·elem as an int64, or an error wrapping
// memtrack.ErrPoolExhausted when the product does not fit: an array that large
// can never be admitted by any budget.
func arrayBytes(n uint64, elem uintptr) (int64, error) {
	e := uint64(elem)
	if e == 0 || n == 0 {
		return 0, nil
	}
	if n > math.MaxInt64/e {
		return 0, fmt.Errorf("csr: array of %d × %d bytes: %w", n, e, memtrack.ErrPoolExhausted)
	}
	return int64(n * e), nil // n·e ≤ MaxInt64, checked above
}

// orderScratchBytes returns the bytes [OrderRuns] allocates for a CSR whose
// longest run holds longest slots: the destination, weight and handle scratch
// columns above the insertion-sort cutoff, and the two packed-key radix buffers
// above the radix cutoff. It mirrors the allocations in orderRuns exactly.
func orderScratchBytes(longest uint64, weighted, handled bool, wSize uintptr) (int64, error) {
	var total int64
	add := func(elem uintptr) error {
		n, err := arrayBytes(longest, elem)
		if err != nil {
			return err
		}
		if total > math.MaxInt64-n {
			return fmt.Errorf("csr: ordering scratch: %w", memtrack.ErrPoolExhausted)
		}
		total += n
		return nil
	}
	if longest > runOrderInsertionCutoff {
		if err := add(sizeU64); err != nil {
			return 0, err
		}
		if weighted {
			if err := add(wSize); err != nil {
				return 0, err
			}
		}
		if handled {
			if err := add(sizeU64); err != nil {
				return 0, err
			}
		}
	}
	if longest > radixSortCutoff {
		if err := add(2 * sizeU64); err != nil {
			return 0, err
		}
	}
	return total, nil
}

// Reservation is the memory a budgeted build charged to one memtrack account
// for the arrays of one CSR. A builder outside this package (the store
// projection in graph/csr/storecsr) creates one with [NewReservation],
// charges every array to it before allocating the array, and hands it to
// [FromRunsBudget], after which the CSR owns it and [CSR.Release] returns it.
// A build that fails returns everything with [Reservation.ReleaseAll].
//
// Concurrency: the charging methods (Reserve, ReserveArray, ReserveColumns,
// Release) are called by the one building goroutine. ReleaseAll is safe for
// concurrent use with itself and returns the charge exactly once, through an
// atomic swap. A nil *Reservation is the unbudgeted path: every method is a
// no-op that never fails.
type Reservation struct {
	acct *memtrack.Account
	n    atomic.Int64 // bytes currently charged
}

// NewReservation returns an empty reservation charging acct. A nil acct
// returns an error wrapping [ErrProjectionConfig].
func NewReservation(acct *memtrack.Account) (*Reservation, error) {
	if acct == nil {
		return nil, fmt.Errorf("%w: nil memory account", ErrProjectionConfig)
	}
	return &Reservation{acct: acct}, nil
}

// Reserve charges n bytes to the account before the caller allocates them.
// A refusal returns the account's error (wrapping memtrack.ErrPoolExhausted)
// and charges nothing. n <= 0 charges nothing.
func (r *Reservation) Reserve(n int64) error {
	if r == nil || n <= 0 {
		return nil
	}
	if err := r.acct.Reserve(n); err != nil {
		return fmt.Errorf("csr: %w", err)
	}
	r.n.Add(n)
	return nil
}

// ReserveArray charges an array of n elements of elem bytes. A product that
// does not fit an int64 returns an error wrapping memtrack.ErrPoolExhausted:
// an array that large can never be admitted by any budget.
func (r *Reservation) ReserveArray(n uint64, elem uintptr) error {
	if r == nil {
		return nil
	}
	b, err := arrayBytes(n, elem)
	if err != nil {
		return err
	}
	return r.Reserve(b)
}

// ReserveColumns charges the per-arc columns of a CSR of n arcs: edges
// always, weights of wSize bytes each when weighted, handles when handled.
func (r *Reservation) ReserveColumns(n uint64, weighted, handled bool, wSize uintptr) error {
	if r == nil {
		return nil
	}
	per := uintptr(sizeU64)
	if weighted {
		per += wSize
	}
	if handled {
		per += sizeU64
	}
	return r.ReserveArray(n, per)
}

// Release returns n bytes of a temporary allocation that is no longer
// referenced. n must not exceed what the caller charged for that allocation.
func (r *Reservation) Release(n int64) {
	if r == nil || n <= 0 {
		return
	}
	r.n.Add(-n)
	r.acct.Release(n)
}

// ReleaseAll returns everything still charged; later calls return nothing.
func (r *Reservation) ReleaseAll() {
	if r == nil {
		return
	}
	if n := r.n.Swap(0); n > 0 {
		r.acct.Release(n)
	}
}

// FromRunsBudget assembles a CSR from columns a budgeted builder filled and
// charged to r: vertices is the offsets array (length MaxNodeID + 1), edges
// and handles the per-arc destination and relationship-id columns, weights
// the per-arc weights or nil, order the number of nodes. It orders every run
// by (destination, handle), the invariant of every CSR this package builds
// ([OrderRuns]), charging the ordering scratch to r before allocating it and
// releasing it after; the result owns r until [CSR.Release].
//
// The columns are adopted without copying and without validation, as
// [FromArrays] adopts them; the caller guarantees len(handles) == len(edges)
// and, when weights is non-nil, len(weights) == len(edges). When r refuses
// the scratch the error wraps memtrack.ErrPoolExhausted, no run has been
// reordered, and r still holds every charge for the caller to return with
// [Reservation.ReleaseAll].
//
// Concurrency: FromRunsBudget writes the columns; the caller must not share
// them until it returns. The result has the concurrent read contract of [CSR].
func FromRunsBudget[W any](vertices []uint64, edges []graph.NodeID, weights []W, handles []uint64, order uint64, r *Reservation) (*CSR[W], error) {
	if err := orderRuns(vertices, edges, weights, handles, r); err != nil {
		return nil, err
	}
	return &CSR[W]{
		vertices: vertices,
		edges:    edges,
		weights:  weights,
		handles:  handles,
		order:    order,
		size:     uint64(len(edges)),
		res:      r,
	}, nil
}

// Release returns the memory reservation of a budgeted CSR ([FromRunsBudget],
// [CSR.BuildReverseBudget], [CSR.BuildSymmetricBudget]) to its memtrack
// account. Call it once the CSR is no longer used: the arrays stay valid for
// readers that still hold the CSR, but the budget no longer counts them.
// Release is idempotent, safe for concurrent use with itself and with every
// reader, and a no-op on a CSR built without a budget.
func (c *CSR[W]) Release() { c.res.ReleaseAll() }

// BuildReverseBudget is [CSR.BuildReverse] charging every array of the result
// to budget before allocating it. When budget refuses a reservation it returns
// an error wrapping memtrack.ErrPoolExhausted, releases what it had charged and
// returns no CSR. The result owns its reservation: return it with
// [CSR.Release].
//
// When c is symmetric by construction ([CSR.KnownSymmetric]) the reverse is c's
// own arrays: the result is a new CSR value sharing them, charged nothing, and
// its Release is a no-op — the arrays stay charged to c's own reservation, if
// any, for as long as c holds it.
//
// A nil budget returns an error wrapping [ErrProjectionConfig]. Concurrency:
// as [CSR.BuildReverse], it only reads c.
func (c *CSR[W]) BuildReverseBudget(budget *memtrack.Account) (*CSR[W], error) {
	if budget == nil {
		return nil, fmt.Errorf("%w: nil memory account", ErrProjectionConfig)
	}
	if c.symmetric {
		rv := *c
		rv.res = nil
		return &rv, nil
	}
	r := &Reservation{acct: budget}
	rv, err := c.buildReverse(r)
	if err != nil {
		r.ReleaseAll()
		return nil, err
	}
	rv.res = r
	return rv, nil
}

// BuildSymmetricBudget is [CSR.BuildSymmetric] charging every array of the
// result, and the scratch of its run ordering, to budget before allocating it.
// When budget refuses a reservation it returns an error wrapping
// memtrack.ErrPoolExhausted, releases what it had charged and returns no CSR.
// The result owns its reservation: return it with [CSR.Release].
//
// A nil budget returns an error wrapping [ErrProjectionConfig]. Concurrency:
// as [CSR.BuildSymmetric], it only reads c.
func (c *CSR[W]) BuildSymmetricBudget(budget *memtrack.Account) (*CSR[W], error) {
	if budget == nil {
		return nil, fmt.Errorf("%w: nil memory account", ErrProjectionConfig)
	}
	r := &Reservation{acct: budget}
	s, err := c.buildSymmetric(r)
	if err != nil {
		r.ReleaseAll()
		return nil, err
	}
	s.res = r
	return s, nil
}
