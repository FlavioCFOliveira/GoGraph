package index

import "context"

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
// [Indexes.MarkOnline] once the definition is ONLINE.

// RegisterPopulating is [Indexes.Register] for an index whose build is in
// progress: a newly registered index starts populating. Registering a tree id
// that is already registered returns that index unchanged (populating or
// not), as Register does.
func (x *Indexes) RegisterPopulating(ctx context.Context, def PropDef) (*PropIndex, error) {
	return x.register(ctx, def, true)
}

// MarkOnline clears the populating mark of registered index treeID: readers
// use it from then on. An unknown id does nothing.
func (x *Indexes) MarkOnline(treeID uint32) {
	if p, ok := x.Property(treeID); ok {
		p.populating.Store(false)
	}
}

// Populating reports whether p is still being built: writers maintain it,
// but a reader must not seek it, because it may lack entries of versions its
// snapshot sees. One atomic load.
func (p *PropIndex) Populating() bool { return p.populating.Load() }
