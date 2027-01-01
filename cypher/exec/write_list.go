package exec

// write_list.go — the items of SET, REMOVE, ON CREATE SET and ON MATCH SET, written
// together (rmp #4048, #4058).
//
// The store keeps the labels and the properties of an entity as a list each, and a write
// makes a new version of the list. One write for each of n items therefore writes, logs and
// keeps for a rollback n lists of up to n entries. So the items are collected, and each
// entity they touch is written once.
//
// The effect is that of the items one after the other. An item whose value could read what
// an earlier one wrote is evaluated after that write, and so is an item that sets or
// removes what an earlier one did.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// SetIndependence reports whether the value of a write item, evaluated over row, is the
// same before and after a write of the properties named by pending, and of any label, to
// any entity.
type SetIndependence func(row Row, pending *PendingKeys) bool

// Constant is the [SetIndependence] of a value that reads nothing.
func Constant(Row, *PendingKeys) bool { return true }

// PendingKeys is a set of names of properties.
type PendingKeys struct{ set smallSet[string] }

// Has reports whether key is in p.
func (p *PendingKeys) Has(key string) bool { return p.set.has(key) }

// fewEntries is the number of entries a smallSet scans: most statements write some.
const fewEntries = 12

// smallSet is a set that is a slice as long as it is small.
type smallSet[K comparable] struct {
	few  []K
	many map[K]struct{} // of more than fewEntries, those of few too
}

func (s *smallSet[K]) has(k K) bool {
	if len(s.many) > 0 {
		_, ok := s.many[k]
		return ok
	}
	return slices.Contains(s.few, k)
}

func (s *smallSet[K]) add(k K) {
	if s.has(k) {
		return
	}
	if len(s.many) == 0 && len(s.few) < fewEntries {
		s.few = append(s.few, k)
		return
	}
	if s.many == nil {
		s.many = make(map[K]struct{}, 4*fewEntries)
	}
	if len(s.many) == 0 {
		for _, f := range s.few {
			s.many[f] = struct{}{}
		}
	}
	s.many[k] = struct{}{}
}

func (s *smallSet[K]) clear() {
	clear(s.few)
	s.few = s.few[:0]
	clear(s.many)
}

// writeBatch collects the writes to the entities of one row.
type writeBatch struct {
	mut     GraphMutator
	op      string // the MERGE operator, for the text of the error of a write
	row     Row
	targets []*batchTarget                 // they are used again for the next row
	byName  map[string]*batchTarget        // of targets, when they are many
	byEnt   map[entityBinding]*batchTarget // the first target of each entity, then too
	order   []*batchTarget                 // the targets with something to write, by first use
	// written has what is pending: a property or a label of an entity, and with no entity one
	// of any. keys are the names of the properties, for the values that may read them.
	written smallSet[writtenName]
	keys    PendingKeys
	// unique names the properties under a UNIQUE constraint of a pending label, and all
	// those under one of any label, once allKnown.
	unique, all smallSet[string]
	allKnown    bool
}

// writtenName is a property, or a label, of the entity of a target.
type writtenName struct {
	of    *batchTarget
	name  string
	label bool
}

// batchTarget is one entity, under the name of a variable, and what is to be written to it.
type batchTarget struct {
	name  string
	bound bool // to an entity of this row, or to null
	null  bool
	ent   entityBinding
	// first is the first target of the row that holds this entity, itself or that of another
	// variable.
	first *batchTarget
	// refresh gives the cells of the row that hold the entity its state after a write.
	refresh func(row Row, ent entityBinding)
	// evalRow is the row the values of a MERGE action are evaluated over, nil when it is to
	// be built again.
	evalRow Row
	add     []string // labels
	remove  []string // labels
	edit    PropsEdit
	pending bool
}

// start makes b ready for row.
func (b *writeBatch) start(mut GraphMutator, row Row) {
	b.mut, b.row = mut, row
	for _, t := range b.targets {
		t.clear()
		t.bound, t.null, t.evalRow, t.first = false, false, nil, nil
	}
	b.forget()
	clear(b.byEnt)
	b.order = b.order[:0]
}

