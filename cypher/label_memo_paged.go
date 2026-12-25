package cypher

import (
	"context"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
)

// Bounds of a [nodeLabelMemo].
const (
	// labelMemoAfter is the number of tests that remember nothing: a short read tests a few
	// nodes, and pays a counter for the memo.
	labelMemoAfter = 4096
	// labelMemoChunkIDs is the number of ids of one chunk, which takes two bits for each.
	labelMemoChunkIDs = 4096
	// labelMemoMaxID is the first id that is not remembered. The memo of a statement takes 8 MiB
	// and a directory of 64 KiB at most.
	labelMemoMaxID = 1 << 25
)

// labelMemoChunk holds, for each id of its range, whether its labels were tested and whether they
// were all there.
type labelMemoChunk struct {
	tested, holds [labelMemoChunkIDs / 64]uint64
}

// nodeLabelMemo tests whether nodes carry a set of labels, each node once: a statement that
// follows many relationships comes to the same nodes again and again (rmp #4019).
//
// It remembers for one snapshot, and only for a reader that has written nothing: such a snapshot
// answers a test in the same way for ever. It is safe for concurrent use; a caller that finds it
// busy tests the node without it.
type nodeLabelMemo struct {
	ps     exec.PagedSource
	labels []string
	busy   atomic.Bool // held for the fields below
	snap   mvcc.Snapshot
	tests  int
	chunks []*labelMemoChunk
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
		m.snap, m.tests = snap, 0
		clear(m.chunks)
	}
	m.tests++
	if m.tests <= labelMemoAfter || id >= labelMemoMaxID || snap.TxID != 0 {
		return m.read(id)
	}
	c := m.chunk(id)
	word, bit := id%labelMemoChunkIDs/64, uint64(1)<<(id%64)
	if c.tested[word]&bit == 0 {
		if m.read(id) {
			c.holds[word] |= bit
		}
		c.tested[word] |= bit
	}
	return c.holds[word]&bit != 0
}

// chunk returns the chunk of id, which is below labelMemoMaxID.
func (m *nodeLabelMemo) chunk(id uint64) *labelMemoChunk {
	i := int(id / labelMemoChunkIDs)
	if i >= len(m.chunks) {
		m.chunks = append(m.chunks, make([]*labelMemoChunk, i+1-len(m.chunks))...)
	}
	if m.chunks[i] == nil {
		m.chunks[i] = new(labelMemoChunk)
	}
	return m.chunks[i]
}

// read tests node id in the store.
func (m *nodeLabelMemo) read(id uint64) bool {
	ok, err := pagedNodeMatches(context.Background(), m.ps, id, m.labels, nil)
	if err != nil {
		m.ps.PagedReadFailed(err)
		return false
	}
	return ok
}
