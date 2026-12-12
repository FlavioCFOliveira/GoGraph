package paged

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// indexbuild.go — online index builds and constraint validation of the paged
// engine (sprint 382 task 3444; docs/storage-format-v1.md §12.3, §12.6,
// §15.6; decisions D9a, D10a, D17a, D25).
//
// # Property index ([Graph.CreateIndex], [Graph.PopulateIndex])
//
//  1. DDL transaction: the definition is created POPULATING with its backing
//     tree (Tx.CreateSchema: tree id allocated and named by the SCHEMA
//     version, then the empty tree created). Nothing registers it, so no
//     writer touches the tree.
//  2. Bulk phase: one sequential scan at one pinned snapshot S through the
//     kernel's scan cursors (store/kernel NodeCursor/RelCursor.Scan, which
//     read through the page cache's BulkRead ring), the entries externally
//     sorted under the shared memory budget (indexsort.go), the tree built
//     bottom-up (btree.Tree.BulkLoad, PostgreSQL REL_18_7 nbtsort.c).
//  3. The index is registered as populating (index.Indexes.RegisterPopulating):
//     every writer whose maintenance runs after this maintains it
//     (indexmaint.go); no reader seeks it (store/kernel FindIndex).
//  4. A state transaction (POPULATING → POPULATING) commits at ts B; the
//     build waits until no snapshot older than B is registered
//     ([Graph.awaitSnapshotsFrom]). Every transaction whose maintenance may
//     have run before step 3 started before B, so it has ended: its writes
//     are committed (or rolled back) and visible to any later snapshot.
//  5. Catch-up: a second scan, in bounded id-range transactions, inserts the
//     entry of every value the newest committed state holds; an entry the
//     bulk phase already wrote is not written again (PropIndex.Insert finds
//     it). This covers every write committed after S that step 3 did not
//     reach; PostgreSQL CREATE INDEX CONCURRENTLY's validation scan is the
//     prior art (insight only).
//  6. DDL transaction: the definition becomes ONLINE; once it commits the
//     populating mark is cleared and readers use the index.
//
// The correctness of the result never depends on step 2: when the tree is
// not empty (a populating index registered again at open after a crash,
// whose writers already inserted entries) BulkLoad refuses
// (btree.ErrNotEmpty) and step 5 inserts everything.
//
// Entries of versions superseded between S and step 3 stay as stale
// candidates (D9a: every seek rechecks them); purge removes the entries of
// versions retired after step 3.
//
// # Constraint ([Graph.CreateConstraint])
//
// A constraint is put in force when its POPULATING definition commits
// (index.Constraints.Add, task 3441: writers running during validation
// already respect it; a UNIQUE backing index is registered populating
// first). After the wait of step 4 for that commit, the pre-existing data is
// validated at the newest committed state: UNIQUE by inserting every value
// through index.Constraints.InsertUnique in bounded id-range transactions
// (a duplicate is a violation; a transaction it waits for is waited out by
// Graph.Update, which then re-runs the batch), NOT NULL and PROPERTY TYPE by
// index.Constraints.CheckEntity. The definition then becomes ONLINE. A
// violation, or any failure, drops the definition: a failed CREATE leaves no
// constraint and no index.
//
// # Bounds and blocking
//
// The sort's memory is charged to the store's budget (an overrun fails the
// build with the budget's typed error, wrapped); each catch-up or validation
// transaction covers at most buildBatchIDs ids, which bounds its undo. The
// builds block on page I/O, the budget's admission, the snapshot wait and
// the transactions' waits, all honouring ctx. A build must not be called
// while its caller holds a snapshot or a transaction of the same graph: the
// wait of step 4 would wait for the caller itself (until ctx ends).

// Errors of index builds.
var (
	// ErrInvalidSchemaSpec reports an [IndexSpec] or [ConstraintSpec] the
	// store refuses.
	ErrInvalidSchemaSpec = errors.New("paged: invalid index or constraint specification")
	// ErrNotPopulating reports a [Graph.PopulateIndex] of a definition that
	// is not a POPULATING property index.
	ErrNotPopulating = errors.New("paged: schema definition is not a populating property index")
)

