package paged

import (
	"context"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/internal/storeerr"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// schemaChange is a schema change a transaction made: a definition created or
// dropped, or a state written; the registries (constraints, property indexes)
// follow it once the transaction has committed (D25: schema changes commit or
// roll back with their DDL transaction).
type schemaChange struct {
	def  record.SchemaDef
	drop bool
	// state reports a state change ([Tx.SetSchemaState]) to def.State.
	state bool
}

// schemaWrite returns the transaction's schema write descriptor.
func (t *Tx[N, W]) schemaWrite() *record.SchemaWrite {
	return &record.SchemaWrite{Tx: t.utx, Chain: t.utx.ChainUndo(), Hint: t.ukw.Hint, CID: t.cid.Load()}
}

// needsTree reports whether def is backed by a property-index tree: a
// property index (a scoping token and a property key; every index kind but
// the token lookup, D10a) or a UNIQUE constraint.
func needsTree(def *record.SchemaDef) bool {
	switch def.Kind {
	case record.SchemaIndex:
		return def.TokenID != 0 && def.PropKeyID != record.NoPropKey
	case record.SchemaConstraint:
		return index.ConstraintKind(def.SubKind) == index.ConstraintUnique
	}
	return false
}

// treeDefOf maps a definition with a backing tree — a property index or a
// UNIQUE constraint — to the property-index definition of that tree; ok is
// false for any other definition.
func treeDefOf(def *record.SchemaDef) (index.PropDef, bool) {
	if def.TreeID == 0 || def.TokenID == 0 || def.PropKeyID == record.NoPropKey {
		return index.PropDef{}, false
	}
	e := index.EntityNode
	if def.Entity != record.SchemaNodes {
		e = index.EntityRel
	}
	return index.PropDef{TreeID: def.TreeID, Token: def.TokenID, PropKey: def.PropKeyID, Entity: e}, true
}

// CreateSchema creates the index or constraint definition def in the schema
// store as part of the transaction (an INSERTED schema version, rolled back
// with it) and returns its schema id; def.ID and, for a definition backed by
// a property-index tree (a property index, a UNIQUE constraint), def.TreeID
// are assigned here: def.TreeID must be 0. The tree id is allocated and
// named by the SCHEMA version in one step (record.SchemaStore.CreateWithTree,
// format §15.6), then the empty tree is created with
// index.PropertyDescriptor's shape. A rollback of the transaction removes the
// version, and purge releases the tree.
//
// Once the transaction commits, the registries follow the definition's state
// ([Tx.applySchema]): a constraint is put in force (index.Constraints.Add —
// a POPULATING UNIQUE constraint with its backing index registered as
// populating, so no reader seeks it before its validation ends); a property
// index is registered (index.Indexes.Register) when it is ONLINE. A
// POPULATING property index is registered by its build ([Graph.CreateIndex],
// [Graph.PopulateIndex]); a FAILED definition by nothing.
//
// A definition committed POPULATING and not made ONLINE (or FAILED, or
// dropped) in the same open of the store is dropped by the next open, before
// that open returns ([Graph.DropUnacknowledgedSchema], rmp #3752): the store
// treats it as the definition of a CREATE never acknowledged.
//
// A name or a rule that a committed definition has, or one of the transaction itself, is
// refused with a [*SchemaExistsError]. Two transactions that create the same one at once do
// not see each other: [Graph.CreateIndex] and [Graph.CreateConstraint] keep those apart too.
func (t *Tx[N, W]) CreateSchema(ctx context.Context, def record.SchemaDef) (_ uint32, err error) {
	defer t.endWrite(&err)
	if err := t.schemaInUse(ctx, &def); err != nil {
		return 0, err
	}
	if def.TreeID != 0 {
		return 0, fmt.Errorf("%w: tree id %d: backing trees are allocated by the store", record.ErrInvalidSchema, def.TreeID)
	}
	if err := t.ensureWriter(ctx); err != nil {
		return 0, err
	}
	c := t.g.c
	id, err := c.Schema.NextID(ctx)
	if err != nil {
		return 0, err
	}
	def.ID = id
	if needsTree(&def) {
		tree, err := c.Schema.CreateWithTree(ctx, t.schemaWrite(), def, c.Directory)
		if err != nil {
			return 0, err
		}
		def.TreeID = tree
		// After the SCHEMA version that names it (§15.6 rule 2).
		if err := c.Directory.Create(ctx, tree, index.PropertyDescriptor()); err != nil {
			return 0, fmt.Errorf("paged: create backing tree %d of schema %d: %w", tree, id, err)
		}
	} else if err := c.Schema.Create(ctx, t.schemaWrite(), def); err != nil {
		return 0, err
	}
	t.schema = append(t.schema, schemaChange{def: def})
	return id, nil
}

// schemaInUse returns the [*SchemaExistsError] for def.
func (t *Tx[N, W]) schemaInUse(ctx context.Context, def *record.SchemaDef) error {
	dropped := map[uint32]bool{} // by this transaction
	for i := range t.schema {
		dropped[t.schema[i].def.ID] = t.schema[i].drop
	}
	for i := range t.schema {
		if d := &t.schema[i].def; !dropped[d.ID] && sameDefinition(d, def) {
			return &SchemaExistsError{Name: d.Name, State: d.State}
		}
	}
	for d, err := range t.g.c.Schema.All(ctx) {
		if err != nil {
			return err
		}
		if !dropped[d.ID] && sameDefinition(&d, def) {
			return &SchemaExistsError{Name: d.Name, State: d.State}
		}
	}
	return nil
}

// sameDefinition reports whether a store cannot hold both a and b: they have one name, or are
// constraints with one rule.
func sameDefinition(a, b *record.SchemaDef) bool {
	return a.Kind == b.Kind && (a.Name == b.Name ||
		a.Kind == record.SchemaConstraint && a.Entity == b.Entity && a.SubKind == b.SubKind && a.TokenID == b.TokenID && a.PropKeyID == b.PropKeyID)
}

// SchemaTree returns the backing tree id definition id names in the newest
// version the transaction sees written (its own uncommitted CREATE
// included), 0 for a definition without one; false when id has no entry.
func (t *Tx[N, W]) SchemaTree(ctx context.Context, id uint32) (uint32, bool, error) {
	if t.done.Load() {
		return 0, false, ErrTxDone
	}
	v, ok, err := t.g.c.Schema.Head(ctx, id)
	if err != nil || !ok {
		return 0, false, storeerr.Map(err)
	}
	return v.Def.TreeID, true, nil
}

// SetSchemaState writes state st of definition id as part of the transaction
// (a new schema version, rolled back with it; D25 POPULATING → ONLINE or
// FAILED). Once the transaction commits, the registries follow: ONLINE
// clears the populating mark of the backing index (index.Indexes.MarkOnline),
// so readers use it; FAILED takes the constraint out of force and unregisters
// the backing index. Errors are those of record.SchemaStore.SetState.
//
// A definition left POPULATING when the store is closed or crashes — committed
// POPULATING and not made ONLINE in the same open — is dropped by the next
// open, before that open returns ([Graph.DropUnacknowledgedSchema], rmp
// #3752).
func (t *Tx[N, W]) SetSchemaState(ctx context.Context, id uint32, st record.SchemaState) (err error) {
	defer t.endWrite(&err)
	if err := t.ensureWriter(ctx); err != nil {
		return err
	}
	c := t.g.c
	head, ok, err := c.Schema.Head(ctx, id)
	if err != nil {
		return err
	}
	if !ok || head.Deleted() {
		return fmt.Errorf("%w: schema id %d", record.ErrSchemaNotFound, id)
	}
	if err := c.Schema.SetState(ctx, t.schemaWrite(), id, st); err != nil {
		return err
	}
	def := head.Def
	def.State = st
	t.schema = append(t.schema, schemaChange{def: def, state: true})
	return nil
}

// DropSchema drops definition id as part of the transaction (a DELETED schema
// version); once the transaction's commit is durable, and before it is
// published, the constraint is taken out of force and the property index
// unregistered. Purge of the committed drop
// (record.SchemaPurger) releases the backing tree and frees the text chain.
func (t *Tx[N, W]) DropSchema(ctx context.Context, id uint32) (err error) {
	defer t.endWrite(&err)
	if err := t.ensureWriter(ctx); err != nil {
		return err
	}
	def, ok, err := t.g.c.Schema.Committed(ctx, id)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: schema definition %d", record.ErrInvalidSchema, id)
	}
	if err := t.g.c.Schema.Drop(ctx, t.schemaWrite(), id); err != nil {
		return err
	}
	t.schema = append(t.schema, schemaChange{def: def, drop: true})
	return nil
}

