package cypher

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/nodeseam"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// label_memo_paged.go — the label test of the node at the far end of a relationship.
//
// The labels lie in the body of the node, so each test costs a read of the node. Two things
// save it:
//
//   - the memo: a statement that follows many relationships comes to the same nodes again and
//     again, so each node is tested once (rmp #4019);
//   - the candidates (rmp #4146): the token index holds, for each label, a set of bits with
//     every node that carries the label at any live snapshot, and some that do not. A node
//     without its bit lacks the label, and that is known without a read of it. The entries
//     carry no version, so a node with its bit is still read, once. To list the candidates
//     reads pages of the index and no node, so this never reads more nodes than the memo.
//
// Both hold for one snapshot, and only for a reader that has written nothing: such a snapshot
// answers a test in the same way for ever. The rollback or the purge that clears a bit waits
// for the readers that may need it, as it does for a scan of the label.

// Bounds of a [nodeLabelMemo].
const (
	// labelMemoFew is the number of nodes remembered in the memo itself: a short read tests a
	// few nodes and allocates nothing for them.
	labelMemoFew = 16
	// labelMemoSlots is the size of the table of verdicts, a power of two. The nodes of a read of
	// middle size lie far apart, and a chunk for each would take more memory than all the rest of
	// the statement; a larger read has many nodes in a chunk, which costs less than a hash.
	labelMemoSlots = 64
	// labelMemoChunkIDs is the number of ids of one chunk, which takes two bits for each.
	labelMemoChunkIDs = 1024
	// labelMemoMaxID is the first id that is not remembered. The memo of a statement takes 8 MiB
	// and a directory of 256 KiB at most, and its candidates half of that.
	labelMemoMaxID = 1 << 25

	// labelSetAfter is the smallest number of nodes read in vain, which lacked a label, before
	// the candidates are listed, and labelSetShare the nodes of the label for each of them: an
	// entry of the index stands for one node or more and costs a small part of a read.
	labelSetAfter = 16
	labelSetShare = 16
	// labelSetUnsized is the number for a label whose nodes the store does not count for the
	// snapshot.
	labelSetUnsized = 4096
	// labelSetFree is the memory of the candidates of a statement without a limit of its own,
	// and labelSetPart the part of that limit that they take at most: the set is optional, and
	// so small that the operators of the statement do not miss it.
	labelSetFree = 256 << 10
	labelSetPart = 64
)

// labelMemoChunk holds, for each id of its range, whether its labels were tested and whether they
// were all there.
type labelMemoChunk struct {
	tested, holds [labelMemoChunkIDs / 64]uint64
}

// labelSetChunk holds the bits of the candidates of its range.
type labelSetChunk [labelMemoChunkIDs / 64]uint64

// nodeLabelMemo tests whether nodes carry a set of labels. It is safe for concurrent use; a
// caller that finds it busy tests the node without it.
type nodeLabelMemo struct {
	ps     exec.PagedSource
	labels []string
	bopts  *buildOpts     // of the build, or nil: the context and the account of the statement
	next   *nodeLabelMemo // [buildOpts.labelMemos]
	snap   mvcc.Snapshot
	more   *labelMemoMore       // nil until few is full
	few    [labelMemoFew]uint32 // an id shifted left, and the verdict in the low bit
	nFew   uint8
	busy   atomic.Bool // held for the fields above but the first four
}

// labelMemoMore is what a memo keeps once it has tested more than a few nodes.
type labelMemoMore struct {
	// table holds the verdicts by the hash of the id, four bytes for each. When it is half full it
	// gives way to chunks.
	table  []uint32 // 0 for a free slot, else the id shifted left by two, the verdict and a one
	used   int
	at     int // the free slot of the node that known did not find
	chunks []*labelMemoChunk
	vain   int              // nodes read that lack a label
	wait   int              // vain reads before the next look at the candidates
	set    []*labelSetChunk // the candidates, nil for a range without any
	mem    memtrack.Local   // the memory of set
	token  uint32           // of the label with the fewest nodes, once sized
	sized  bool             // wait takes the size of the label into account
	listed bool             // set is complete
	off    bool             // the candidates cannot be had
}

