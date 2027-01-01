package pagedcommit

import (
	"context"
	"errors"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/nodeeditseam"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// noderun.go — consecutive ops on one node are written as one version of it.
//
// Written one by one, each op writes the whole node again, with an undo record and a log
// record, and only the last version is ever visible to others. So the ops that follow one another
// on one node, a run, are folded: a new node is created with its labels and properties, and
// an existing one gets one write.
//
// # The result is that of the single ops
//
// An op-by-op commit fails at the first op that a constraint, the validator or a limit refuses,
// also when a later op would take the reason away. A fold must not hide such an op, so it holds
// only ops whose changes all stand in the version it writes, in the order in which no op
// before the last can meet a value that the version does not have:
//
//   - for a new node, until an op takes back or replaces what an earlier one of them set;
//   - for an existing node, removals, then properties set, then labels added, each property once,
//     and no label that was removed. A label added before a property is set would put the old
//     value of that property under the new label for a moment, and a UNIQUE constraint may
//     refuse it.
//
// The rest of the run is folded anew. So each index entry that a single op would insert is
// inserted by the fold too, and the fold fails when one of its ops fails. It cannot tell which
// one: the attempt is rolled back, nothing of it is visible, and the ops are applied again one
// by one ([Backend.update]). That gives the error, and its text, of the op that fails first.

// isNodeOp reports whether op changes one node and may be in a run. A value that the single op
// refuses by itself ends the run, so that the single op is what refuses it.
func isNodeOp[N comparable, W any](op *txn.Op[N, W]) bool {
	switch op.Kind {
	case txn.OpAddNode, txn.OpSetNodeLabel, txn.OpRemoveNodeLabel, txn.OpDelNodeProperty:
		return true
	case txn.OpSetNodeProperty:
		return op.Value.Kind() != 0 && checkFlatList(op.Value) == nil
	}
	return false
}

// nodeRun returns the number of ops at the beginning of ops that change the same node, 0 when
// the first is no op of a node.
func (a *applier[N, W]) nodeRun(ops []txn.Op[N, W]) int {
	n := 0
	for n < len(ops) && isNodeOp(&ops[n]) && a.keys.Same(ops[n].Src, ops[0].Src) {
		n++
	}
	return n
}

// nodeFold is the working memory of [applier.applyRun].
type nodeFold struct {
	labels []string
	props  []paged.Property
	edit   nodeeditseam.Edit
	// labelSet and propSet hold the names a later op of the fold must not repeat.
	labelSet, propSet nameSet
}

// reset empties f and keeps its buffers.
func (f *nodeFold) reset() {
	clear(f.labels)
	clear(f.props)
	f.labels, f.props = f.labels[:0], f.props[:0]
	e := &f.edit
	clear(e.RemoveLabels)
	clear(e.RemoveProps)
	clear(e.SetProps)
	clear(e.AddLabels)
	*e = nodeeditseam.Edit{RemoveLabels: e.RemoveLabels[:0], RemoveProps: e.RemoveProps[:0], SetProps: e.SetProps[:0], AddLabels: e.AddLabels[:0]}
	f.labelSet.reset()
	f.propSet.reset()
}

// large reports whether f holds too much memory for a pooled applier.
func (f *nodeFold) large() bool {
	e := &f.edit
	return max(cap(f.labels), cap(f.props), cap(e.RemoveLabels), cap(e.RemoveProps), cap(e.SetProps), cap(e.AddLabels), cap(f.labelSet.names), cap(f.propSet.names)) > maxRetainedEntries
}

// nameSet is a set of names: a list that is searched while it is short, and a map with it later.
type nameSet struct {
	names []string
	index map[string]struct{} // nil while names is short
}

// shortNames is the length up to which a nameSet has no map.
const shortNames = 16

func (s *nameSet) has(name string) bool {
	if s.index != nil {
		_, ok := s.index[name]
		return ok
	}
	return slices.Contains(s.names, name)
}

// add puts name into s and reports whether it was not there.
func (s *nameSet) add(name string) bool {
	if s.has(name) {
		return false
	}
	s.names = append(s.names, name)
	switch {
	case s.index != nil:
		s.index[name] = struct{}{}
	case len(s.names) > shortNames:
		s.index = make(map[string]struct{}, 2*len(s.names))
		for _, n := range s.names {
			s.index[n] = struct{}{}
		}
	}
	return true
}

func (s *nameSet) reset() {
	clear(s.names)
	s.names, s.index = s.names[:0], nil
}

// foldNew fills f.labels and f.props with what the longest beginning of run that one version of
// a new node can hold gives it, and returns the length of that beginning and the place of its
// first op that creates the node, -1 for none. A removal from a node that is not there, or of
// what it does not have, changes nothing.
func foldNew[N comparable, W any](f *nodeFold, run []txn.Op[N, W]) (n, first int) {
	f.reset()
	first = -1
	for ; n < len(run); n++ {
		op := &run[n]
		switch op.Kind {
		case txn.OpSetNodeLabel:
			if f.labelSet.add(op.Label) {
				f.labels = append(f.labels, op.Label)
			}
		case txn.OpSetNodeProperty:
			if !f.propSet.add(op.Key) {
				return n, first
			}
			f.props = append(f.props, paged.Property{Key: op.Key, Value: op.Value})
		case txn.OpRemoveNodeLabel:
			if f.labelSet.has(op.Label) {
				return n, first
			}
			continue
		case txn.OpDelNodeProperty:
			if f.propSet.has(op.Key) {
				return n, first
			}
			continue
		}
		if first < 0 {
			first = n
		}
	}
	return n, first
}

// The steps of a [nodeeditseam.Edit], in their order.
const (
	foldRemoves = iota
	foldSets
	foldAdds
)

// foldEdit fills f.edit with the longest beginning of run that one version of an existing node
// can hold, and returns its length and the place of its first op that names a label or a
// property, -1 for none.
func foldEdit[N comparable, W any](f *nodeFold, run []txn.Op[N, W]) (n, first int) {
	f.reset()
	e, step := &f.edit, foldRemoves
	first = -1
	for ; n < len(run); n++ {
		op := &run[n]
		switch op.Kind {
		case txn.OpAddNode:
			continue // the node is there
		case txn.OpRemoveNodeLabel:
			if step > foldRemoves {
				return n, first
			}
			if f.labelSet.add(op.Label) {
				e.RemoveLabels = append(e.RemoveLabels, op.Label)
			}
		case txn.OpDelNodeProperty:
			if step > foldRemoves {
				return n, first
			}
			if f.propSet.add(op.Key) {
				e.RemoveProps = append(e.RemoveProps, op.Key)
			}
		case txn.OpSetNodeProperty:
			if step > foldSets || !f.propSet.add(op.Key) {
				return n, first
			}
			step = foldSets
			e.SetProps = append(e.SetProps, nodeeditseam.Property{Key: op.Key, Value: op.Value})
		case txn.OpSetNodeLabel:
			if f.labelSet.has(op.Label) { // removed by this fold
				return n, first
			}
			step = foldAdds
			e.AddLabels = append(e.AddLabels, op.Label)
		}
		if first < 0 {
			first = n
			e.LabelFirst = op.Kind == txn.OpSetNodeLabel || op.Kind == txn.OpRemoveNodeLabel
		}
	}
	return n, first
}

// creates reports whether an op of kind k creates its node when it is absent.
func creates(k txn.OpKind) bool {
	return k == txn.OpAddNode || k == txn.OpSetNodeLabel || k == txn.OpSetNodeProperty
}

// applyRun writes the longest beginning of run that one version of the node can hold. run is
// the rest of a run of [applier.nodeRun]; begun reports that an earlier part of it is written. It
// returns the number of ops it wrote or, with an error, the place of the op that the error is
// reported for. folded reports that the error may be that of another op.
func (a *applier[N, W]) applyRun(ctx context.Context, run []txn.Op[N, W], begun bool) (n int, folded bool, err error) {
	if err := a.flush(ctx); err != nil {
		return 0, false, err
	}
	key := run[0].Src
	id, known := a.ids.Get(key)
	switch {
	case known:
	case begun && creates(run[0].Kind):
		// The node was there or was created by the first part, so it is not folded as a new one
		// once more: a long run in many parts would be read from end to end for each of them.
		if id, err = a.merge(ctx, key); err != nil {
			return 0, false, err
		}
	default:
		at, first := 1, -1
		if !begun {
			at, first = foldNew(&a.fold, run)
		}
		if first < 0 { // these only take away
			var ok bool
			if id, ok, err = a.lookup(ctx, key); err != nil {
				return 0, false, err
			}
			if !ok {
				return at, false, nil
			}
			break
		}
		var created bool
		id, created, err = a.tx.CreateKeyedNode(ctx, key, a.fold.labels, a.fold.props)
		if err != nil {
			return first, true, err
		}
		a.ids.Set(key, id)
		if created {
			return at, false, nil
		}
	}
	n, first := foldEdit(&a.fold, run)
	switch {
	case first < 0: // OpAddNode alone
		return n, false, nil
	case n == 1:
		if err := a.applyNodeOp(ctx, &run[0]); err != nil {
			return 0, false, err
		}
		return 1, false, nil
	}
	if err := nodeeditseam.Apply(ctx, a.tx, id, &a.fold.edit); err != nil {
		return first, true, err
	}
	return n, false, nil
}

// repeatable reports whether err, which ended an attempt that was rolled back, is the error of
// a fold and the ops may be applied again one by one. They may not when the caller gave up or the
// store did, and not after the time that a transaction may wait for others.
func (a *applier[N, W]) repeatable(ctx context.Context, err error) bool {
	return a.refused != nil && errors.Is(err, a.refused) && ctx.Err() == nil &&
		!errors.Is(err, mvcc.ErrWaitBudgetExceeded) && !errors.Is(err, pagefile.ErrStoreUnavailable)
}