// clear forgets what is to be written to t.
func (t *batchTarget) clear() {
	clear(t.edit.Set) // the values belong to the store now
	t.edit.Set, t.edit.Remove = t.edit.Set[:0], t.edit.Remove[:0]
	t.add, t.remove, t.pending = t.add[:0], t.remove[:0], false
}

func (b *writeBatch) forget() {
	b.written.clear()
	b.keys.set.clear()
	b.unique.clear()
}

// target returns the target of the variable name; it may not be bound yet.
func (b *writeBatch) target(name string) *batchTarget {
	if len(b.byName) > 0 {
		if t := b.byName[name]; t != nil {
			return t
		}
	} else {
		for _, t := range b.targets {
			if t.name == name {
				return t
			}
		}
	}
	t := &batchTarget{name: name}
	b.targets = append(b.targets, t)
	if len(b.targets) > fewEntries {
		if b.byName == nil {
			b.byName = make(map[string]*batchTarget, 4*fewEntries)
			for _, other := range b.targets {
				b.byName[other.name] = other
			}
		}
		b.byName[name] = t
	}
	return t
}

// bind gives t its entity for this row.
func (b *writeBatch) bind(t *batchTarget, ent entityBinding, refresh func(Row, entityBinding)) {
	t.bound, t.ent, t.refresh, t.first = true, ent, refresh, t
	if t.null {
		return
	}
	if len(b.targets) > fewEntries {
		if b.byEnt == nil {
			b.byEnt = map[entityBinding]*batchTarget{}
		}
		if len(b.byEnt) == 0 {
			for _, other := range b.targets {
				if other != t && other.bound && !other.null && other.first == other {
					b.byEnt[other.ent] = other
				}
			}
		}
		if other := b.byEnt[ent]; other != nil {
			t.first = other
		} else {
			b.byEnt[ent] = t
		}
		return
	}
	for _, other := range b.targets {
		if other != t && other.bound && !other.null && other.ent == ent {
			t.first = other.first
			return
		}
	}
}

func (b *writeBatch) empty() bool { return len(b.order) == 0 }

// use marks t as pending.
func (b *writeBatch) use(t *batchTarget) {
	if !t.pending {
		t.pending = true
		b.order = append(b.order, t)
	}
}

// evaluates makes b ready for the evaluation over the row of a value for key of t: what is
// pending is written first when the value may read it, or when the order of the two writes
// matters.
func (b *writeBatch) evaluates(t *batchTarget, key string, independent SetIndependence) error {
	if b.empty() {
		return nil
	}
	if independent == nil || !independent(b.row, &b.keys) {
		return b.flush()
	}
	wait, err := b.ordered(t, key)
	if err != nil {
		return err
	}
	if wait {
		return b.flush()
	}
	return nil
}

// ordered reports whether a write of key to t has to come after a pending one: of the same
// property, of the same property of another entity when it is UNIQUE — the other may give
// up the value first — or of a label with a UNIQUE constraint over it. The labels and the
// properties of a node are written apart, and a node may take the label only once it has
// the new value, or the value only once it lost the label.
func (b *writeBatch) ordered(t *batchTarget, key string) (bool, error) {
	if b.lists() == nil {
		return true, nil // it does not know the constraints: in order
	}
	if b.written.has(writtenName{of: t.first, name: key}) {
		return true, nil
	}
	if b.unique.has(key) {
		return true, nil
	}
	if !b.keys.Has(key) {
		return false, nil
	}
	if !b.allKnown {
		keys, err := b.lists().UniqueProperties(nil)
		if err != nil {
			return false, err
		}
		for _, k := range keys {
			b.all.add(k)
		}
		b.allKnown = true
	}
	return b.all.has(key), nil
}

// lists returns the mutator when it writes lists at once and knows the constraints. The
// others do their items in order.
func (b *writeBatch) lists() ListWriter {
	w, _ := b.mut.(ListWriter)
	return w
}

// set adds key = v to what is to be written to t, and unset the removal of key.
func (b *writeBatch) set(t *batchTarget, key string, v lpg.PropertyValue) {
	b.use(t)
	b.keys.set.add(key)
	b.written.add(writtenName{of: t.first, name: key})
	t.edit.Set = append(t.edit.Set, PropEntry{Key: key, Value: v})
}

