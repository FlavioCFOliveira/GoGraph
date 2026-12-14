package sim

// simCommitCounters returns the two observables of the Bolt refusal oracles on
// the paged store (sprint 382 decision D569): the write transactions the store
// published a commit for (mvcc.WriteCounts.Commits) and the MVCC clock's read
// timestamp, which advances only when a commit is published.
//
// A refused, doomed, abandoned or terminated transaction must move neither.
// The write-ahead log is deliberately NOT the observable: the paged engine
// logs a transaction's uncommitted changes as it makes them (steal, D1a) and
// its rollback writes compensation records, so the log grows for a transaction
// that never commits. What must not happen is a published commit, an advanced
// timestamp, or data visible afterwards — the last is each scenario's ghost
// census.
func simCommitCounters(st *SimStore) (commits, readTS uint64) {
	if st == nil || st.Paged() == nil {
		return 0, 0
	}
	return st.Paged().WriteCounts().Commits, st.ClockNow()
}
