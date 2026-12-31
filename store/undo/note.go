package undo

import (
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
)

// note.go — what a transaction hands to purge when it ends (rmp #4221).
//
// # Why
//
// Purge needs of each ended transaction where its undo begins and ends, how it ended, and whether it
// left work. It took all of that from the undo page, by a copy of the header for each transaction,
// from the page that the next transaction of the stream was writing to. The transaction knew it.
//
// # How
//
// So it writes a note into the list of its stream, in memory. Purge takes the notes in order, forgets a
// whole run of transactions that left no work, and moves the head of the stream once for all of them
// ([Purger.logHeads]). For a transaction that left work it reads the records as before.
//
// The list is a ring of noteRing notes. It cannot overflow: the commit-status table has as many
// entries for a stream, a transaction holds one from its begin until purge forgets it, and purge has taken
// its note by then ([Purger.purgeHead]). The ring is made when the first transaction of the stream
// ends, so a stream that nobody uses has none. When the memory budget refuses it, the stream has
// no notes for as long as the store is open, and purge reads its pages.
//
// Notes are for speed alone. They say nothing that the undo pages do not say, and nothing of
// them is written: after a crash purge finds everything from the pages, as it does for the
// transactions of any earlier process ([Purger.refresh]).
//
// # Order
//
// The holder of the stream writes the note and then raises stream.noted; purge reads noted and then the
// note. The note is there before the stream is marked as ended, and before the commit is published. So
// purge that finds no note for a stream, all of whose earlier transactions it has taken, knows that
// nothing has ended there, or that a mark is still to come which brings it back.

// noteRing is the number of notes of a stream: one for each of its commit-status entries.
const noteRing = mvcc.CommitRingSlots

// txNote is what purge needs of an ended transaction.
type txNote struct {
	txid     uint64
	commitTS uint64 // 0 for one that was rolled back
	hdr      Ptr    // its TXHDR
	// end is the end of its undo, on the page with sequence endSeq, for a committed transaction
	// without purge work. 0 otherwise: the walk of its records finds it.
	end    Ptr
	endSeq uint64
	state  TxState
	flags  uint8 // the txFlags of its TXHDR
}

// txNotes are the notes of one stream.
type txNotes [noteRing]txNote

// noteBytes is the RAM of a txNotes.
const noteBytes = noteRing * 48

// noteEnd writes the note of a transaction whose COMMIT or END is logged. The transaction holds its
// stream.
func (tx *Tx) noteEnd(state TxState, commitTS uint64, flags uint8) {
	s, st := tx.s, tx.st
	if st.unnoted.Load() {
		return
	}
	if st.notes == nil {
		if s.acct != nil {
			if err := s.acct.Reserve(noteBytes); err != nil {
				st.unnoted.Store(true) // purge reads the pages: nothing else depends on it
				return
			}
			s.noteBytes.Add(noteBytes)
		}
		st.notes = new(txNotes)
	}
	n := txNote{txid: tx.txid, commitTS: commitTS, hdr: tx.txHdr, state: state, flags: flags}
	if state == TxCommitted && flags&TxFlagHasPurgeWork == 0 {
		n.end, n.endSeq = MakePtr(st.tailPage, st.lower), st.tailSeq
	}
	at := st.noted.Load() // only the holder of the stream raises it
	st.notes[at%noteRing] = n
	st.noted.Store(at + 1)
}

// nextNote returns the oldest note of stream i that purge has not taken, or nil.
func (p *Purger) nextNote(i int) *txNote {
	st := &p.s.streams[i]
	if n := p.streams[i].notes; n < st.noted.Load() {
		return &st.notes[n%noteRing]
	}
	return nil
}

// refreshNoted is [Purger.refresh] for a stream whose transactions from the head on have all ended, or will
// end, in this process, so that each has a note. It copies no page.
func (p *Purger) refreshNoted(i int) error {
	ps := &p.streams[i]
	if f := p.loadFault.Load(); f != nil {
		if err := (*f)(ps.head.Page()); err != nil {
			return err
		}
	}
	// Otherwise the transaction at the head is known, and it is not purged, or its advance is not logged.
	if ps.tx == 0 || !ps.done && ps.state == TxActive {
		n := p.nextNote(i)
		if n == nil {
			return nil
		}
		// The transaction begins at the head, or on the page after it, which was linked for it.
		if n.hdr != ps.head && n.hdr.Offset() != PageHeaderBytes {
			return p.s.fail(corruptPtr(n.hdr, fmt.Sprintf("transaction after the head %#x of stream %d does not begin there", uint64(ps.head), i)))
		}
		ps.notes++ // taken: purge reads the copy from here on
		ps.tx, ps.txid, ps.state, ps.commitTS, ps.txFlags = n.hdr, n.txid, n.state, n.commitTS, n.flags
		ps.end, ps.endSeq = n.end, n.endSeq
		ps.walk, ps.done, ps.handed, ps.deferPage, ps.deferSeq = 0, false, false, 0, 0
	}
	return p.file(i)
}

// passNote drops the note of the transaction at the head of stream i when purge learned of the
// transaction from its page. Purge calls it before it forgets the transaction: afterwards the place of the
// note may be written again.
func (p *Purger) passNote(i int) {
	if n := p.nextNote(i); n != nil && n.txid == p.streams[i].txid {
		p.streams[i].notes++
	}
}