func (b *writeBatch) unset(t *batchTarget, key string) {
	b.use(t)
	b.keys.set.add(key)
	b.written.add(writtenName{of: t.first, name: key})
	t.edit.Remove = append(t.edit.Remove, key)
}

// label adds labels to t, or removes them from it.
func (b *writeBatch) label(t *batchTarget, labels []string, remove bool) error {
	var unique []string
	wait := !b.empty()
	if w := b.lists(); w != nil {
		var err error
		if unique, err = w.UniqueProperties(labels); err != nil {
			return err
		}
		wait = slices.ContainsFunc(unique, b.keys.Has) ||
			slices.ContainsFunc(labels, func(l string) bool {
				return b.written.has(writtenName{of: t.first, name: l, label: true}) ||
					len(unique) > 0 && b.written.has(writtenName{name: l, label: true})
			})
	}
	if wait {
		if err := b.flush(); err != nil {
			return err
		}
	}
	b.use(t)
	for _, l := range labels {
		b.written.add(writtenName{of: t.first, name: l, label: true})
		b.written.add(writtenName{name: l, label: true})
	}
	for _, key := range unique {
		b.unique.add(key)
	}
	if remove {
		t.remove = append(t.remove, labels...)
	} else {
		t.add = append(t.add, labels...)
	}
	return nil
}

// flush writes what is pending, and refreshes the row. After an error nothing is pending:
// the store takes no write after one that failed, and its refusal says nothing of the cause.
func (b *writeBatch) flush() error {
	if b.empty() {
		return nil
	}
	for _, t := range b.order {
		if err := b.write(t); err != nil {
			b.order = b.order[:0]
			return err
		}
	}
	for _, t := range b.order {
		t.refresh(b.row, t.ent)
		t.clear()
	}
	for _, t := range b.targets {
		t.evalRow = nil
	}
	b.order = b.order[:0]
	b.forget()
	return nil
}

// fail writes what is pending and returns err, or the error of that write: the items
// before the one that failed are done first.
func (b *writeBatch) fail(err error) error {
	if werr := b.flush(); werr != nil {
		return werr
	}
	return err
}

func (b *writeBatch) write(t *batchTarget) error {
	if len(t.add) > 0 {
		if err := setNodeLabels(b.mut, t.ent.nodeKey, t.add); err != nil {
			return b.failed("SetNodeLabel", err)
		}
	}
	if len(t.remove) > 0 {
		if err := removeNodeLabels(b.mut, t.ent.nodeKey, t.remove); err != nil {
			return err
		}
	}
	if len(t.edit.Set)+len(t.edit.Remove) > 0 {
		what := "SetNodeProperty"
		if t.ent.isRel {
			what = "SetEdgeProperty"
		}
		return b.failed(what, editProps(b.mut, &t.ent, &t.edit))
	}
	return nil
}

// failed returns err, of the write what, with the MERGE operator it is of. A violation of a
// constraint is returned as it is.
func (b *writeBatch) failed(what string, err error) error {
	if err == nil || b.op == "" || isConstraintViolation(err) {
		return err
	}
	return fmt.Errorf("exec: %s: action %s: %w", b.op, what, err)
}

// writeItem is one item of SET or REMOVE.
type writeItem struct {
	op   string // the operator of the item, for the plan
	name string // the variable of the entity
	// bind returns the entity of the variable in a row; an error that wraps
	// errSetNullTarget or errNullTarget says that it is null, and the item does nothing.
	bind func(row Row) (entityBinding, error)
	// refresh gives the cells of row that hold ent the properties and labels ent now has.
	refresh func(row Row, ent entityBinding)

	// An item sets or removes labels, sets the properties entries and removes nullKeys, or
	// sets key to value. A null value removes key; ok is false when there is nothing to do.
	guard       func(row Row) error
	labels      []string
	remove      bool
	entries     []propLiteral
	nullKeys    []string
	key         string
	value       func(row Row) (pv lpg.PropertyValue, isNull, ok bool, err error)
	independent SetIndependence
}

// listable is an operator that does one item, which a [WriteList] can do in its place.
type listable interface {
	Operator
	item() (it writeItem, ok bool)
	input() (Operator, GraphMutator)
	setInput(child Operator)
}

