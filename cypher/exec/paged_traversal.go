package exec

// paged_traversal.go — the traversal state shared by the paged-engine
// variable-length and shortest-path operators (sprint 382 task 3454, catalogue
// need N71).
//
// # Responsibility
//
// [pagedTraversal] owns, for one operator: the kernel relationship-traversal
// cursor it re-initialises per expanded node, the snapshot captured in the
// operator's Init (statement stability, gap analysis §13.7), the relationship
// type set resolved to tokens, and the operator's statement memory account. It
// owns no search structure: frontiers, visited sets, predecessor and distance
// maps belong to the operator, which reserves their bytes through
// [pagedTraversal.reserve] or a [chargedLen] before growing them.
//
// # Memory accounting (D11a, D14a, D17a)
//
// The account is a memtrack.Local bound to the statement tracker the context
// carries, so every traversal structure draws from the one shared budget that
// also backs the page cache's remainder. A refused reservation returns
// memtrack.ErrPoolExhausted or memtrack.ErrStatementExceeded wrapped with %w,
// and the statement fails; nothing spills. Two charging modes exist:
//
//   - a structure reused across searches (a frontier slice, a cleared map, an
//     arena) is charged at its capacity high-water mark through a [chargedLen],
//     because clearing it keeps its memory;
//   - a structure allocated for one search only is charged through
//     [pagedTraversal.reserve] and released with [pagedTraversal.releaseSearch]
//     when the search ends.
//
// Everything is returned to the statement in [pagedTraversal.end].
//
// The byte figures are estimates of the Go heap a structure holds (a map slot
// of a Swiss table at its mean load, a slice element at its size); memtrack is
// approximate by design and bounds the overshoot per account.

