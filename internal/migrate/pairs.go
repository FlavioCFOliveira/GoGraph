package migrate

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// pairs.go — the operations of the tail that name relationships by their endpoints.
//
// The previous engine kept the parallel relationships of a pair in the order of their
// creation, and this order gave such an operation its meaning:
//
//   - a property operation changed every relationship of the pair;
//   - a removal removed the first one;
//   - a type went to every relationship of the pair without one. When all had one, it changed
//     nothing if one of them had this type, and became a second type of the pair otherwise;
//   - a removal of either form gave the types that operations on the pair had set back to the
//     pair: each went to the first relationship without a type, or, when no relationship was
//     left that had it, became a second type of the pair.
//
// The paged engine does not record the order. So the replayer keeps it, and hands every
// operation on a pair to the commit path as operations on its relationships by handle. The
// type of a relationship without one that is already in the store is set by
// pagedcommit.Backend.Retype. Where the previous engine would have given a relationship a
// second type, or where the snapshot does not say whether a type was set on the pair, the
// replay stops with [ErrTailNeedsOldRecovery]: the previous engine folds such a tail into the
// snapshot, whose migration keeps both types.

// tailAge is the age of the first relationship the tail creates. A relationship of the
// snapshot has its id as its age: the build gives ids in the order of the pair.
const tailAge uint64 = 1 << 62

// oldRel is what the replayer keeps of a relationship that is in the store: what the paged
// engine does not record of it.
type oldRel struct {
	handle uint64 // the handle in the old store, 0 for none
	age    uint64
	state  typeState
}

// typeState says how the previous engine held the type of a relationship.
type typeState struct {
	// column is the type that an operation on the pair gave to it.
	column string
	// record reports that an operation by its handle gave it a type, which then counts.
	record bool
	// unsure reports a typed relationship of a snapshot that may have either.
	unsure bool
}

// pairRel is a relationship of a pair, as the window left it.
type pairRel struct {
	h     uint64 // the handle for the commit path: local, or the id in the store
	age   uint64
	typ   string
	state typeState
}

// free reports whether an operation on the pair can give r a type.
func (r *pairRel) free() bool { return r.typ == "" }

// localRel is a relationship the window creates.
type localRel[N comparable] struct {
	old  uint64
	pair [2]N
	pairRel
	gone bool
}

// pairOf returns the relationships of pair in their order, with what the window did to them.
func (r *replayer[N, W]) pairOf(ctx context.Context, pair [2]N) ([]*pairRel, error) {
	if m, ok := r.models.Get(pair); ok {
		return m, nil
	}
	stored, err := r.backend.RelsOfPair(ctx, pair[0], pair[1])
	if err != nil {
		return nil, fmt.Errorf("migrate: relationships of a pair: %w", err)
	}
	m := make([]*pairRel, 0, len(stored))
	for _, s := range stored {
		if _, gone := r.gone[s.ID]; gone {
			continue
		}
		x := &pairRel{h: s.ID, age: s.ID, typ: s.Type}
		if k, ok := r.known[s.ID]; ok {
			x.age, x.state = k.age, k.state
		} else if s.Type != "" {
			x.state = r.snapshotState()
		}
		m = append(m, x)
	}
	local, _ := r.localOf.Get(pair)
	for _, i := range local {
		if l := r.local[i]; !l.gone {
			m = append(m, &l.pairRel)
		}
	}
	slices.SortFunc(m, func(a, b *pairRel) int { return cmp.Compare(a.age, b.age) })
	r.models.Set(pair, m)
	return m, nil
}

// snapshotState returns the state of a typed relationship of the snapshot.
func (r *replayer[N, W]) snapshotState() typeState {
	return typeState{record: !r.pairTyped, unsure: r.pairTyped}
}

// clear returns an error when what an operation does to the types of pair m depends on what the
// snapshot does not say. A second type of a pair was the type of all its relationships whose
// types were set on the pair, of those without one and of those that came later too, and these
// could still get a first one. The snapshot does not say which of its pairs have a second type.
func (r *replayer[N, W]) clear(m []*pairRel) error {
	if r.secondType && len(m) > 0 && m[0].age < tailAge {
		return fmt.Errorf("%w: the types of the relationships between two nodes, in a store with a second type of a pair", ErrTailNeedsOldRecovery)
	}
	return nil
}