// WriteList is an operator that does a run of SET and REMOVE items for each row of its
// input. It is NOT safe for concurrent use.
type WriteList struct {
	child   Operator
	mutator GraphMutator
	items   []writeItem
	batch   writeBatch
	ctx     context.Context //nolint:containedctx // stored for per-Next ctx check
	pull    Row
}

// JoinWrites returns the operator that does the work of next, an operator built over
// child. When both are single items of SET or REMOVE, or child is a list of them, that is
// one [WriteList] in place of the two. independent describes the value next sets; nil says
// that it may read anything. guard, when it is not nil, refuses a row whose target is no
// entity.
func JoinWrites(child, next Operator, independent SetIndependence, guard func(Row) error) Operator {
	op, ok := next.(listable)
	if !ok {
		return next
	}
	if list := joinWrites(child, op, independent, guard); list != nil {
		return list
	}
	if guard != nil {
		op.setInput(NewFilter(child, func(row Row) (expr.Value, error) { return expr.BoolValue(true), guard(row) }))
	}
	return next
}

func joinWrites(child Operator, op listable, independent SetIndependence, guard func(Row) error) Operator {
	it, ok := op.item()
	if !ok {
		return nil
	}
	it.independent, it.guard = independent, guard
	if p, measured := child.(*profiledOp); measured {
		child = p.inner // the list is measured in its place, so PROFILE runs the same plan
	}
	if list, ok := child.(*WriteList); ok {
		list.items = append(list.items, it)
		return list
	}
	first, ok := child.(listable)
	if !ok {
		return nil
	}
	firstItem, ok := first.item()
	if !ok {
		return nil
	}
	below, mut := first.input()
	return &WriteList{child: below, mutator: mut, items: []writeItem{firstItem, it}}
}

// Init initialises the operator and its child.
func (op *WriteList) Init(ctx context.Context) error {
	op.ctx = ctx
	return op.child.Init(ctx)
}

// Next pulls one row from the child, does the items on it, and passes it on.
func (op *WriteList) Next(out *Row) (bool, error) {
	if err := op.ctx.Err(); err != nil {
		return false, err
	}
	row, ok, err := nextRow(op.child, &op.pull)
	if err != nil || !ok {
		return false, err
	}
	op.batch.start(op.mutator, row)
	for i := range op.items {
		if err := op.ctx.Err(); err != nil {
			return false, err // the list can be as long as the statement
		}
		if err := op.do(&op.items[i], row); err != nil {
			return false, op.batch.fail(err)
		}
	}
	if err := op.batch.flush(); err != nil {
		return false, err
	}
	*out = row
	return true, nil
}

// do adds it to the batch.
func (op *WriteList) do(it *writeItem, row Row) error {
	b := &op.batch
	t := b.target(it.name)
	if !t.bound {
		if it.guard != nil {
			if err := it.guard(row); err != nil {
				return err
			}
		}
		ent, err := it.bind(row)
		t.null = errors.Is(err, errSetNullTarget) || errors.Is(err, errNullTarget)
		if err != nil && !t.null {
			return err
		}
		b.bind(t, ent, it.refresh)
	}
	if t.null {
		return nil // SET and REMOVE on null do nothing
	}
	switch {
	case len(it.labels) > 0:
		return b.label(t, it.labels, it.remove)
	case it.value == nil && it.key == "":
		for _, k := range it.nullKeys {
			if err := b.evaluates(t, k, Constant); err != nil {
				return err
			}
			b.unset(t, k)
		}
		for i := range it.entries {
			if err := b.evaluates(t, it.entries[i].key, Constant); err != nil {
				return err
			}
			b.set(t, it.entries[i].key, it.entries[i].value)
		}
		return nil
	case it.value == nil:
		if err := b.evaluates(t, it.key, Constant); err != nil {
			return err
		}
		b.unset(t, it.key)
		return nil
	}
	if err := b.evaluates(t, it.key, it.independent); err != nil {
		return err
	}
	pv, isNull, ok, err := it.value(row)
	switch {
	case err != nil:
		return err
	case isNull:
		b.unset(t, it.key)
	case ok:
		b.set(t, it.key, pv)
	}
	return nil
}

