package mvcc

// topo_commit.go — the publish-ordered topology version (rmp #3167).
//
// # What it is for
//
// A structure derived from a snapshot's topology — the Cypher engine's
// forward/reverse CSR pair — is a pure function of the set of topology-changing
// commits at or below the reader's start instant. Two readers at different
// instants S1 and S2 therefore need the same structure exactly when no
// topology-changing commit has a timestamp in (min(S1,S2), max(S1,S2)].
//
// [Clock.TopologyCommitTS] answers that question conservatively. It returns M,
// the largest timestamp ever recorded by [Clock.NoteTopologyCommit]. When
// M <= min(S1,S2), no recorded topology commit lies in the interval, and — by
// the ordering contract below — no unrecorded one can be visible to either
// reader.
//
// # Why the eager topology epoch cannot answer it
//
// The graph's topology epoch moves when a write is APPLIED, which precedes its
// publication. A reader that starts between the two builds a structure without
// the arc and samples the already-moved epoch, so a later reader at the same
// epoch, for whom the commit has published, would be handed a structure missing
// a committed arc. M is ordered by PUBLICATION instead.
//
// # The ordering contract
//
// A committer whose transaction changed topology calls NoteTopologyCommit(ts)
// after its timestamp is allocated and BEFORE its record is marked ready or
// published. A record that is not ready is never published by a helper
// ([Clock.AllocateFor]), so the note happens-before the frontier passes ts, and
// therefore before any reader can start at an instant that includes the commit.
// A reader that reads M after drawing its start instant S thus sees M >= ts for
// every recorded topology commit ts <= S. Go's atomics are sequentially
// consistent, which is what makes "before" a total order here.
//
// Over-recording is always sound: it only makes a derived structure be rebuilt
// when it could have been reused. That is why an untransacted write records
// unconditionally ([WriteStamp.UntransactedStamp]).

// NoteTopologyCommit records that the commit at ts changed the graph's
// topology. It raises [Clock.TopologyCommitTS] to at least ts and never lowers
// it.
//
// The caller MUST call it before ts can become visible: before marking the
// record ready and before publishing it. See the file comment.
//
// Safe for concurrent use.
func (c *Clock) NoteTopologyCommit(ts uint64) {
	for {
		cur := c.topo.Load()
		if cur >= ts || c.topo.CompareAndSwap(cur, ts) {
			return
		}
	}
}

// TopologyCommitTS returns the largest commit timestamp recorded by
// [Clock.NoteTopologyCommit], or zero when none has been. It is monotonic.
//
// A reader holding start instant S that reads it after drawing S may rely on
// this: every topology-changing commit with a timestamp at or below S has a
// timestamp at or below the returned value.
//
// Safe for concurrent use: it is one atomic load.
func (c *Clock) TopologyCommitTS() uint64 { return c.topo.Load() }