const (
	// buildBatchIDs bounds the entity ids one catch-up or validation
	// transaction scans: its undo is at most that many index inserts.
	buildBatchIDs = 1024
	// buildCheckEvery is the scan stride between two ctx checks.
	buildCheckEvery = 1024
	// buildAdmissionWait bounds the wait for the build's memory admission.
	buildAdmissionWait = 5 * time.Second
	// snapshotWaitFloor and snapshotWaitCeiling bound the back-off of
	// [Graph.awaitSnapshotsFrom].
	snapshotWaitFloor   = 50 * time.Microsecond
	snapshotWaitCeiling = 10 * time.Millisecond
)

// IndexSpec describes an index to create: a property index (Token and
// PropKey set; one ordered tree serves every kind, D10a) or a lookup index
// (Token and PropKey empty: the token indexes, always maintained, serve it).
// It is a plain value.
type IndexSpec struct {
	// Name is the index name.
	Name string
	// Token is the label (nodes) or relationship type (relationships).
	Token string
	// PropKey is the indexed property key.
	PropKey string
	// Entity is the entity kind.
	Entity record.SchemaEntity
	// Kind is the index kind, numbered as cypher.IndexKind (§12.3 subKind:
	// 1 hash, 2 btree, 3 relationship hash, 4 relationship btree,
	// 5 relationship lookup, 6 BSI).
	Kind uint8
}

// ConstraintSpec describes a constraint to create. It is a plain value.
type ConstraintSpec struct {
	// Name is the constraint name.
	Name string
	// Token is the label (nodes) or relationship type (relationships).
	Token string
	// PropKey is the constrained property key.
	PropKey string
	// TypeText is the declared type of a PROPERTY TYPE constraint.
	TypeText string
	// Entity is the entity kind.
	Entity record.SchemaEntity
	// Kind is the constraint kind.
	Kind index.ConstraintKind
}

// CreateIndex creates the index spec describes and returns its schema id once
// it is ONLINE. A property index is built online (see the file comment):
// concurrent writers run throughout and maintain it; the DDL transactions
// and the catch-up transactions are bounded write transactions of
// [Graph.Update]. A lookup index is ONLINE at once. Tokens spec names are
// created when new (D22).
//
// On any failure — ctx, the budget, I/O, the store — the definition is
// dropped (a failed CREATE leaves nothing) and the error returned, joined
// with the drop's error when that fails too. It must not be called while the
// caller holds a snapshot or a transaction of g.
func (g *Graph[N, W]) CreateIndex(ctx context.Context, spec IndexSpec) (uint32, error) {
	def, err := g.indexDef(ctx, &spec)
	if err != nil {
		return 0, err
	}
	var id uint32
	if err := g.Update(ctx, func(tx *Tx[N, W]) error {
		var cerr error
		id, cerr = tx.CreateSchema(ctx, def)
		return cerr
	}); err != nil {
		return 0, err
	}
	if def.State == record.SchemaOnline {
		return id, nil
	}
	if err := g.PopulateIndex(ctx, id); err != nil {
		return 0, errors.Join(err, g.dropFailed(ctx, id))
	}
	return id, nil
}

// indexDef validates spec and returns its POPULATING (property index) or
// ONLINE (lookup index) definition, creating its tokens.
func (g *Graph[N, W]) indexDef(ctx context.Context, spec *IndexSpec) (record.SchemaDef, error) {
	def := record.SchemaDef{Name: spec.Name, Kind: record.SchemaIndex, Entity: spec.Entity, SubKind: spec.Kind, PropKeyID: record.NoPropKey}
	switch {
	case spec.Entity != record.SchemaNodes && spec.Entity != record.SchemaRelationships:
		return def, fmt.Errorf("%w: entity %d", ErrInvalidSchemaSpec, spec.Entity)
	case spec.Name == "":
		return def, fmt.Errorf("%w: an index needs a name", ErrInvalidSchemaSpec)
	case (spec.Token == "") != (spec.PropKey == "") && spec.PropKey != "":
		return def, fmt.Errorf("%w: a property index needs its label or relationship type", ErrInvalidSchemaSpec)
	}
	if err := g.schemaTokens(ctx, &def, spec.Token, spec.PropKey); err != nil {
		return def, err
	}
	def.State = record.SchemaOnline
	if def.PropKeyID != record.NoPropKey {
		def.State = record.SchemaPopulating
	}
	// The store's own checks (kind range, text bounds) run in CreateSchema.
	return def, nil
}

