package paged

import (
	"runtime"
	"sync"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// txBuffersAccount is the memory account of the record working buffers of
// transactions (task 3522).
const txBuffersAccount = "paged.tx_buffers"

// workPool is a pool of one record working-buffer type whose buffers are
// charged to the store's memory budget (task 3522, decision D613). A buffer
// is taken for the duration of one record operation and put back at its end,
// so the buffers alive are those of the operations in progress — bounded by
// the write admission — plus the pooled ones the GC has not yet dropped.
//
// Each buffer is charged once, when it is created, and its charge is
// returned when the GC frees it (runtime.AddCleanup): the account follows
// the memory the pool really holds. When the budget refuses the charge the
// operation still runs — refusing a write for its scratch memory would turn
// saturation into failure — with an uncharged buffer that is dropped, not
// pooled, at its end; the refusal is counted by the account
// ([memtrack.Account.Refused]).
//
// Safe for concurrent use.
type workPool[T any] struct {
	pool sync.Pool
	acct *memtrack.Account // nil: uncharged
	size int64
}

// newWorkPool returns a pool charging acct size bytes per buffer.
func newWorkPool[T any](acct *memtrack.Account, size int64) *workPool[T] {
	return &workPool[T]{acct: acct, size: size}
}

// get returns a buffer and whether it is charged (and so pooled again by put).
func (p *workPool[T]) get() (*T, bool) {
	if b, ok := p.pool.Get().(*T); ok {
		return b, true
	}
	b := new(T)
	if p.acct == nil {
		return b, true
	}
	if err := p.acct.Reserve(p.size); err != nil {
		return b, false
	}
	runtime.AddCleanup(b, releaseCharge, charge{acct: p.acct, n: p.size})
	return b, true
}

// charge is the budget charge of one pooled buffer.
type charge struct {
	acct *memtrack.Account
	n    int64
}

// releaseCharge returns a freed buffer's charge; it references nothing of
// the buffer, as runtime.AddCleanup requires.
func releaseCharge(c charge) { c.acct.Release(c.n) }

// put ends the use of b, which get returned with charged.
func (p *workPool[T]) put(b *T, charged bool) {
	if charged {
		p.pool.Put(b)
	}
}

// lentVisBufs lends the version buffers of a pool to the record layer.
type lentVisBufs struct{ p *workPool[record.VisBuffer] }

func (l lentVisBufs) Lend() (*record.VisBuffer, bool)          { return l.p.get() }
func (l lentVisBufs) Return(b *record.VisBuffer, charged bool) { l.p.put(b, charged) }

// workBuffers holds the record working buffers of the graph's transactions,
// one pool per type, all charged to the txBuffersAccount account.
type workBuffers struct {
	nodeBufs   *workPool[record.NodeBuffer]
	relBufs    *workPool[record.RelBuffer]
	visBufs    *workPool[record.VisBuffer]
	nodeWrites *workPool[record.NodeWrite]
	relWrites  *workPool[record.RelWrite]
	relChanges *workPool[record.RelChange]
}

// newWorkBuffers returns the pools of the working buffers charged to acct
// (nil: uncharged). A VisBuffer is charged with the node buffer it allocates
// on its first node read.
func newWorkBuffers(acct *memtrack.Account) workBuffers {
	nodeBuf := int64(unsafe.Sizeof(record.NodeBuffer{}))
	return workBuffers{
		nodeBufs:   newWorkPool[record.NodeBuffer](acct, nodeBuf),
		relBufs:    newWorkPool[record.RelBuffer](acct, int64(unsafe.Sizeof(record.RelBuffer{}))),
		visBufs:    newWorkPool[record.VisBuffer](acct, int64(unsafe.Sizeof(record.VisBuffer{}))+nodeBuf),
		nodeWrites: newWorkPool[record.NodeWrite](acct, int64(unsafe.Sizeof(record.NodeWrite{}))),
		relWrites:  newWorkPool[record.RelWrite](acct, int64(unsafe.Sizeof(record.RelWrite{}))),
		relChanges: newWorkPool[record.RelChange](acct, int64(unsafe.Sizeof(record.RelChange{}))),
	}
}
