package record

import (
	"context"
	"fmt"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/synthkey"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// derivedkeys.go — the keys of nodes without a stored key (rmp #4246; docs/design-derived-node-keys.md).
//
// A node that Cypher creates has no entry in ID_BY_KEY and KEY_BY_ID. In a store with string keys it
// still has a key, which [UserKeys] builds when it is asked for: the store, the id of the node, and
// the epoch of its record (internal/synthkey). In a store with keys of another type such a node has none.
//
// # One key names at most one node
//
// The epoch tells the lives of an id apart (§7.5), and purge never frees an id whose epochs are
// used up ([SlotPurger]). So no two nodes ever derive the same key.
//
// A stored key can have the text of a derived one: a caller gives it, or a file that was exported
// from this store, or from a copy of it, is imported here. Two rules keep it apart from the key of
// a node that lives:
//
//   - [UserKeys.Intern] stores no key that is the derived key of a node the writer sees: that node
//     has the key already, and is the result.
//   - [UserKeys.AllocateUnkeyed] gives no id whose next life would derive a key that is stored.
//
// The two can run at the same time. The writer of the key announces it ([heldYes]), writes the entry, then
// looks at the node; the creator of the node writes the record, then looks for the announcement and
// the entry ([UserKeys.CheckUnkeyed]). So at least one of them sees the other, and its transaction conflicts.
//
// Almost no store holds such a key. The creator then reads one word in memory: whether one is held
// is looked up once, by one search of ID_BY_KEY at the first creation after the open.

// The states of UserKeys.held: whether ID_BY_KEY may hold a key with the text of a derived key
// of this store. heldYes stays until the store is closed.
const (
	heldUnknown uint32 = iota
	heldNo
	heldYes
)

// stringKeys reports whether a node without a stored key has a derived one: the keys are strings,
// and the store was given the node records.
func (u *UserKeys[N]) stringKeys() bool {
	var zero N
	_, ok := any(zero).(string)
	return ok && u.s.nodes != nil
}

// parseDerived returns what key says when it has the form of a derived key of this store.
func (u *UserKeys[N]) parseDerived(key N) (d synthkey.Derived, ok bool) {
	if u.s.nodes == nil {
		return d, false
	}
	k, ok := any(key).(string)
	if !ok {
		return d, false
	}
	d, ok = synthkey.ParseDerived(k)
	return d, ok && d.Store == u.s.env.wal.StoreID()
}

// derive returns the derived key of node id, which has no stored one, or false when it has none:
// the keys of the store are no strings, or the slot of the node is free. As for
// [UserKeyStore.KeyOf], the caller asks only for ids that its snapshot sees, whose life stays.
func (u *UserKeys[N]) derive(ctx context.Context, id uint64) (key N, ok bool, err error) {
	text, isString := any(&key).(*string)
	if !isString || u.s.nodes == nil || id >= u.s.ids.HighWater() {
		return key, false, nil
	}
	life, inUse, err := u.s.nodes.Epoch(ctx, id)
	if err != nil || !inUse {
		return key, false, err
	}
	*text = synthkey.Derived{Store: u.s.env.wal.StoreID(), ID: id, Epoch: life.Epoch}.String()
	return key, true, nil
}

// lifeHead returns the header of the newest version of the node that d names; ok is false when the
// slot holds no node, or one of another life, or one with a stored key, which has no derived one.
//
// The slot is read before KEY_BY_ID: a creator writes the entry of the key before the record.
func (s *UserKeyStore) lifeHead(ctx context.Context, d synthkey.Derived) (h Header, ok bool, err error) {
	if d.ID >= s.ids.HighWater() {
		return h, false, nil
	}
	var w [NodeSlotWords]uint64
	slot, err := s.nodes.ReadSlot(ctx, d.ID, &w)
	if err != nil || !slot.Header.InUse() || slot.Header.Epoch != d.Epoch {
		return h, false, err
	}
	sc := s.scratch()
	defer s.bufs.Put(sc)
	e, err := s.readKeyByID(ctx, d.ID, sc)
	return slot.Header, err == nil && e.form == keyByIDAbsent, err
}

// resolveDerived reports whether the node that d names exists at snap.
func (s *UserKeyStore) resolveDerived(ctx context.Context, d synthkey.Derived, snap mvcc.Snapshot, b *VisBuffer) (bool, error) {
	h, ok, err := s.lifeHead(ctx, d)
	if err != nil || !ok {
		return false, err
	}
	ver, err := s.vis.Resolve(ctx, h, Target{Kind: undo.TargetNode, ID: d.ID}, snap, b)
	return err == nil && ver.Exists, err
}

// claimDerived reports whether the node that d names exists for the transaction of w. A node that
// another transaction is creating or deleting, or has since the snapshot of w, is a conflict, as it
// is for a stored key ([UserKeyStore.Intern]). A mere change of the node is none.
func (s *UserKeyStore) claimDerived(ctx context.Context, w *UserKeyWrite, d synthkey.Derived) (bool, error) {
	h, ok, err := s.lifeHead(ctx, d)
	if err != nil || !ok {
		return false, err
	}
	if !h.Has(FlagDeleted) {
		snap := mvcc.Snapshot{StartTS: w.Claims.StartTS(), CID: mvcc.AllOwnWrites}
		if w.Tx != nil { // without one the transaction has written nothing
			snap.TxID = w.Tx.TxID()
		}
		seen, err := s.vis.Sees(h, snap)
		if err != nil || seen {
			return seen, err
		}
		ver, err := s.vis.Resolve(ctx, h, Target{Kind: undo.TargetNode, ID: d.ID}, snap, new(VisBuffer))
		if err != nil || ver.Exists {
			return ver.Exists, err
		}
	}
	return false, w.Claims.Check(mvcc.StoreNodeExistence, h.Stamp)
}

// internDerived is [UserKeys.Intern] for a key that has the form of a derived key of this store, d;
// enc is its encoding. When no node has it, it is stored as any other key.
func (u *UserKeys[N]) internDerived(ctx context.Context, w *UserKeyWrite, d synthkey.Derived, enc []byte) (uint64, InternOutcome, error) {
	if err := checkIntern(w); err != nil {
		return 0, 0, err
	}
	if lives, err := u.s.claimDerived(ctx, w, d); err != nil {
		return 0, 0, err
	} else if lives {
		return d.ID, InternExisting, nil
	}
	u.held.Store(heldYes) // before the entry: see the file comment
	id, out, err := u.s.Intern(ctx, w, enc)
	if err != nil || out == InternExisting || out == InternDeferred {
		return id, out, err
	}
	lives, err := u.s.claimDerived(ctx, w, d)
	if err == nil && lives {
		err = corrupt("a stored key is the derived key of a live node")
	}
	if err != nil {
		return 0, 0, err
	}
	return id, out, nil
}

// AllocateUnkeyed returns the id for a node that the transaction of w creates without a stored key.
// It is an id of the node id allocator whose new life derives no key that the store holds. The caller
// writes the node record, then calls [UserKeys.CheckUnkeyed].
//
// An id that is passed over is not used again. There is at most one for each stored key that has the text
// of a derived key of this store.
//
// Errors: ErrInvalidConfig, the allocator's, the page cache's and ctx's errors, and corruption.
func (u *UserKeys[N]) AllocateUnkeyed(ctx context.Context, w *UserKeyWrite) (uint64, error) {
	if err := checkWrite(w); err != nil {
		return 0, err
	}
	for {
		id, err := u.s.ids.Allocate(ctx, w.Tx.Stream())
		if err != nil {
			return 0, err
		}
		held, err := u.holdsDerived(ctx)
		if err != nil {
			return 0, err
		}
		if !held {
			return id, nil
		}
		last, _, err := u.s.nodes.Epoch(ctx, id)
		if err != nil {
			return 0, err
		}
		_, stored, err := u.storedDerived(ctx, id, NextEpoch(last.Epoch))
		if err != nil {
			return 0, err
		}
		if !stored {
			return id, nil
		}
	}
}

// CheckUnkeyed ends the creation of node id, which [UserKeys.AllocateUnkeyed] gave and whose record
// the transaction of w has written. A key with the text of the node's derived key that another
// transaction stored meanwhile is a conflict: the transaction is doomed through w.Claims and the
// [*mvcc.Conflict] is returned.
//
// Errors: the conflict, the page cache's and ctx's errors, and corruption.
func (u *UserKeys[N]) CheckUnkeyed(ctx context.Context, w *UserKeyWrite, id uint64) error {
	if u.held.Load() != heldYes || !u.stringKeys() {
		return nil
	}
	life, _, err := u.s.nodes.Epoch(ctx, id)
	if err != nil {
		return err
	}
	h, stored, err := u.storedDerived(ctx, id, life.Epoch)
	if err != nil || !stored {
		return err
	}
	if err := w.Claims.Check(mvcc.StoreNodeExistence, h.Stamp); err != nil {
		return err
	}
	return corrupt("a node was created whose derived key is stored")
}

// storedDerived returns the head of the ID_BY_KEY entry with the derived key of the life epoch
// of node id, whatever the state of that entry, or stored false when there is none.
func (u *UserKeys[N]) storedDerived(ctx context.Context, id uint64, epoch uint32) (h Header, stored bool, err error) {
	var key N
	text, ok := any(&key).(*string)
	if !ok {
		return h, false, nil
	}
	*text = synthkey.Derived{Store: u.s.env.wal.StoreID(), ID: id, Epoch: epoch}.String()
	b, err := u.encode(key)
	if err != nil {
		return h, false, err
	}
	defer u.put(b)
	return u.s.anyEntry(ctx, b.b)
}

// anyEntry returns the head of an ID_BY_KEY entry of enc, or found false when it has none.
func (s *UserKeyStore) anyEntry(ctx context.Context, enc []byte) (h Header, found bool, err error) {
	if err := checkUserKey(enc); err != nil {
		return h, false, err
	}
	sc := s.scratch()
	defer s.bufs.Put(sc)
	sc.tkey = userKeyTreePrefix(sc.tkey[:0], enc)
	if err := s.entries(ctx, enc, sc); err != nil || len(sc.cands) == 0 {
		return h, false, err
	}
	return sc.cands[0].hdr, true, nil
}

// holdsDerived reports whether ID_BY_KEY may hold a key with the text of a derived key of this store.
func (u *UserKeys[N]) holdsDerived(ctx context.Context) (bool, error) {
	if s := u.held.Load(); s != heldUnknown || !u.stringKeys() {
		return s == heldYes, nil
	}
	found, err := u.searchDerived(ctx)
	if err != nil {
		return false, err
	}
	state := heldNo
	if found {
		state = heldYes
	}
	u.held.CompareAndSwap(heldUnknown, state) // a writer may have announced a key meanwhile
	return u.held.Load() == heldYes, nil
}

// searchDerived reports whether ID_BY_KEY has an entry, in any state, with the text of a derived key
// of this store. They lie side by side, because the built-in string codec writes the length, which they
// share, and then the text. Where keys of another codec lie is not known, so the answer is yes for one.
func (u *UserKeys[N]) searchDerived(ctx context.Context) (bool, error) {
	if codec.Name(u.codec) != codec.Name(codec.String()) {
		return true, nil
	}
	beginning := synthkey.DerivedPrefix(u.s.env.wal.StoreID())
	enc, err := codec.String().Encode(nil, beginning+strings.Repeat("0", synthkey.DerivedLen-len(beginning)))
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrInvalidUserKey, err)
	}
	lo := userKeyTreePrefix(nil, enc[:len(enc)-synthkey.DerivedLen+len(beginning)])
	c := u.s.byKey.Seek(ctx, lo, prefixSuccessor(lo))
	defer c.Close()
	found := c.Next()
	return found, c.Err()
}