// schemaTokens sets def's scoping token and property key from their names,
// creating tokens when new (D22: never undone).
func (g *Graph[N, W]) schemaTokens(ctx context.Context, def *record.SchemaDef, token, propKey string) error {
	ts := g.c.Tokens
	if token != "" {
		kind := record.TokenLabel
		if def.Entity == record.SchemaRelationships {
			kind = record.TokenRelType
		}
		id, err := ts.Create(ctx, kind, token)
		if err != nil {
			return err
		}
		def.TokenID = id
	}
	if propKey != "" {
		id, err := ts.Create(ctx, record.TokenPropKey, propKey)
		if err != nil {
			return err
		}
		def.PropKeyID = id
	}
	return nil
}

// PopulateIndex builds the POPULATING property index schema id and makes it
// ONLINE (steps 2–6 of the file comment). [Graph.CreateIndex] runs it; the
// engine may also run it — never on the open path — for a POPULATING index a
// crash interrupted. It fails with ErrNotPopulating for any other definition,
// and with the errors of the scan, the sort, the budget, the tree and the
// transactions; the definition then stays POPULATING (unused by readers) for
// the caller to drop or populate again.
func (g *Graph[N, W]) PopulateIndex(ctx context.Context, id uint32) error {
	c := g.c
	def, ok, err := c.Schema.Committed(ctx, id)
	if err != nil {
		return err
	}
	pd, hasTree := treeDefOf(&def)
	if !ok || def.Kind != record.SchemaIndex || def.State != record.SchemaPopulating || !hasTree {
		return fmt.Errorf("%w: schema id %d", ErrNotPopulating, id)
	}
	if err := g.bulkPhase(ctx, pd); err != nil {
		return err
	}
	p, err := c.Indexes.RegisterPopulating(ctx, pd)
	if err != nil {
		return err
	}
	ts, err := g.UpdateTS(ctx, func(tx *Tx[N, W]) error {
		return tx.SetSchemaState(ctx, id, record.SchemaPopulating)
	})
	if err != nil {
		return err
	}
	if err := g.awaitSnapshotsFrom(ctx, ts); err != nil {
		return err
	}
	if err := g.eachEntityBatch(ctx, pd, func(ctx context.Context, tx *Tx[N, W], ent uint64, v lpg.PropertyValue) error {
		return tx.insertEntry(ctx, p, v, ent)
	}); err != nil {
		return err
	}
	return g.Update(ctx, func(tx *Tx[N, W]) error {
		return tx.SetSchemaState(ctx, id, record.SchemaOnline)
	})
}

// bulkPhase fills the empty tree of pd from one scan at a pinned snapshot,
// sorted and bulk-loaded. A tree that is not empty is left to the catch-up.
func (g *Graph[N, W]) bulkPhase(ctx context.Context, pd index.PropDef) (err error) {
	c := g.c
	tree, err := c.Directory.Open(ctx, pd.TreeID)
	if err != nil {
		return err
	}
	var mem *memtrack.Local
	if c.Budget != nil {
		bctx, stmt, berr := c.Budget.Pool().Begin(ctx, sortChunkBytes, buildAdmissionWait, 0)
		if berr != nil {
			return fmt.Errorf("paged: index build memory: %w", berr)
		}
		defer stmt.Close()
		ctx = bctx
		mem = new(memtrack.Local)
		mem.Bind(stmt)
		defer mem.Close()
	}
	s := newKeySorter(c.Files.Dir(), mem, sortChunkBytes)
	defer func() {
		if rerr := s.release(); err == nil {
			err = rerr
		}
	}()
	slot, snap := g.pin()
	var key []byte
	err = g.scanEntities(ctx, pd, snap, 0, 0, func(id uint64, v lpg.PropertyValue) error {
		var flags btree.EntryFlags
		var kerr error
		key, flags, kerr = index.AppendEntryKey(key[:0], v, id)
		if kerr != nil {
			return fmt.Errorf("paged: index entry of entity %d: %w", id, kerr)
		}
		return s.add(key, flags)
	})
	g.unpin(slot)
	if err != nil {
		return err
	}
	entries, err := s.sorted(ctx)
	if err != nil {
		return err
	}
	if err := tree.BulkLoad(ctx, entries); err != nil && !errors.Is(err, btree.ErrNotEmpty) {
		return fmt.Errorf("paged: bulk load index tree %d: %w", pd.TreeID, err)
	}
	return nil
}

