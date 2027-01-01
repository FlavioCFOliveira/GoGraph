package paged

import (
	"cmp"
	"errors"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// groupcommit.go — the publication of the commits of one fsync round (rmp #4250,
// docs/design-group-publication.md).
//
// Commits that share an fsync are published by the leader of the round, in the order of their timestamps:
// each is entered in the commit-status table and the count store, and then the frontier moves once over
// all of them. A follower sleeps once, and finds its commit visible. Published one by one, each
// follower woke for the fsync and most slept again until the lower commits had been published.
//
// What a transaction does behind its publication (it gives back its stream, wakes the writers that wait for
// it, applies its schema changes) stays with its owner. A transaction with schema changes also publishes
// itself, because it changes the registries just before.

// maxGroupDeltas is the largest number of count deltas of a commit that the leader of its round publishes. The
// followers and the next leader wait for the whole publication, and a commit can change half a million counters
// (count.MaxTxDeltas). The owner of one with more enters them itself, beside the others.
const maxGroupDeltas = 64

// errHalfPublished is the cause of the stop when the leader of a round panicked inside the publication of
// one commit.
var errHalfPublished = errors.New("paged: panic while the commit was published")

// How far the publication of a commit has come.
const (
	unpublished   uint8 = iota
	entering            // in the commit-status table and the count store, or a part of it
	entered             // in both; the frontier has not been told
	announced           // the clock knows that it has finished
	refusedCommit       // the commit-status table refused it (commitMember.err)
)

// commitMember is the commit of a transaction as the leader of its fsync round sees it
// ([wal.GroupMember]). The owner fills it in before it waits for the fsync; the leader has it until the
// owner wakes. It is not safe for concurrent use otherwise.
type commitMember struct {
	c        *Components
	info     *mvcc.CommitInfo
	deltas   *count.TxDeltas
	err      error
	infos    []*mvcc.CommitInfo // working memory of PublishGroup
	txid, ts uint64
	reshaped bool // Tx.reshaped
	state    uint8
}

// enter notes the durable commit in the commit-status table, in the count store and, when it changes the
// topology, in the clock. No snapshot
// shows it before the frontier has reached its timestamp.
func (m *commitMember) enter() {
	m.state = entering
	if m.err = m.c.Status.Commit(m.txid, m.ts); m.err != nil {
		m.state = refusedCommit
		return
	}
	if m.reshaped {
		// Before the frontier can reach it: a reader that sees the commit must find it noted (mvcc, topo_commit.go).
		m.c.Clock.NoteTopologyCommit(m.ts)
	}
	m.c.Counts.Apply(mvcc.TxIDStream(m.txid), m.ts, m.deltas)
	m.state = entered
}

// PublishGroup implements [wal.GroupMember]. A commit that the commit-status table refuses is left out:
// its owner stops the store, and the others stand.
func (m *commitMember) PublishGroup(members []wal.GroupMember) {
	slices.SortFunc(members, func(a, b wal.GroupMember) int { return cmp.Compare(member(a).ts, member(b).ts) })
	defer func() {
		clear(m.infos)
		m.infos = m.infos[:0]
	}()
	for _, x := range members {
		o := member(x)
		o.enter()
		if o.state == entered {
			m.infos = append(m.infos, o.info)
		}
	}
	m.c.Clock.PublishGroup(m.infos)
	for _, x := range members {
		if o := member(x); o.state == entered {
			o.state = announced
		}
	}
}

// member returns x as what the committers of a graph give to its log.
func member(x wal.GroupMember) *commitMember {
	m, _ := x.(*commitMember) // no other type is given to it
	return m
}

// commitDurable makes the COMMIT record that ends at lsn durable ([Graph.logDurable]). Afterwards
// t.member says whether the leader of the round has published the commit.
func (t *Tx[N, W]) commitDurable(lsn int64) error {
	g := t.g
	m := &t.member
	m.c, m.info, m.deltas = g.c, t.info, t.deltas
	m.txid, m.ts, m.state, m.err = t.txid.Load(), t.commitTS, unpublished, nil
	m.reshaped = t.reshaped
	if g.InMemory() || len(t.schema) != 0 || t.deltas.Len() > maxGroupDeltas || g.c.commitHooks != nil {
		return g.logDurable(lsn) // nothing to wait for; or the owner has to do something before the publication
	}
	return g.c.WAL.SyncMember(lsn, m)
}