// PlanName implements [PlanNamer]: the names of the operators whose items it does, each
// once, so that a run of one kind reads as that operator.
func (op *WriteList) PlanName() string {
	var names []string
	for i := range op.items {
		if !slices.Contains(names, op.items[i].op) {
			names = append(names, op.items[i].op)
		}
	}
	return strings.Join(names, "+")
}

// Close closes the child operator.
func (op *WriteList) Close() error { return op.child.Close() }

// mergeActionOf is how a MERGE operator does one ON CREATE or ON MATCH item.
type mergeActionOf struct {
	// bind returns the entity of the item, and the row its values are evaluated over; ok is
	// false when there is none, and the item does nothing. The row is asked for again after
	// a write.
	bind func() (ent entityBinding, evalRow Row, ok bool)
	// refresh gives the row the state of the entity after a write.
	refresh func(row Row, ent entityBinding)
	value   func(evalRow Row) (pv lpg.PropertyValue, ok, remove bool, err error)
}

// action adds the item a to b, for the item methods of the MERGE operators that the engine
// no longer uses.
func (b *writeBatch) action(a *mergeAction, how mergeActionOf) error {
	t := b.target(a.nodeVar)
	if !t.bound {
		ent, evalRow, ok := how.bind()
		t.null, t.evalRow = !ok, evalRow
		b.bind(t, ent, how.refresh)
	}
	if t.null {
		return nil
	}
	if len(a.setLabels) > 0 {
		if t.ent.isRel {
			return nil // refused at compile time
		}
		return b.label(t, a.setLabels, false)
	}
	if !b.empty() {
		var independent SetIndependence
		if _, err := parsePropValue(a.value); err == nil || isNullPropertyValueErr(err) {
			independent = Constant
		}
		if err := b.evaluates(t, a.key, independent); err != nil {
			return err
		}
	}
	if t.evalRow == nil {
		_, t.evalRow, _ = how.bind()
	}
	pv, ok, remove, err := how.value(t.evalRow)
	switch {
	case err != nil:
		return err
	case remove:
		b.unset(t, a.key)
	case ok:
		b.set(t, a.key, pv)
	}
	return nil
}

// ─── the operators of one item ──────────────────────────────────────────────

func (op *SetProperty) input() (Operator, GraphMutator)    { return op.child, op.mutator }
func (op *SetLabels) input() (Operator, GraphMutator)      { return op.child, op.mutator }
func (op *RemoveProperty) input() (Operator, GraphMutator) { return op.child, op.mutator }
func (op *RemoveLabels) input() (Operator, GraphMutator)   { return op.child, op.mutator }
func (op *SetAllProperties) input() (Operator, GraphMutator) {
	return op.child, op.mutator
}

func (op *SetProperty) setInput(child Operator)      { op.child = child }
func (op *SetLabels) setInput(child Operator)        { op.child = child }
func (op *RemoveProperty) setInput(child Operator)   { op.child = child }
func (op *RemoveLabels) setInput(child Operator)     { op.child = child }
func (op *SetAllProperties) setInput(child Operator) { op.child = child }

func (op *SetProperty) item() (writeItem, bool) {
	if op.propertyKey == "" {
		return writeItem{}, false
	}
	return writeItem{
		op:      "SetProperty",
		name:    op.entityVar,
		bind:    func(row Row) (entityBinding, error) { return op.resolveEntity(op.entityVar, row) },
		refresh: func(row Row, ent entityBinding) { refreshEntity(row, op.schema, op.entityVar, op.mutator, &ent) },
		key:     op.propertyKey, value: op.itemValue,
	}, true
}

// itemValue evaluates the value of the item as applyToNode and applyToRelationship do.
func (op *SetProperty) itemValue(row Row) (pv lpg.PropertyValue, isNull, ok bool, err error) {
	if op.valueEvalFn != nil {
		return op.valueEvalFn(row)
	}
	pv, err = parsePropValueWithParams(op.valueExpr, op.params)
	if errors.Is(err, ErrPropertyValueIsNull) {
		return pv, true, false, nil
	}
	if err != nil {
		return pv, false, false, op.unevaluated(err)
	}
	return pv, false, true, nil
}