// scanEntities calls fn for every entity of pd's kind, with id in
// [from, to) (to = 0: no bound), that carries pd's token and holds pd's
// property at snapshot s, in ascending id order. Nodes and relationships
// are read through the kernel's scan cursors (BulkRead ring).
func (g *Graph[N, W]) scanEntities(ctx context.Context, pd index.PropDef, s mvcc.Snapshot, from, to uint64, fn func(id uint64, v lpg.PropertyValue) error) error {
	k := g.c.Kernel
	pc := k.PropertyCursor()
	defer pc.Close()
	visit := func(id uint64) error {
		found, err := pc.Find(pd.PropKey)
		if err != nil || !found {
			return err
		}
		v, err := pc.Value()
		if err != nil {
			return err
		}
		return fn(id, v)
	}
	n := 0
	tick := func() error {
		n++
		if n%buildCheckEvery == 0 {
			return ctx.Err()
		}
		return nil
	}
	if pd.Entity == index.EntityNode {
		nc := k.NodeCursor()
		defer nc.Close()
		nc.Scan(ctx, s, from, to)
		for nc.Next() {
			if err := tick(); err != nil {
				return err
			}
			has, err := nc.HasLabel(pd.Token)
			if err != nil {
				return err
			}
			if !has {
				continue
			}
			if err := nc.Properties(pc); err != nil {
				return err
			}
			if err := visit(nc.ID()); err != nil {
				return err
			}
		}
		return nc.Err()
	}
	rc := k.RelCursor()
	defer rc.Close()
	rc.Scan(ctx, s, from, to)
	for rc.Next() {
		if err := tick(); err != nil {
			return err
		}
		if rc.Type() != pd.Token {
			continue
		}
		if err := rc.Properties(pc); err != nil {
			return err
		}
		if err := visit(rc.ID()); err != nil {
			return err
		}
	}
	return rc.Err()
}

// eachEntityBatch calls fn, inside bounded write transactions of
// [Graph.Update], for every entity of pd's kind that carries pd's token and
// holds pd's property at the transaction's snapshot: ids in ranges of
// buildBatchIDs from 0 to the id high-water read now (an id allocated later
// belongs to a transaction that started after the caller's wait, whose own
// maintenance covers it). A batch Update re-runs scans its range again at
// its new snapshot.
func (g *Graph[N, W]) eachEntityBatch(ctx context.Context, pd index.PropDef, fn func(ctx context.Context, tx *Tx[N, W], id uint64, v lpg.PropertyValue) error) error {
	hw := g.c.Kernel.NodeIDHighWater()
	if pd.Entity == index.EntityRel {
		hw = g.c.RelIDs.HighWater()
	}
	for from := uint64(0); from < hw; from += buildBatchIDs {
		to := min(from+buildBatchIDs, hw)
		if err := g.Update(ctx, func(tx *Tx[N, W]) error {
			return g.scanEntities(ctx, pd, tx.Snapshot(), from, to, func(id uint64, v lpg.PropertyValue) error {
				return fn(ctx, tx, id, v)
			})
		}); err != nil {
			return err
		}
	}
	return nil
}

// awaitSnapshotsFrom waits until no snapshot that started before ts is
// registered in the horizon: every transaction that began before the commit
// at ts was published has ended. It polls the horizon with a bounded
// back-off and returns ctx's error when ctx ends first.
func (g *Graph[N, W]) awaitSnapshotsFrom(ctx context.Context, ts uint64) error {
	delay := snapshotWaitFloor
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		if g.c.Horizon.Oldest(g.c.Clock.ReadTS()) >= ts {
			return nil
		}
		if timer == nil {
			timer = time.NewTimer(delay)
		} else {
			timer.Reset(delay)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
		delay = min(2*delay, snapshotWaitCeiling)
	}
}