import (
	"context"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Estimated heap bytes of the paged traversal structures.
const (
	// pagedU64Bytes is one uint64 element of a frontier slice.
	pagedU64Bytes = 8
	// pagedIntBytes is one int element of an index slice.
	pagedIntBytes = 8
	// pagedValueBytes is one expr.Value cell of an emitted list: the interface
	// header plus the boxed integer it usually points at.
	pagedValueBytes = 24
)

// pagedMapEntryBytes is the mean heap a Go map spends per entry whose key and
// value occupy kv bytes: a Swiss-table slot (kv plus one control byte) at the
// table's mean load between two growths (7/8 at most, 7/16 just after a
// doubling), about 12/7 of the slot.
func pagedMapEntryBytes(kv int64) int64 { return (kv + 1) * 12 / 7 }

// chargedLen is the number of elements of one reusable structure already
// charged to the operator's memory account. The structure is charged ahead of
// its growth, in doubling steps, so a structure that keeps its capacity across
// searches is charged once for it. Its zero value has charged nothing.
type chargedLen int64

// reserve charges mem for the structure to hold n elements of elem bytes each.
// It returns the statement tracker's refusal unwrapped; the caller wraps it.
func (c *chargedLen) reserve(mem *memtrack.Local, n int, elem int64) error {
	if int64(n) <= int64(*c) {
		return nil
	}
	next := max(int64(n), 2*int64(*c), 16)
	if err := mem.Grow((next - int64(*c)) * elem); err != nil {
		return err
	}
	*c = chargedLen(next)
	return nil
}

// pagedArc is one relationship a paged traversal crosses from a node.
type pagedArc struct {
	rel uint64 // relationship-record id (D6b)
	nbr uint64 // the far node; the node itself for a self-loop
	in  bool   // the node is the relationship's target: the arc runs against storage order
}

// hop returns the path hop that crosses a to its far node. The hop's edge cell
// is the relationship-record id, which the paged hydrators decode (task 3452).
func (a pagedArc) hop() hop { return hop{dstID: a.nbr, fwdPos: a.rel, reversed: a.in} }

// pagedTraversal is the cursor, snapshot, type set and memory account of one
// paged traversal operator. It is owned by its operator and, like it, is NOT
// safe for concurrent use.
type pagedTraversal struct {
	src   PagedSource
	names []string // relationship type names; empty accepts every type

	ctx  context.Context //nolint:containedctx // the context of the current Init, honoured by every expansion
	snap mvcc.Snapshot
	tc   *kernel.RelTraversalCursor

	types []uint32
	// noType is set when names is non-empty and none of them exists: no
	// relationship can be crossed.
	noType bool
	// open is set while the cursor iterates the node of the last start.
	open bool
	node uint64

	stmt      *memtrack.Stmt
	mem       memtrack.Local
	transient int64 // bytes reserved for the current search, released by releaseSearch

	reads int64 // relationships read over the operator's life, for the db-hits cell
}

// begin starts an Init: it captures the reader's snapshot, takes a cursor,
// resolves the type names and binds the memory account to the statement ctx
// carries. rebound reports that the account was re-bound to another statement;
// the operator must then drop every structure it charged, because the new
// account holds none of it.
func (t *pagedTraversal) begin(ctx context.Context) (rebound bool, err error) {
	t.ctx = ctx
	t.open = false
	if err := ctx.Err(); err != nil {
		return false, err
	}
	t.snap = t.src.PagedSnapshot()
	if t.tc == nil {
		t.tc = t.src.PagedKernel().RelTraversalCursor()
	}
	t.types = t.types[:0]
	t.noType = false
	if len(t.names) > 0 {
		ts := t.src.PagedTokens()
		for _, name := range t.names {
			id, ok, err := pagedToken(ctx, ts, record.TokenRelType, name)
			if err != nil {
				return false, err
			}
			if ok {
				t.types = append(t.types, id)
			}
		}
		t.noType = len(t.types) == 0
	}
	if st := memtrack.FromContext(ctx); st != t.stmt {
		t.mem.Bind(st)
		t.stmt = st
		t.transient = 0
		return true, nil
	}
	t.releaseSearch()
	return false, nil
}

// start positions the cursor on the relationships of node in direction dir.
func (t *pagedTraversal) start(node uint64, dir record.Direction) {
	t.node = node
	t.open = !t.noType
	if t.open {
		t.tc.Init(t.ctx, t.snap, node, dir, t.types)
	}
}

// next returns the next relationship of the node of the last start. At the end,
// and on a read error, it returns false; err then reports the error.
func (t *pagedTraversal) next() (pagedArc, bool) {
	if !t.open {
		return pagedArc{}, false
	}
	if !t.tc.Next() {
		t.open = false
		return pagedArc{}, false
	}
	t.reads++
	return pagedArc{rel: t.tc.RelID(), nbr: t.tc.Other(), in: t.tc.Dir() == record.DirIn}, true
}

// err returns the read error that ended the last iteration, or nil.
func (t *pagedTraversal) err() error {
	if t.noType {
		return nil
	}
	if err := t.tc.Err(); err != nil {
		return fmt.Errorf("exec: paged traversal of node %d: %w", t.node, err)
	}
	return nil
}

// reserve charges n bytes of a per-search structure before it grows; they are
// returned by releaseSearch. The refusal is wrapped with %w.
func (t *pagedTraversal) reserve(n int64) error {
	if err := t.mem.Grow(n); err != nil {
		return fmt.Errorf("exec: paged traversal memory: %w", err)
	}
	t.transient += n
	return nil
}

// charge reserves n elements of elem bytes in the reusable structure c; the
// refusal is wrapped with %w.
func (t *pagedTraversal) charge(c *chargedLen, n int, elem int64) error {
	if err := c.reserve(&t.mem, n, elem); err != nil {
		return fmt.Errorf("exec: paged traversal memory: %w", err)
	}
	return nil
}

// releaseSearch returns the bytes reserved for the search that has just ended.
func (t *pagedTraversal) releaseSearch() {
	if t.transient > 0 {
		t.mem.Shrink(t.transient)
		t.transient = 0
	}
}

// end returns the cursor to the kernel's pool and every reserved byte to the
// statement. The operator must drop the structures it charged; it may be
// initialised again.
func (t *pagedTraversal) end() {
	t.open = false
	t.transient = 0
	t.mem.Close()
	if t.tc != nil {
		t.tc.Close()
		t.tc = nil
	}
}