// createdRel enters a relationship the window creates.
func (r *replayer[N, W]) createdRel(ctx context.Context, op *txn.Op[N, W], old uint64) error {
	if r.secondType {
		m, err := r.pairOf(ctx, [2]N{op.Src, op.Dst})
		if err != nil {
			return err
		}
		if err := r.clear(m); err != nil {
			return err
		}
	}
	i := len(r.local)
	l := &localRel[N]{old: old, pair: [2]N{op.Src, op.Dst}, pairRel: pairRel{h: localHandleBit | uint64(i+1), age: tailAge + r.creations}}
	r.creations++
	r.local = append(r.local, l)
	if old != 0 {
		r.inBatch[old] = l.h
	}
	op.Kind, op.Handle = txn.OpAddEdgeH, l.h
	if !r.byPair {
		return nil
	}
	places, _ := r.localOf.Get(l.pair)
	r.localOf.Set(l.pair, append(places, i))
	if m, ok := r.models.Get(l.pair); ok {
		r.models.Set(l.pair, append(m, &l.pairRel))
	}
	return nil
}

// localAt returns the relationship of the window that local handle h names.
func (r *replayer[N, W]) localAt(h uint64) *localRel[N] { return r.local[h&^localHandleBit-1] }

// removedRel enters the removal of relationship h of a pair.
func (r *replayer[N, W]) removedRel(pair [2]N, h uint64) {
	if h&localHandleBit != 0 {
		r.localAt(h).gone = true
	} else if r.byPair {
		r.gone[h] = struct{}{}
	}
	if m, ok := r.models.Get(pair); ok {
		r.models.Set(pair, slices.DeleteFunc(m, func(x *pairRel) bool { return x.h == h }))
	}
}

// pairProps hands a property operation on a pair to each of its relationships.
func (r *replayer[N, W]) pairProps(ctx context.Context, op txn.Op[N, W]) error {
	op.Kind = map[txn.OpKind]txn.OpKind{
		txn.OpSetEdgeProperty: txn.OpSetEdgePropertyByHandle, txn.OpDelEdgeProperty: txn.OpDelEdgePropertyByHandle,
	}[op.Kind]
	pair := [2]N{op.Src, op.Dst}
	for i := 0; ; i++ {
		// A pair can have more relationships than a window holds operations. Their order stays
		// when the window is committed.
		if r.size >= 2*r.window {
			if err := r.commit(ctx); err != nil {
				return err
			}
		}
		m, err := r.pairOf(ctx, pair)
		if err != nil {
			return err
		}
		if i >= len(m) {
			return nil
		}
		op.Handle = m[i].h
		r.push(&op)
	}
}

// removeFirst hands a removal by the pair to its oldest relationship.
func (r *replayer[N, W]) removeFirst(ctx context.Context, op txn.Op[N, W]) error {
	pair := [2]N{op.Src, op.Dst}
	m, err := r.pairOf(ctx, pair)
	if err != nil || len(m) == 0 {
		return err
	}
	if r.split && len(m) > 1 && m[0].age < tailAge {
		return fmt.Errorf("%w: a removal of one of several relationships by its nodes, in a store with relationships of several types", ErrTailNeedsOldRecovery)
	}
	first := m[0].h
	var old uint64
	if first&localHandleBit != 0 {
		old = r.localAt(first).old
	} else {
		old = r.known[first].handle
	}
	delete(r.inBatch, old)
	delete(r.remap, old)
	op.Kind, op.Handle = txn.OpRemoveEdgeByHandle, first
	r.push(&op)
	return r.giveBack(ctx, pair, first)
}

// typePair gives a type to a pair.
func (r *replayer[N, W]) typePair(ctx context.Context, pair [2]N, label string) error {
	m, err := r.pairOf(ctx, pair)
	if err != nil || len(m) == 0 || label == "" {
		return err
	}
	if err := r.clear(m); err != nil {
		return err
	}
	var free []uint64
	for _, x := range m {
		if x.free() {
			free = append(free, x.age)
		}
	}
	if len(free) == 0 {
		if slices.ContainsFunc(m, func(x *pairRel) bool { return x.typ == label }) {
			return nil
		}
		return secondType(label)
	}
	return r.setTypes(ctx, pair, free, label, func(s *typeState) { s.column = label })
}

// secondType reports a type that the paged engine cannot give to a relationship that has one.
func secondType(label string) error {
	return fmt.Errorf("%w: relationship type %q for a relationship that has another type: %w", ErrTailNeedsOldRecovery, label, txn.ErrNotSupportedByPagedStore)
}

