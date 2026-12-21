package sim

// simCommitCounters returns the two observables of the Bolt refusal oracles on
// the paged store (sprint 382 decision D569): the write transactions the store
// published a commit for (mvcc.WriteCounts.Commits) and the MVCC clock's read
// timestamp.
//
// The read timestamp advances on a published commit AND once per writer
// rollback: undo.RollbackPool.end calls mvcc.Clock.Tick after the rollback's
// END so that its ABORTED commit-status entry becomes reclaimable
// (docs/isolation-design.md §4 "Abandoned timestamps", §8 step 3). A rolled-back
// transaction that made no write (a read-only one) does not tick. An oracle that
// reads the clock for a refused or doomed writer therefore pairs it with
// [simAbortCount]: every tick not matched by a recorded rollback is an
// allocation the transaction must not have made.
//
// The write-ahead log is deliberately NOT the observable: the paged engine
// logs a transaction's uncommitted changes as it makes them (steal, D1a) and
// its rollback writes compensation records, so the log grows for a transaction
// that never commits. What must not happen is a published commit, a timestamp
// not accounted for by a rollback, or data visible afterwards — the last is
// each scenario's ghost census.
func simCommitCounters(st *SimStore) (commits, readTS uint64) {
	if st == nil || st.Paged() == nil {
		return 0, 0
	}
	return st.Paged().WriteCounts().Commits, st.ClockNow()
}

// simAbortCount returns the write transactions the store rolled back
// (mvcc.WriteCounts.Aborts). The paged engine records one abort per writer
// rollback, in the same rollback that ticks the MVCC clock, before the
// rollback returns ([simCommitCounters]).
func simAbortCount(st *SimStore) uint64 {
	if st == nil || st.Paged() == nil {
		return 0
	}
	return st.Paged().WriteCounts().Aborts
}