// newNodeLabelMemo returns the memo of a build for labels, the same for each hop that asks for
// the same ones. labels is only read. bopts may be nil.
func newNodeLabelMemo(ps exec.PagedSource, labels []string, bopts *buildOpts) *nodeLabelMemo {
	m := &nodeLabelMemo{ps: ps, labels: labels, bopts: bopts}
	if bopts == nil {
		return m
	}
	for other := bopts.labelMemos; other != nil; other = other.next {
		if other.ps == ps && slices.Equal(other.labels, labels) {
			return other
		}
	}
	m.next, bopts.labelMemos = bopts.labelMemos, m
	return m
}

// holds reports whether node id exists and carries every label. A read failure is recorded on the
// view, which fails the statement, and rejects the node.
func (m *nodeLabelMemo) holds(id uint64) bool {
	if !m.busy.CompareAndSwap(false, true) {
		return m.read(id)
	}
	defer m.busy.Store(false)
	snap := m.ps.PagedSnapshot()
	if snap != m.snap {
		m.restart(snap)
	}
	if id >= labelMemoMaxID || snap.TxID != 0 {
		return m.read(id)
	}
	if holds, known := m.known(id); known {
		return holds
	}
	if o := m.more; o != nil && o.listed && !o.candidate(id) {
		return false
	}
	holds := m.read(id)
	m.remember(id, holds)
	if o := m.more; o != nil && !holds {
		o.vain++
		if !o.listed && !o.off && o.vain >= max(o.wait, labelSetAfter) {
			m.list()
		}
	}
	return holds
}

// restart forgets everything, for another snapshot.
func (m *nodeLabelMemo) restart(snap mvcc.Snapshot) {
	m.snap, m.nFew = snap, 0
	if m.more != nil {
		m.more.mem.Close()
		m.more = nil
	}
}

// known returns the verdict on node id when it was tested before.
func (m *nodeLabelMemo) known(id uint64) (holds, known bool) {
	if m.more == nil {
		for _, f := range m.few[:m.nFew] {
			if uint64(f>>1) == id {
				return f&1 != 0, true
			}
		}
		return false, false
	}
	return m.more.known(id)
}

// known is [nodeLabelMemo.known] for the nodes that o remembers.
func (o *labelMemoMore) known(id uint64) (holds, known bool) {
	if o.chunks == nil {
		o.at = o.slot(id)
		v := o.table[o.at]
		return v&2 != 0, v != 0
	}
	i := id / labelMemoChunkIDs
	if i >= uint64(len(o.chunks)) || o.chunks[i] == nil {
		return false, false
	}
	word, bit := id%labelMemoChunkIDs/64, uint64(1)<<(id%64)
	c := o.chunks[i]
	return c.holds[word]&bit != 0, c.tested[word]&bit != 0
}

// slot returns the slot of node id in the table, or the free one where it belongs.
func (o *labelMemoMore) slot(id uint64) int {
	mask := len(o.table) - 1
	for i := int(uint32(id)*2654435769>>16) & mask; ; i = (i + 1) & mask {
		if v := o.table[i]; v == 0 || uint64(v>>2) == id {
			return i
		}
	}
}

// remember records the verdict on node id, which is below labelMemoMaxID.
func (m *nodeLabelMemo) remember(id uint64, holds bool) {
	if m.more != nil {
		m.more.mark(id, holds, m.more.at)
		return
	}
	f := uint32(id) << 1
	if holds {
		f |= 1
	}
	m.few[m.nFew] = f
	m.nFew++
	if m.nFew < labelMemoFew {
		return
	}
	m.more = &labelMemoMore{table: make([]uint32, labelMemoSlots)}
	if m.bopts != nil {
		m.more.mem.Bind(m.bopts.memStmt) // the end of the statement returns what the memo holds
	}
	for i, f := range m.few {
		id := uint64(f >> 1)
		m.more.mark(id, f&1 != 0, m.more.slot(id))
		if f&1 == 0 && i < labelMemoFew-1 { // the caller counts the last one
			m.more.vain++
		}
	}
}

// mark records the verdict on node id, which o does not know yet, in its free slot at while o has
// a table.
func (o *labelMemoMore) mark(id uint64, holds bool, at int) {
	if o.chunks == nil && 2*o.used < len(o.table) {
		v := uint32(id)<<2 | 1
		if holds {
			v |= 2
		}
		o.table[at] = v
		o.used++
		return
	}
	if o.chunks == nil {
		old := o.table
		o.table, o.chunks = nil, make([]*labelMemoChunk, 0, 16)
		for _, v := range old {
			if v != 0 {
				o.mark(uint64(v>>2), v&2 != 0, 0)
			}
		}
	}
	c := chunkOf(&o.chunks, id)
	word, bit := id%labelMemoChunkIDs/64, uint64(1)<<(id%64)
	c.tested[word] |= bit
	if holds {
		c.holds[word] |= bit
	}
}