// setTypes gives label to the relationships of pair with the given ages, which have no type.
func (r *replayer[N, W]) setTypes(ctx context.Context, pair [2]N, ages []uint64, label string, how func(*typeState)) error {
	for _, age := range ages {
		m, err := r.pairOf(ctx, pair)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(m, func(x *pairRel) bool { return x.age == age })
		x := m[i]
		if x.h&localHandleBit != 0 {
			x.typ = label
			how(&x.state)
			r.push(&txn.Op[N, W]{Kind: txn.OpSetEdgeLabelByHandle, Src: pair[0], Dst: pair[1], Handle: x.h, Label: label})
			continue
		}
		// It is in the store: the operations of the window on it come first.
		k := r.known[x.h]
		k.age, k.state = x.age, x.state
		how(&k.state)
		if err := r.commit(ctx); err != nil {
			return err
		}
		id, err := r.backend.Retype(ctx, x.h, label)
		if err != nil {
			return fmt.Errorf("migrate: set the type of a relationship: %w", err)
		}
		delete(r.known, x.h)
		r.known[id] = k
		if k.handle != 0 {
			r.remap[k.handle] = id
		}
		r.models.Delete(pair)
	}
	return nil
}

// giveBack does what the previous engine did with the types set on pair when relationship h
// of it was removed, and enters the removal.
func (r *replayer[N, W]) giveBack(ctx context.Context, pair [2]N, h uint64) error {
	m, err := r.pairOf(ctx, pair)
	if err != nil {
		return err
	}
	if len(m) > 1 {
		if err := r.clear(m); err != nil {
			return err
		}
	}
	var types []string
	unsure := map[string]bool{}
	for _, x := range m {
		t := x.state.column
		if x.state.unsure {
			t = x.typ
		}
		if t == "" {
			continue
		}
		if !slices.Contains(types, t) {
			types = append(types, t)
			unsure[t] = true
		}
		unsure[t] = unsure[t] && x.state.unsure
	}
	r.removedRel(pair, h)
	for _, t := range types {
		if m, err = r.pairOf(ctx, pair); err != nil || len(m) == 0 {
			return err
		}
		free := slices.IndexFunc(m, (*pairRel).free)
		switch {
		case free < 0 && slices.ContainsFunc(m, func(x *pairRel) bool { return x.typ == t }):
		case unsure[t]:
			return fmt.Errorf("%w: a removal of one of several relationships between two nodes, whose type %q the snapshot does not explain", ErrTailNeedsOldRecovery, t)
		case free < 0:
			return secondType(t)
		default:
			if err := r.setTypes(ctx, pair, []uint64{m[free].age}, t, func(s *typeState) { s.column = t }); err != nil {
				return err
			}
		}
	}
	return nil
}

// typeByHandle handles a type set by a handle: op names relationship op.Handle, as the commit
// path does. done is false when the operation goes to the commit path.
func (r *replayer[N, W]) typeByHandle(ctx context.Context, op *txn.Op[N, W], old uint64) (done bool, err error) {
	pair := [2]N{op.Src, op.Dst}
	var typ string
	ok := true
	if op.Handle&localHandleBit != 0 {
		typ = r.localAt(op.Handle).typ
	} else if typ, ok, err = r.backend.RelType(ctx, op.Handle); err != nil {
		return false, fmt.Errorf("migrate: type of a relationship: %w", err)
	}
	if !ok {
		return false, nil // refused there
	}
	if typ != "" && typ != op.Label {
		return true, secondType(op.Label)
	}
	if op.Handle&localHandleBit != 0 {
		l := r.localAt(op.Handle)
		l.typ, l.state.record = op.Label, true
		return false, nil
	}
	k, known := r.known[op.Handle]
	if !known {
		k.age = op.Handle
		if typ != "" {
			k.state = r.snapshotState()
		}
	}
	k.handle, k.state.record = old, true
	if typ == op.Label {
		if r.byPair {
			r.known[op.Handle] = k
			r.models.Delete(pair)
		}
		return true, nil
	}
	// The relationship is in the store without a type.
	if err := r.commit(ctx); err != nil {
		return true, err
	}
	id, err := r.backend.Retype(ctx, op.Handle, op.Label)
	if err != nil {
		return true, fmt.Errorf("migrate: set the type of a relationship: %w", err)
	}
	delete(r.known, op.Handle)
	r.known[id], r.remap[old] = k, id
	r.models.Delete(pair)
	return true, nil
}
