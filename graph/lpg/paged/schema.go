package paged

import (
	"context"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// schemaChange is a schema definition a transaction created or dropped; the
// registries (constraints, property indexes) follow it once the transaction
// has committed (D25: schema changes commit or roll back with their DDL
// transaction).
type schemaChange struct {
	def  record.SchemaDef
	drop bool
}

// schemaWrite returns the transaction's schema write descriptor.
func (t *Tx[N, W]) schemaWrite() *record.SchemaWrite {
	return &record.SchemaWrite{Tx: t.utx, Chain: t.utx.ChainUndo(), Hint: t.ukw.Hint, CID: t.cid.Load()}
}

// CreateSchema creates the index or constraint definition def in the schema
// store as part of the transaction (an INSERTED schema version, rolled back
// with it) and returns its schema id; def.ID is assigned here. Its backing
// tree, when def names one (def.TreeID), is the caller's (index builds and
// DDL, tasks 3444 and 3458). Once the transaction commits, a constraint is
// put in force (index.Constraints.Add) and a property index registered
// (index.Indexes.Register).
func (t *Tx[N, W]) CreateSchema(ctx context.Context, def record.SchemaDef) (uint32, error) {
	if err := t.ensureWriter(ctx); err != nil {
		return 0, err
	}
	id, err := t.g.c.Schema.NextID(ctx)
	if err != nil {
		return 0, err
	}
	def.ID = id
	if err := t.g.c.Schema.Create(ctx, t.schemaWrite(), def); err != nil {
		return 0, err
	}
	t.schema = append(t.schema, schemaChange{def: def})
	return id, nil
}

// DropSchema drops definition id as part of the transaction (a DELETED schema
// version); once the transaction commits, the constraint is taken out of force
// and the property index unregistered. Purge of the committed drop
// (record.SchemaPurger) releases the backing tree and frees the text chain.
func (t *Tx[N, W]) DropSchema(ctx context.Context, id uint32) error {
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

// applySchema brings the registries in line with the schema changes of the
// committed transaction, in commit order. A failure leaves the durable schema
// committed and the registry behind it: it is reported, and the next open
// loads the committed schema whole (Components.Start).
func (t *Tx[N, W]) applySchema(ctx context.Context) error {
	var errs []error
	c := t.g.c
	for _, ch := range t.schema {
		switch {
		case ch.drop && ch.def.Kind == record.SchemaConstraint:
			c.Constraints.Remove(ch.def.ID)
			if ch.def.TreeID != 0 {
				// A UNIQUE constraint registered its backing index
				// (index.Constraints.Add); purge of the drop releases the
				// tree, so no writer may keep maintaining it.
				c.Indexes.Unregister(ch.def.TreeID)
			}
		case ch.drop:
			if pd, ok := propDefOf(ch.def); ok {
				c.Indexes.Unregister(pd.TreeID)
			}
		case ch.def.Kind == record.SchemaConstraint:
			if _, err := c.Constraints.Add(ctx, ch.def); err != nil {
				errs = append(errs, fmt.Errorf("paged: put constraint %q in force: %w", ch.def.Name, err))
			}
		default:
			if err := registerIndex(ctx, c.Indexes, ch.def); err != nil {
				errs = append(errs, err)
			}
		}
	}
	t.schema = t.schema[:0]
	return errors.Join(errs...)
}
