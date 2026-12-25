// Package versionpath remembers the version chain of a record between the purges of
// its versions, so that purge reads each undo record of the chain a few times and not
// once for every older version (rmp #3959).
//
// # Why
//
// Purge retires versions in commit order, oldest first, and a version chain is linked
// from the newest version to the oldest. To find the undo record that replaced the
// version it retires, purge walked the chain from the head. On a record that every
// transaction writes — a counter, a hub node — that walk is as long as purge is behind,
// so each purged transaction cost as much as the whole backlog: the further purge fell
// behind, the slower it got. With 4 writers on 4 hub nodes and a small page cache it
// purged some 30 transactions a second against 1,800 commits, until every commit-status
// ring was full.
//
// # How
//
// [Paths] keeps the pointers of one walk, newest first. The next purges of the record
// find their place at the end of the path and the record that replaced it one step
// before. A walk is needed again only when the path is used up, after as many purges as
// it had steps, so a purge costs a constant number of reads on average.
//
// # Why a kept path stays true
//
// Only versions of committed transactions are kept. Their undo records do not change
// while they are not purged, except for the back-link that purge itself cuts behind the
// version it retires, and purge frees them in commit order: every record of the path
// newer than the one being purged is still there. A transaction that may be in flight is
// the writer of the head; its steps are left out, because its rollback takes them out of
// the chain. A step is known by its pointer and its transaction id, which is never used
// again, so undo space or a record id that was reused matches no step. The caller reads
// the record a path names and checks that its back-link still leads to the purged one.
//
// The number of steps kept is bounded ([maxSteps]); past it the paths are dropped, which
// costs new walks and nothing else.
package versionpath

import (
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

const (
	// maxSteps bounds the steps kept over all records: 1 MiB.
	maxSteps = 1 << 16
	// minSteps is the shortest path worth keeping: a shorter walk costs little more
	// than a lookup.
	minSteps = 4
)

// step is one undo record of a chain.
type step struct {
	ptr undo.Ptr
	tx  uint64
}

type target struct {
	id   uint64
	kind undo.TargetKind
}

// Paths is the set of kept paths of one purger. The zero value is ready to use.
//
// A Paths belongs to the purge goroutine; it is not safe for concurrent use.
type Paths struct {
	kept map[target][]step // newest first
	n    int               // steps in kept
	walk []step            // the walk in progress
	head uint64            // the transaction that may be in flight during it, 0 for none
}

// Superseder returns the pointer and the transaction of the UPDATE record that replaced
// the version the write of rec produced, when a kept path holds it. The caller reads that
// record and checks its back-link, and walks the chain when it does not lead to rec.
func (p *Paths) Superseder(rec *undo.Record) (undo.Ptr, uint64, bool) {
	k := target{id: rec.TargetID, kind: rec.TargetKind}
	s := p.kept[k]
	for i := len(s) - 1; i > 0; i-- {
		if s[i].ptr == rec.Ptr && s[i].tx == rec.TxID {
			// What is older is purged.
			p.n -= len(s) - 1 - i
			p.kept[k] = s[:i+1]
			return s[i-1].ptr, s[i-1].tx, true
		}
	}
	if s != nil {
		p.n -= len(s)
		delete(p.kept, k)
	}
	return 0, 0, false
}

// Kept reports whether a path of the entity of rec is kept: its chain was long when it
// was last walked.
func (p *Paths) Kept(rec *undo.Record) bool {
	_, ok := p.kept[target{id: rec.TargetID, kind: rec.TargetKind}]
	return ok
}

// Start begins the recording of a walk from the head of a chain. stamp is the stamp of
// the head: the steps of its transaction are left out when it is a transaction id.
func (p *Paths) Start(stamp uint64) {
	p.walk = p.walk[:0]
	p.head = 0
	if stamp >= mvcc.TxIDBase {
		p.head = stamp
	}
}

// Visit adds r, the next UPDATE record of the walk.
func (p *Paths) Visit(r *undo.Record) {
	if p.head != 0 && mvcc.SameTx(p.head, r.TxID) {
		return
	}
	if len(p.walk) == 2*maxSteps {
		p.walk = p.walk[:copy(p.walk, p.walk[maxSteps:])]
	}
	p.walk = append(p.walk, step{ptr: r.Ptr, tx: r.TxID})
}

// Reached ends a walk that met rec, the record being purged, and keeps its path, or the
// oldest maxSteps of it: purge asks for the oldest first.
func (p *Paths) Reached(rec *undo.Record) {
	if len(p.walk) < minSteps {
		return
	}
	p.Visit(rec)
	p.walk = p.walk[max(0, len(p.walk)-maxSteps):]
	if p.n+len(p.walk) > maxSteps {
		clear(p.kept)
		p.n = 0
	}
	if p.kept == nil {
		p.kept = make(map[target][]step)
	}
	k := target{id: rec.TargetID, kind: rec.TargetKind}
	p.n += len(p.walk) - len(p.kept[k])
	p.kept[k] = append([]step(nil), p.walk...)
}