// unapplyDrops takes the definitions the transaction drops out of the
// registries. The commit is durable and not yet published: from its publication
// on, a transaction may start that does not hold back the purge of the drop, and
// it must not find an index whose tree purge releases (rmp #3962). An older
// transaction that found the index before holds purge back until it ends. One
// that looks the index up afterwards scans instead, and a write that is no
// longer checked against a dropped UNIQUE constraint commits after the drop.
func (t *Tx[N, W]) unapplyDrops() {
	for i := range t.schema {
		if t.schema[i].drop {
			t.g.unregister(&t.schema[i].def)
		}
	}
}

// applySchema brings the registries in line with the other schema changes of
// the committed transaction, in commit order; its drops are applied already
// ([Tx.unapplyDrops]). A failure leaves the durable schema
// committed and the registry behind it: it is reported, and the next open
// loads the committed schema whole (Components.Start). ts is the
// transaction's commit timestamp, recorded on an index it makes ONLINE so
// that only snapshots that see that commit use the index
// (index.Indexes.MarkOnline, task 3444).
func (t *Tx[N, W]) applySchema(ctx context.Context, ts uint64) error {
	var errs []error
	c := t.g.c
	// register runs f for a definition the transaction created, unless another one has
	// dropped it since the publication: it finds nothing to remove then, and the
	// definition would stay registered for good.
	register := func(def *record.SchemaDef, f func() error) {
		if _, err := t.g.register(def.ID, f); err != nil {
			errs = append(errs, err)
		}
	}
	for _, ch := range t.schema {
		switch {
		case ch.drop:
			// Applied before the publication.
		case ch.state:
			switch ch.def.State {
			case record.SchemaOnline:
				if ch.def.TreeID != 0 {
					c.Indexes.MarkOnline(ch.def.TreeID, ts)
				}
			case record.SchemaFailed:
				t.g.unregister(&ch.def)
			}
		case ch.def.Kind == record.SchemaConstraint:
			// The tree is opened outside enterMu. It is there: the snapshot of this
			// transaction, still open, is older than any drop.
			var tree *btree.Tree
			pd, hasTree := treeDefOf(&ch.def)
			if hasTree && ch.def.State == record.SchemaPopulating {
				var err error
				if tree, err = c.Indexes.OpenTree(ctx, pd); err != nil {
					errs = append(errs, fmt.Errorf("paged: open backing index of constraint %q: %w", ch.def.Name, err))
					t.g.leave(ch.def.ID)
					continue
				}
			}
			register(&ch.def, func() error {
				if tree != nil {
					// Register the backing tree first, as populating: Add's own
					// Register then returns it unchanged, and no reader seeks
					// the index before its validation ends.
					if _, err := c.Indexes.EnrolPopulating(pd, tree); err != nil {
						return fmt.Errorf("paged: register backing index of constraint %q: %w", ch.def.Name, err)
					}
				}
				if _, err := c.Constraints.Add(ctx, ch.def); err != nil {
					return fmt.Errorf("paged: put constraint %q in force: %w", ch.def.Name, err)
				}
				return nil
			})
		case ch.def.State == record.SchemaOnline:
			register(&ch.def, func() error { return registerIndex(ctx, c.Indexes, ch.def) })
		}
	}
	if len(t.schema) > 0 {
		// After the registries: an engine that observes the new generation
		// reads the committed definitions this transaction changed.
		t.g.schemaGen.Add(1)
	}
	t.schema = t.schema[:0]
	return errors.Join(errs...)
}

