package paged

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Synthetic node-key values in per-writer blocks (sprint 382 decision D599).
//
// The Cypher engine used them until rmp #4246, and stores no key for the nodes it creates since
// (docs/design-derived-node-keys.md). It gave every node a CREATE or MERGE made a hidden key
// "__cx_<hex>" from the graph's key sequence (graph/value.KeySequence). Drawn
// one value at a time from the shared sequence, the keys of concurrent
// writers are consecutive, so every insert lands in, and every lookup reads,
// the rightmost leaf of the user-key tree, and the writers queue on its
// exclusive latch (task 3484 FINDING 5460). Each undo stream instead owns a
// block of record.SynthKeyBlock consecutive values taken from the sequence
// with one atomic add, and hands them out in order: the hexadecimal key puts
// the block's high digits first, so concurrent writers — which hold distinct
// streams — insert into distinct key ranges, hence distinct leaves once the
// tree has split them apart.
//
// The block belongs to the stream, not to the transaction: a stream is held by
// one transaction at a time, and the next transaction to hold it continues
// the block, so one sequence add serves SynthKeyBlock keys whatever the
// transaction sizes. Values stay unique (blocks are disjoint ranges of the
// sequence) and are never reused: a value is written only after the durable
// high-water covers it (record.SynthKeyCounter.Reserve), and a reopen starts
// the sequence at the high-water, so the unused rest of every block is
// skipped, never handed out again.

// synthBlock is the unused rest [next, end) of one stream's block; next ==
// end when it is exhausted. Only the transaction holding the stream reads or
// writes it; the stream's hand-over orders consecutive holders.
type synthBlock struct {
	next, end uint64
}

// NextSynthKeyValue returns the next synthetic node-key value of the
// transaction's undo stream block, taking a new block of
// record.SynthKeyBlock values from seq when the block is exhausted. It makes
// the transaction a writer first (a key is minted only to be written). The
// caller writes the key only after the store's synthetic-key high-water covers
// the value (Graph.SynthKeys().Reserve). It fails with the errors of the
// transaction's first write.
func (t *Tx[N, W]) NextSynthKeyValue(ctx context.Context, seq *value.KeySequence) (_ uint64, err error) {
	defer t.endWrite(&err)
	if t.done.Load() {
		return 0, ErrTxDone
	}
	if t.utx == nil {
		if err := t.ensureWriter(ctx); err != nil {
			return 0, err
		}
	}
	b := &t.g.synthBlocks[t.utx.Stream()]
	if b.next == b.end {
		end := seq.Add(record.SynthKeyBlock) + 1
		b.next, b.end = end-record.SynthKeyBlock, end
	}
	v := b.next
	b.next++
	return v, nil
}
