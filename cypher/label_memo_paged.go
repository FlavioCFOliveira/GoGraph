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
	ctx    context.Context //nolint:containedctx // the statement's, for the listing of the candidates
	labels []string
	busy   atomic.Bool // held for the fields below
	snap   mvcc.Snapshot

	few    [labelMemoFew]uint64 // an id shifted left, and the verdict in the low bit
	nFew   int
	chunks []*labelMemoChunk // used once few is full

	vain   int              // nodes read that lack a label
	wait   int              // vain reads before the next look at the candidates
	sized  bool             // wait takes the size of the label into account
	token  uint32           // of the label with the fewest nodes, once sized
	set    []*labelSetChunk // its candidates, nil for a range without any
	listed bool             // set is complete
	off    bool             // the candidates cannot be had
	mem    memtrack.Local   // the memory of set
}

// newNodeLabelMemo returns the memo of a build for labels, the same for each hop that asks for
// the same ones. labels is only read. bopts may be nil.
func newNodeLabelMemo(ps exec.PagedSource, labels []string, bopts *buildOpts) *nodeLabelMemo {
	m := &nodeLabelMemo{ps: ps, labels: labels}
	if bopts == nil {
		return m
	}
	for _, other := range bopts.labelMemos {
		if other.ps == ps && slices.Equal(other.labels, labels) {
			return other
		}
	}
	m.ctx = bopts.queryCtx
	m.mem.Bind(bopts.memStmt) // the end of the statement returns what the memo holds
	bopts.labelMemos = append(bopts.labelMemos, m)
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
	if m.listed && !m.candidate(id) {
		return false
	}
	holds := m.read(id)
	m.remember(id, holds)
	if !holds {
		m.vain++
		if !m.listed && !m.off && m.vain >= max(m.wait, labelSetAfter) {
			m.list()
		}
	}
	return holds
}

// restart forgets everything, for another snapshot.
func (m *nodeLabelMemo) restart(snap mvcc.Snapshot) {
	m.snap, m.nFew = snap, 0
	clear(m.chunks)
	m.vain, m.wait, m.sized, m.listed, m.off, m.set = 0, 0, false, false, false, nil
	m.mem.Close()
}

// known returns the verdict on node id when it was tested before.
func (m *nodeLabelMemo) known(id uint64) (holds, known bool) {
	if m.nFew < labelMemoFew {
		for _, f := range m.few[:m.nFew] {
			if f>>1 == id {
				return f&1 != 0, true
			}
		}
		return false, false
	}
	i := id / labelMemoChunkIDs
	if i >= uint64(len(m.chunks)) || m.chunks[i] == nil {
		return false, false
	}
	word, bit := id%labelMemoChunkIDs/64, uint64(1)<<(id%64)
	c := m.chunks[i]
	return c.holds[word]&bit != 0, c.tested[word]&bit != 0
}

// remember records the verdict on node id, which is below labelMemoMaxID.
func (m *nodeLabelMemo) remember(id uint64, holds bool) {
	if m.nFew < labelMemoFew {
		f := id << 1
		if holds {
			f |= 1
		}
		m.few[m.nFew] = f
		m.nFew++
		if m.nFew == labelMemoFew {
			for _, f := range m.few {
				m.mark(f>>1, f&1 != 0)
			}
		}
		return
	}
	m.mark(id, holds)
}

func (m *nodeLabelMemo) mark(id uint64, holds bool) {
	c := chunkOf(&m.chunks, id)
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
func (m *nodeLabelMemo) candidate(id uint64) bool {
	i := id / labelMemoChunkIDs
	return i < uint64(len(m.set)) && m.set[i] != nil && m.set[i][id%labelMemoChunkIDs/64]&(1<<(id%64)) != 0
}

// errLabelSetFull ends the listing of a label too large for the memory of the statement.
var errLabelSetFull = errors.New("cypher: the candidates of the label take too much memory")

// list lists the candidates once the reads in vain have cost about as much as the listing will.
// When it cannot, the memo goes on without them; a page that cannot be read fails the statement.
func (m *nodeLabelMemo) list() {
	ctx := m.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	err := m.size(ctx)
	if err == nil && m.vain < m.wait {
		return
	}
	if err == nil {
		err = nodeseam.LabelCandidates(ctx, m.ps.PagedKernel(), m.token, labelMemoMaxID, m.addCandidates)
	}
	if err == nil {
		m.listed = true
		return
	}
	m.off, m.set = true, nil
	m.mem.Close()
	if !errors.Is(err, errLabelSetFull) && ctx.Err() == nil {
		m.ps.PagedReadFailed(err)
	}
}

// size chooses the label with the fewest nodes, and sets wait by their number.
func (m *nodeLabelMemo) size(ctx context.Context) error {
	if m.sized {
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
			fewest, m.token = n, tok
		}
	}
	m.sized, m.wait = true, int(max(labelSetAfter, fewest/labelSetShare))
	return nil
}

// addCandidates adds the bits of the ids base to base+63.
func (m *nodeLabelMemo) addCandidates(base, bits uint64) error {
	if base >= labelMemoMaxID {
		return nil
	}
	i, had := int(base/labelMemoChunkIDs), len(m.set)
	if i >= had || m.set[i] == nil {
		n, most := labelMemoChunkIDs/8+8*int64(max(0, i+1-had)), int64(labelSetFree)
		if limit := m.mem.StatementLimit(); limit > 0 {
			most = limit / labelSetPart
		}
		if m.mem.Used()+n > most || !m.mem.TryGrow(n) {
			return errLabelSetFull
		}
	}
	chunkOf(&m.set, base)[base%labelMemoChunkIDs/64] |= bits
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
