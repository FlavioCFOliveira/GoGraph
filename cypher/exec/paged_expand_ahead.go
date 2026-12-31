package exec

// paged_expand_ahead.go — the read-ahead of the far nodes of [PagedExpand] (rmp #4228).
//
// The relationships of a source name the far nodes in ascending id order, which is the order of
// their pages, and the operators above read these nodes one row at a time. When the store does not
// fit in the page cache, each of them waited for its page alone. The operator then takes the
// relationships from the cursor some rows before it emits them, and hints the pages of their far
// nodes ([readahead.Nodes]).
//
// It does so only for nodes that are read. The operator does not know whether anything above it
// reads the far node (a count of relationships does not), so it watches: when far nodes whose
// pages were absent as it gave them away have their pages by the time it is asked for more, the
// nodes are read. A LIMIT above bounds the work, because the relationships taken in advance and
// the pages hinted grow only with the rows that were asked for.
//
// Nothing of this runs while the store fits in the cache, or when the far node is bound already
// (expand-into).

import (
	"github.com/FlavioCFOliveira/GoGraph/internal/readahead"
	"github.com/FlavioCFOliveira/GoGraph/internal/readseam"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// kernelAhead returns the read-ahead of the store of a kernel, or nil.
var kernelAhead = readseam.Func[func(*kernel.Kernel) *readahead.Source](readseam.KernelSource)

const (
	// farFirstPull is the number of relationships taken in advance at first.
	farFirstPull = 16
	// farCutRows is the number of rows of a chunk after which a fill may end early, so that
	// the consumer reads the far nodes of the rows it has, and farCuts the number of such
	// chunks for a consumer that is not known to read them.
	farCutRows = 32
	farCuts    = 4
	// farReadyRows is the least number of rows of a chunk that ends where the hints end.
	farReadyRows = 8
)

// hopRel is one relationship of the traversal.
type hopRel struct {
	rel, other uint64
	in         bool // the source node is its target
}

// expandFar holds the relationships that [PagedExpand] took from its cursor in advance. Those in
// the queue of nodes are at their positions in rels, modulo its length.
type expandFar struct {
	nodes readahead.Nodes
	rels  *[readahead.Cap]hopRel
	pull  int
	cuts  int
	ended bool // the cursor has given its last relationship of this source
}

func newExpandFar(src *readahead.Source) *expandFar {
	return &expandFar{nodes: src.Nodes(nil), pull: farFirstPull}
}

// step moves to the next relationship of the current source, [PagedExpand.cur], and reports
// whether there is one. After the last one, and on an error, the cursor says why.
func (op *PagedExpand) step() bool {
	if op.far != nil {
		return op.stepFar(op.far)
	}
	return op.stepCursor()
}

func (op *PagedExpand) stepCursor() bool {
	if !op.tc.Next() {
		return false
	}
	op.cur = hopRel{rel: op.tc.RelID(), other: op.tc.Other(), in: op.tc.Dir() == record.DirIn}
	return true
}

func (op *PagedExpand) stepFar(f *expandFar) bool {
	if f.nodes.Active() && !f.ended && f.nodes.Len() <= f.pull/2 {
		op.pullFar(f)
	}
	if f.nodes.Len() > 0 {
		op.cur = f.rels[f.nodes.Head()%readahead.Cap]
		f.nodes.Pop()
		return true
	}
	if f.ended || !op.stepCursor() {
		return false
	}
	f.nodes.Watch(op.cur.other)
	return true
}

// pullFar takes relationships from the cursor until pull of them wait, and doubles pull.
func (op *PagedExpand) pullFar(f *expandFar) {
	if f.rels == nil {
		f.rels = new([readahead.Cap]hopRel)
	}
	for f.nodes.Len() < f.pull {
		if !op.stepCursor() {
			f.ended = true
			break
		}
		f.rels[f.nodes.Tail()%readahead.Cap] = op.cur
		f.nodes.Push(op.cur.other)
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
