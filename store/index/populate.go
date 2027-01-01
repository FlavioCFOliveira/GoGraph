package index

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/store/btree"
)

// populate.go — the populating state of a property index (sprint 382 task
// 3444; docs/storage-format-v1.md §12.3 state POPULATING; decision D25).
//
// An index under construction must be maintained by every writer from the
// moment its build relies on writers, yet no reader may use it before it holds
// the entries of every version a snapshot can see: a seek over an incomplete
// index would drop rows, and a recheck (D9a) only rejects candidates, it
// cannot add missing ones. [Indexes.RegisterPopulating] adds the index to the
// registry writers, purge and rollback consult ([Indexes.Indexed],
// [Indexes.Property]) with the populating mark; readers skip a populating
// index ([PropIndex.Populating], store/kernel FindIndex); the build ends with
// [Indexes.MarkOnline] once the definition is ONLINE, recording the ONLINE
// commit timestamp: a reader whose snapshot predates it still skips the index
// ([PropIndex.UsableAt]).

// RegisterPopulating is [Indexes.Register] for an index whose build is in
// progress: a newly registered index starts populating. Registering a tree id
// that is already registered returns that index unchanged (populating or
// not), as Register does.
func (x *Indexes) RegisterPopulating(ctx context.Context, def PropDef) (*PropIndex, error) {
	return x.register(ctx, def, true)
}

// EnrolPopulating is [Indexes.RegisterPopulating] over tree t, which [Indexes.OpenTree] opened
// for def. It waits for nothing.
func (x *Indexes) EnrolPopulating(def PropDef, t *btree.Tree) (*PropIndex, error) {
	return x.enrol(def, t, true)
}

// MarkOnline clears the populating mark of registered index treeID, recording
// ts, the commit timestamp of the transaction that made its definition
// ONLINE: readers whose snapshot starts at or after ts use it from then on
// ([PropIndex.UsableAt]). An unknown id does nothing.
//
// ts bounds the readers, not only the clearing instant: the build's catch-up
// (graph/lpg/paged indexbuild.go step 5) inserts only the newest committed
// value of each entity, so a version committed during the build and
// superseded before ts may have no entry, and a snapshot older than ts may
// still see it (task 3444, sprint DECISION 554).
func (x *Indexes) MarkOnline(treeID uint32, ts uint64) {
	if p, ok := x.Property(treeID); ok {
		// onlineTS is stored before populating is cleared: a reader that
		// observes populating false (sequentially consistent atomics) also
		// observes ts.
		p.onlineTS.Store(ts)
		p.populating.Store(false)
	}
}

// Populating reports whether p is still being built: writers maintain it,
// but a reader must not seek it, because it may lack entries of versions its
// snapshot sees. One atomic load.
func (p *PropIndex) Populating() bool { return p.populating.Load() }

// OnlineTS returns the commit timestamp recorded by [Indexes.MarkOnline], or 0
// for an index registered online or still populating.
func (p *PropIndex) OnlineTS() uint64 { return p.onlineTS.Load() }

// UsableAt reports whether a reader whose snapshot starts at startTS
// (mvcc.Snapshot.StartTS) may seek p: p is not populating and its ONLINE
// commit is visible to the snapshot (OnlineTS <= startTS). Two atomic loads.
func (p *PropIndex) UsableAt(startTS uint64) bool {
	return !p.populating.Load() && p.onlineTS.Load() <= startTS
}