// chunkOf returns the chunk of id in dir, which it makes when it is not there.
func chunkOf[C any](dir *[]*C, id uint64) *C {
	i := int(id / labelMemoChunkIDs)
	if i >= len(*dir) {
		*dir = append(*dir, make([]*C, i+1-len(*dir))...)
	}
	if (*dir)[i] == nil {
		(*dir)[i] = new(C)
	}
	return (*dir)[i]
}

// candidate reports whether node id may carry the listed label.
func (o *labelMemoMore) candidate(id uint64) bool {
	i := id / labelMemoChunkIDs
	return i < uint64(len(o.set)) && o.set[i] != nil && o.set[i][id%labelMemoChunkIDs/64]&(1<<(id%64)) != 0
}

// errLabelSetFull ends the listing of a label too large for the memory of the statement.
var errLabelSetFull = errors.New("cypher: the candidates of the label take too much memory")

// list lists the candidates once the reads in vain have cost about as much as the listing will.
// When it cannot, the memo goes on without them; a page that cannot be read fails the statement.
func (m *nodeLabelMemo) list() {
	ctx, o := context.Background(), m.more
	if m.bopts != nil && m.bopts.queryCtx != nil {
		ctx = m.bopts.queryCtx
	}
	err := m.size(ctx)
	if err == nil && o.vain < o.wait {
		return
	}
	if err == nil {
		err = nodeseam.LabelCandidates(ctx, m.ps.PagedKernel(), o.token, labelMemoMaxID, o.addCandidates)
	}
	if err == nil {
		o.listed = true
		return
	}
	o.off, o.set = true, nil
	o.mem.Close()
	if !errors.Is(err, errLabelSetFull) && ctx.Err() == nil {
		m.ps.PagedReadFailed(err)
	}
}

// size chooses the label with the fewest nodes, and sets wait by their number.
func (m *nodeLabelMemo) size(ctx context.Context) error {
	o := m.more
	if o.sized {
		return nil
	}
	fewest := int64(-1)
	for _, name := range m.labels {
		tok, ok, err := m.ps.PagedTokens().Lookup(ctx, record.TokenLabel, name)
		if err != nil {
			return err
		}
		if !ok {
			continue // the test of a node reads nothing then
		}
		n, exact, err := readNodeCount(ctx, m.ps, name)
		if err != nil {
			return err
		}
		if !exact {
			n = labelSetUnsized * labelSetShare
		}
		if fewest < 0 || n < fewest {
			fewest, o.token = n, tok
		}
	}
	o.sized, o.wait = true, int(max(labelSetAfter, fewest/labelSetShare))
	return nil
}

// addCandidates adds the bits of the ids base to base+63.
func (o *labelMemoMore) addCandidates(base, bits uint64) error {
	if base >= labelMemoMaxID {
		return nil
	}
	i, had := int(base/labelMemoChunkIDs), len(o.set)
	if i >= had || o.set[i] == nil {
		n, most := labelMemoChunkIDs/8+8*int64(max(0, i+1-had)), int64(labelSetFree)
		if limit := o.mem.StatementLimit(); limit > 0 {
			most = limit / labelSetPart
		}
		if o.mem.Used()+n > most || !o.mem.TryGrow(n) {
			return errLabelSetFull
		}
	}
	chunkOf(&o.set, base)[base%labelMemoChunkIDs/64] |= bits
	return nil
}

// read tests node id in the store.
func (m *nodeLabelMemo) read(id uint64) bool {
	ctx := pagedReadContext(m.ps)
	var room [labelTokenRoom]uint32
	toks, known, err := pagedLabelTokens(ctx, m.ps, m.labels, room[:0])
	holds := false
	if err == nil && known {
		pagedReader(m.ps).countRead(readNodeLabels)
		holds, err = pagedNodeHolds(ctx, m.ps, id, toks, nil)
	}
	if err != nil {
		m.ps.PagedReadFailed(err)
		return false
	}
	return holds
}
