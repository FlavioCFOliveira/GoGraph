package server

import (
	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
)

// txStream is an open result stream of an explicit transaction that is not
// the session's active stream: the cursor, the row pre-fetched for has_more,
// the column names, and the qid RUN assigned it (rmp #3716).
//
// Several streams stay open in one transaction because the Bolt state table
// lets RUN re-enter TX_STREAMING (bolt/server-state.adoc §TX_STREAMING, the v4
// example in bolt/message.adoc §"Explicit Transaction"), and the official Go
// and Python drivers send RUN while an earlier result is still open (rmp #3709
// DECISION 6625). Every explicit-transaction statement is materialised at RUN,
// so a parked stream holds rows in memory and no snapshot.
type txStream struct {
	result  *cypher.Result
	peeked  *[]packstream.Value
	columns []string
	qid     int64
	hadRows bool  // whether a row of it was sent or discarded
	charge  int64 // what its parameters hold of the inbound budget
}

// parkActive moves the active stream into s.parked, leaving no active stream.
func (s *Session) parkActive() {
	s.parked = append(s.parked, txStream{result: s.result, peeked: s.peeked, columns: s.columns, qid: s.resultQID, hadRows: s.hadRows, charge: s.resultCharge})
	s.result, s.peeked, s.columns, s.hadRows, s.resultCharge = nil, nil, nil, false, 0
}

// selectStream makes the stream qid names the active one and reports whether
// it is open. Outside an explicit transaction the single autocommit stream is
// named only by a negative qid: its RUN SUCCESS carried no qid (#1783). Inside
// one, a negative qid names the latest stream, as -1 does in Neo4j
// (StreamingStateTransition#process), and a qid that was never assigned, or
// whose stream is finished, names nothing.
//
// The parked streams are scanned linearly: there are at most maxInFlight of
// them, and the common case — the driver pulling the latest stream — returns
// before the scan.
func (s *Session) selectStream(qid int64) bool {
	if !s.txActive {
		return qid < 0
	}
	if qid < 0 {
		qid = s.latestQID
	}
	if s.result != nil && s.resultQID == qid {
		return true
	}
	for i := range s.parked {
		if s.parked[i].qid != qid {
			continue
		}
		st := s.parked[i]
		last := len(s.parked) - 1
		s.parked[i] = s.parked[last]
		s.parked[last] = txStream{} // drop the references for the GC
		s.parked = s.parked[:last]
		if s.result != nil {
			s.parkActive()
		}
		s.result, s.peeked, s.columns, s.resultQID, s.hadRows, s.resultCharge = st.result, st.peeked, st.columns, st.qid, st.hadRows, st.charge
		return true
	}
	return false
}

// afterStreamEnd adjusts the state [StreamingTransition] computed for the
// active stream: when that stream finished but another stream of the
// transaction is still open, the connection stays in TX_STREAMING.
func (s *Session) afterStreamEnd(next State) State {
	if next == StateTxReady && len(s.parked) > 0 {
		return StateTxStreaming
	}
	return next
}

// resetTxStreams forgets the parked streams and restarts the qid sequence. It
// runs at BEGIN and whenever a transaction ends ([Session.txClosed]). It closes
// no cursor: every parked cursor is one of tx.results, which Tx.Commit and
// Tx.Rollback close. The backing array is kept for the next transaction.
func (s *Session) resetTxStreams() {
	var charge int64
	for i := range s.parked {
		charge += s.parked[i].charge
	}
	clear(s.parked)
	s.parked = s.parked[:0]
	s.nextQID = 0
	s.latestQID = -1
	s.inbound.Release(charge) // last: it can panic in the metrics backend of the host
}
