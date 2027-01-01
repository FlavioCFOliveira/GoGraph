package exec

// paged_expand_ahead.go — the read-ahead of the far nodes of [PagedExpand] (rmp #4228).
//
// The relationships of a source name the far nodes in ascending id order, which is the order of
// their pages, and the operators above read these nodes one row at a time. When the store does not
// fit in the page cache, each of them waited for its page alone. The operator then takes the
// relationships from the cursor some rows before it emits them, and reads the pages of their far
// nodes, neighbours together ([readahead.Nodes]).
//
// It does so only for nodes that are read. The operator does not know whether anything above it
// reads the far node (a count of relationships does not), so it watches: when far nodes whose
// pages were absent as it gave them away have their pages by the time it is asked for more, the
// nodes are read. A LIMIT above bounds the work, because the relationships taken in advance and
// the pages read grow only with the rows that were asked for.
//
// Nothing of this runs while the store fits in the cache, or when the far node is bound already
// (expand-into): an expansion looks once in farEvery relationships whether the cache has become
// full, and has no other part in it until then.

import (
	"github.com/FlavioCFOliveira/GoGraph/internal/readahead"
	"github.com/FlavioCFOliveira/GoGraph/internal/readseam"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// kernelAhead returns the read-ahead of the store of a kernel, or nil.
var kernelAhead = readseam.Func[func(*kernel.Kernel) *readahead.Source](readseam.KernelSource)

const (
	// farEvery is the number of relationships, a power of two, between two looks at the cache.
	farEvery = 32
	// farFirstPull is the number of relationships taken in advance at first.
	farFirstPull = 16
	// farCutRows is the number of rows of a chunk after which a fill may end early, so that
	// the consumer reads the far nodes of the rows it has, and farCuts the number of such
	// chunks for a consumer that is not known to read them.
	farCutRows = 32
	farCuts    = 4
	// farReadyRows is the least number of rows of a chunk that ends where the pages read end.
	farReadyRows = 8
)

// expandFar holds the relationships that [PagedExpand] took from its cursor in advance, in the
// queue of nodes. The value of each is its id, shifted left by one, and 1 when the source node is
// its target.
type expandFar struct {
	nodes readahead.Nodes
	pull  int
	cuts  int
	ended bool // the cursor has given its last relationship of this source
}

// startFar makes the read-ahead once the page cache is full.
func (op *PagedExpand) startFar() {
	if op.intoCol >= 0 {
		return
	}
	if src := kernelAhead(op.src.PagedKernel()); src.Crowded() {
		op.far = &expandFar{nodes: src.Nodes(nil), pull: farFirstPull}
	}
}

// step moves to the next relationship of the current source and reports whether there is one.
// After the last one, and on an error, the cursor says why.
func (op *PagedExpand) step() (rel, other uint64, in, ok bool) {
	if f := op.far; f != nil {
		return op.stepFar(f)
	}
	if !op.tc.Next() {
		return 0, 0, false, false
	}
	if op.slots&(farEvery-1) == farEvery-1 {
		op.startFar()
	}
	return op.tc.RelID(), op.tc.Other(), op.tc.Dir() == record.DirIn, true
}

func (op *PagedExpand) stepFar(f *expandFar) (rel, other uint64, in, ok bool) {
	if op.dstAdmit != nil {
		f.nodes.Given() // it has tested the far nodes up to here
	}
	if f.nodes.Active() && !f.ended && f.nodes.Len() <= f.pull/2 {
		op.pullFar(f)
	}
	if f.nodes.Len() > 0 {
		id, v := f.nodes.Pop(op.ctx)
		return v >> 1, id, v&1 != 0, true
	}
	if f.ended || !op.tc.Next() {
		return 0, 0, false, false
	}
	other = op.tc.Other()
	f.nodes.Watch(other)
	return op.tc.RelID(), other, op.tc.Dir() == record.DirIn, true
}

// pullFar takes relationships from the cursor until pull of them wait, and doubles pull.
func (op *PagedExpand) pullFar(f *expandFar) {
	for f.nodes.Len() < f.pull {
		if !op.tc.Next() {
			f.ended = true
			break
		}
		v := op.tc.RelID() << 1 // an id is below 2^48
		if op.tc.Dir() == record.DirIn {
			v |= 1
		}
		f.nodes.Push(op.tc.Other(), v)
	}
	f.pull = min(2*f.pull, readahead.Cap)
}

// cut reports whether a chunk ends after its row n, before it is full: its consumer reads the far
// nodes only when it has the chunk, so a chunk goes no further than the pages that were looked
// at, and one of the first ends early to find out whether they are read at all.
func (f *expandFar) cut(n int) bool {
	if f.nodes.Active() {
		f.cuts = 0
		return n >= farReadyRows && !f.nodes.Ready()
	}
	if n < farCutRows || !f.nodes.Watching() {
		return false
	}
	f.cuts++
	if f.cuts > farCuts {
		f.nodes.Disable()
		return false
	}
	return true
}

// endFar drops the read-ahead and what it holds.
func (op *PagedExpand) endFar() {
	if op.far != nil {
		op.far.nodes.Close()
		op.far = nil
	}
}