func (op *SetLabels) item() (writeItem, bool) {
	return writeItem{
		op:   "SetLabels",
		name: op.nodeVar, bind: func(row Row) (entityBinding, error) { return bindNode(op.resolveNodeID, op.nodeVar, row, op.mutator) },
		refresh: func(row Row, ent entityBinding) { refreshNodeCells(row, op.mutator, ent.nodeKey) },
		labels:  op.labels,
	}, len(op.labels) > 0
}

func (op *RemoveLabels) item() (writeItem, bool) {
	resolve := func(name string, row Row) (graph.NodeID, error) { return resolveNodeIDFromRow(name, op.schema, row) }
	return writeItem{
		op:   "RemoveLabels",
		name: op.nodeVar, bind: func(row Row) (entityBinding, error) { return bindNode(resolve, op.nodeVar, row, op.mutator) },
		refresh: func(row Row, ent entityBinding) { refreshNodeCells(row, op.mutator, ent.nodeKey) },
		labels:  op.labels, remove: true,
	}, len(op.labels) > 0
}

func (op *RemoveProperty) item() (writeItem, bool) {
	return writeItem{
		op:   "RemoveProperty",
		name: op.entityVar,
		bind: func(row Row) (entityBinding, error) {
			r, err := resolveEntityMaybeRel(op.entityVar, op.schema, op.relCols, row, op.mutator)
			if err != nil {
				return entityBinding{}, fmt.Errorf("exec: RemoveProperty %q: %w", op.entityVar, err)
			}
			return entityBinding(r), nil
		},
		refresh: func(row Row, ent entityBinding) { refreshEntity(row, op.schema, op.entityVar, op.mutator, &ent) },
		key:     op.propertyKey,
	}, op.propertyKey != ""
}

// item is that of SET n += {…} with a map of constants. The others read the row, or replace
// everything.
func (op *SetAllProperties) item() (writeItem, bool) {
	if op.isReplace || op.sourceVar != "" || op.exprEvalFn != nil || op.mapEvalFn != nil {
		return writeItem{}, false
	}
	return writeItem{
		op:   "SetAllProperties",
		name: op.entityVar,
		bind: func(row Row) (entityBinding, error) {
			if op.targetIsNullRow(row) {
				return entityBinding{}, errSetNullTarget
			}
			ent, err := resolveEntityBinding(op.entityVar, op.schema, op.relCols, row, op.mutator)
			if err != nil {
				return ent, fmt.Errorf("exec: SetAllProperties %q: %w", op.entityVar, err)
			}
			return ent, nil
		},
		refresh: func(row Row, ent entityBinding) { refreshEntity(row, op.schema, op.entityVar, op.mutator, &ent) },
		entries: op.parsedMap, nullKeys: op.nullKeys,
	}, true
}

// bindNode returns the node of the variable name in row.
func bindNode(resolve func(string, Row) (graph.NodeID, error), name string, row Row, mut GraphMutator) (entityBinding, error) {
	id, err := resolve(name, row)
	if err != nil {
		return entityBinding{}, fmt.Errorf("exec: labels of %q: %w", name, err)
	}
	key, ok := mut.ResolveNodeLabel(id)
	if !ok {
		return entityBinding{}, fmt.Errorf("exec: labels of %q: cannot resolve NodeID %d", name, id)
	}
	return entityBinding{nodeKey: key}, nil
}

// refreshEntity gives every cell of row that holds ent the properties and labels ent now
// has, and the cell of the variable name those of a relationship without a handle.
func refreshEntity(row Row, schema map[string]int, name string, mut GraphMutator, ent *entityBinding) {
	if !ent.isRel {
		refreshNodeCells(row, mut, ent.nodeKey)
		return
	}
	if col, ok := schema[name]; ok && col < len(row) {
		if rv, isRel := row[col].(expr.RelationshipValue); isRel {
			rv.Properties = lpgPropsToMapValue(relInstanceProps(mut, ent.relSrcKey, ent.relDstKey, ent.relHandle))
			row[col] = rv
		}
	}
	refreshRelCells(row, mut, ent.relSrcKey, ent.relDstKey, ent.relHandle)
}