// enter notes that definition id is on its way into the registries. The caller calls it
// before another transaction can drop the definition, or before it checks that the
// definition is still there, and later [Graph.register] or [Graph.leave].
func (g *Graph[N, W]) enter(id uint32) {
	g.enterMu.Lock()
	defer g.enterMu.Unlock()
	if g.entering == nil {
		g.entering = make(map[uint32]struct{})
	}
	g.entering[id] = struct{}{}
}

// leave forgets the note of enter.
func (g *Graph[N, W]) leave(id uint32) {
	g.enterMu.Lock()
	defer g.enterMu.Unlock()
	delete(g.entering, id)
}

// isEntering reports whether the note of enter stands: no transaction has dropped definition
// id. A caller that took a snapshot before it asks may use the definition's tree until it
// releases that snapshot: a drop commits after the snapshot then, so purge keeps the tree.
func (g *Graph[N, W]) isEntering(id uint32) bool {
	g.enterMu.Lock()
	defer g.enterMu.Unlock()
	_, ok := g.entering[id]
	return ok
}

// errDropped is the error of a build whose definition id was dropped meanwhile.
func errDropped(id uint32) error {
	return fmt.Errorf("%w: schema id %d was dropped during its build", record.ErrSchemaNotFound, id)
}

// register runs f, which puts definition id into the registries and waits for nothing, unless a transaction
// dropped the definition since enter; it reports whether f ran. Schema ids are never used
// again, so a note is that of this definition.
func (g *Graph[N, W]) register(id uint32, f func() error) (bool, error) {
	g.enterMu.Lock()
	defer g.enterMu.Unlock()
	if _, ok := g.entering[id]; !ok {
		return false, nil
	}
	delete(g.entering, id)
	return true, f()
}

// unregister takes definition def, dropped or failed, out of the registries, and keeps one
// that is on its way from coming in.
func (g *Graph[N, W]) unregister(def *record.SchemaDef) {
	g.enterMu.Lock()
	defer g.enterMu.Unlock()
	delete(g.entering, def.ID)
	unapplySchema(g.c, def)
}

// enterCreated notes the definitions the transaction created and [Tx.applySchema] will
// register, before the commit is published.
func (t *Tx[N, W]) enterCreated() {
	for i := range t.schema {
		ch := &t.schema[i]
		if !ch.drop && !ch.state && (ch.def.Kind == record.SchemaConstraint || ch.def.State == record.SchemaOnline) {
			t.g.enter(ch.def.ID)
		}
	}
}

// unapplySchema takes definition def out of the registries: a constraint out
// of force, then its backing index — or the property index — out of the
// registry, before purge drops the tree. Writers that loaded the registry
// earlier may still finish an insert, which the drop discards.
func unapplySchema(c *Components, def *record.SchemaDef) {
	if def.Kind == record.SchemaConstraint {
		c.Constraints.Remove(def.ID)
	}
	if def.TreeID != 0 {
		c.Indexes.Unregister(def.TreeID)
	}
}