// CreateConstraint creates the constraint spec describes and returns its
// schema id once the pre-existing data is validated and the definition is
// ONLINE (see the file comment). A violation by the pre-existing data is
// returned as the *index.ConstraintError of the store (or the error of the
// UNIQUE insert); the definition is then dropped, as on any failure. It must
// not be called while the caller holds a snapshot or a transaction of g.
func (g *Graph[N, W]) CreateConstraint(ctx context.Context, spec ConstraintSpec) (uint32, error) {
	switch {
	case spec.Entity != record.SchemaNodes && spec.Entity != record.SchemaRelationships:
		return 0, fmt.Errorf("%w: entity %d", ErrInvalidSchemaSpec, spec.Entity)
	case spec.Name == "" || spec.Token == "" || spec.PropKey == "":
		return 0, fmt.Errorf("%w: a constraint needs a name, a label or relationship type and a property key", ErrInvalidSchemaSpec)
	case spec.Kind != index.ConstraintUnique && spec.Kind != index.ConstraintNotNull && spec.Kind != index.ConstraintPropertyType:
		return 0, fmt.Errorf("%w: constraint kind %d", ErrInvalidSchemaSpec, spec.Kind)
	case (spec.TypeText != "") != (spec.Kind == index.ConstraintPropertyType):
		return 0, fmt.Errorf("%w: a type text belongs to a PROPERTY TYPE constraint only", ErrInvalidSchemaSpec)
	}
	def := record.SchemaDef{
		Name: spec.Name, TypeText: spec.TypeText, Kind: record.SchemaConstraint, Entity: spec.Entity,
		SubKind: uint8(spec.Kind), State: record.SchemaPopulating, PropKeyID: record.NoPropKey,
	}
	if err := g.schemaTokens(ctx, &def, spec.Token, spec.PropKey); err != nil {
		return 0, err
	}
	var id uint32
	ts, err := g.UpdateTS(ctx, func(tx *Tx[N, W]) error {
		var cerr error
		id, cerr = tx.CreateSchema(ctx, def)
		return cerr
	})
	if err != nil {
		if ts == 0 {
			return 0, err
		}
		// Committed, but not put in force: drop it.
		return 0, errors.Join(err, g.dropFailed(ctx, id))
	}
	if err := g.validateConstraint(ctx, id, ts); err != nil {
		return 0, errors.Join(err, g.dropFailed(ctx, id))
	}
	return id, nil
}

// validateConstraint validates the pre-existing data against constraint id,
// in force since the commit at ts, then makes it ONLINE.
func (g *Graph[N, W]) validateConstraint(ctx context.Context, id uint32, ts uint64) error {
	c := g.c
	k, ok := c.Constraints.ByID(id)
	if !ok {
		return fmt.Errorf("paged: constraint %d is not in force", id)
	}
	if err := g.awaitSnapshotsFrom(ctx, ts); err != nil {
		return err
	}
	pd := index.PropDef{Token: k.Token, PropKey: k.PropKey, Entity: k.Entity}
	if k.Kind == index.ConstraintUnique {
		pd.TreeID = k.Index.Def().TreeID
		if err := g.eachEntityBatch(ctx, pd, func(ctx context.Context, tx *Tx[N, W], ent uint64, v lpg.PropertyValue) error {
			return tx.insertEntry(ctx, k.Index, v, ent)
		}); err != nil {
			return err
		}
	} else if err := g.checkExisting(ctx, k); err != nil {
		return err
	}
	return g.Update(ctx, func(tx *Tx[N, W]) error {
		return tx.SetSchemaState(ctx, id, record.SchemaOnline)
	})
}

// checkExisting checks every entity carrying k's token at a pinned snapshot
// of the newest committed state against the NOT NULL and PROPERTY TYPE
// constraints of its tokens (index.Constraints.CheckEntity). An entity that
// lacks the property is checked too: NOT NULL requires it.
func (g *Graph[N, W]) checkExisting(ctx context.Context, k *index.Constraint) error {
	c := g.c
	slot, snap := g.pin()
	defer g.unpin(slot)
	kc := c.Kernel
	n := 0
	check := func(id uint64) error {
		n++
		if n%buildCheckEvery == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		return c.Constraints.CheckEntity(ctx, k.Entity, id, snap)
	}
	if k.Entity == index.EntityNode {
		cur := kc.LabelScanCursor()
		defer cur.Close()
		cur.InitLabel(ctx, snap, k.Token, 0, 0)
		for cur.Next() {
			if err := check(cur.ID()); err != nil {
				return err
			}
		}
		return cur.Err()
	}
	cur := kc.LabelScanCursor()
	defer cur.Close()
	cur.InitRelType(ctx, snap, k.Token, 0, 0)
	for cur.Next() {
		if err := check(cur.ID()); err != nil {
			return err
		}
	}
	return cur.Err()
}

// dropFailed drops definition id after a failed build or validation, whatever
// ctx's state: a failed CREATE leaves nothing.
func (g *Graph[N, W]) dropFailed(ctx context.Context, id uint32) error {
	ctx = context.WithoutCancel(ctx)
	if err := g.Update(ctx, func(tx *Tx[N, W]) error { return tx.DropSchema(ctx, id) }); err != nil {
		return fmt.Errorf("paged: drop failed schema definition %d: %w", id, err)
	}
	return nil
}
