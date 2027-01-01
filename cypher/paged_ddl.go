package cypher

// paged_ddl.go — engine construction, schema statements, schema listings and
// statistics wiring of the store-backed (paged) engine (sprint 382 task 3458,
// catalogue need N75).
//
// # Construction
//
// A store-backed engine is built over the lpg.Graph whose storage backend is a
// graph/lpg/paged Graph (store.Open on a paged directory). Construction reads
// no graph data: the planner catalogue (the index manager, the constraint
// registry and the index-definition registry, which the planner's access-path
// recognisers consult) is loaded from the store's ONLINE schema definitions —
// O(definitions), one token resolution per name — and the statistics are
// bound to the store's persisted set, loaded on the planner's first lookup
// (stats.Store.EnsureLoaded). No constraint is re-registered from recovery,
// no index is hydrated or backfilled, and no count is recomputed: the store
// enforces its constraints, maintains its indexes with the records, and keeps
// its counts durable.
//
// The catalogue entries are descriptors. On the paged engine every seek reads
// the store's B+tree (exec.PagedPropIndex) and every count the durable count
// store or the store's index; the in-memory index objects registered here are
// never populated (their backfills are no-ops on a paged view) and only tell
// the planner which access paths exist and of which kind.
//
// # Schema statements
//
// CREATE INDEX / CREATE CONSTRAINT run the store's online build or validation
// (paged.Graph.CreateIndex, paged.Graph.CreateConstraint): concurrent readers
// and writers run throughout, and the call returns once the definition is
// ONLINE. Only then is the catalogue entry registered, so the planner never
// chooses an index the store cannot serve. DROP removes the catalogue entry
// first (the planner stops choosing it), then drops the definition in one
// storage transaction; a failed drop restores the entry.
//
// The store's builds wait until every snapshot older than their fences has
// ended, so they must not run while their caller holds a snapshot or a
// transaction of the same graph. Inside an explicit transaction a schema
// statement is refused before it gets here (ExplicitTx.Exec: schema and data
// changes are not mixed in one transaction, as in Neo4j). An autocommit schema
// statement issued while the same caller keeps an explicit transaction of this
// graph open elsewhere waits for that transaction to end, bounded by ctx.
//
// The schema statements of one engine serialise on Engine.pagedDDL, so a name
// check, the store call and the catalogue registration form one step against
// the other schema statements; no reader or writer is excluded. The step begins with
// the schema changes other engines have made (Engine.catchUpPagedSchema). The catalogue
// mutations themselves run under the schema gate, briefly, as on the in-memory
// engine.
//
// # Listings
//
// SHOW INDEXES and SHOW CONSTRAINTS read the store's schema definitions, with
// their real state (POPULATING, ONLINE, FAILED), in the column shape of the
// in-memory engine's listings (show.go).

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/relprop"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/stats"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/commitfate"
	cmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/proptype"
	"github.com/FlavioCFOliveira/GoGraph/internal/waitstate"
	pagedindex "github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Index kinds as the paged schema stores them (record.SchemaDef.SubKind,
// storage format §12.3), numbered as [IndexKind].
const (
	pagedIndexHash    = uint8(IndexKindHash)
	pagedIndexBTree   = uint8(IndexKindBTree)
	pagedIndexRelHash = uint8(IndexKindRelationshipHash)
	pagedIndexRelTree = uint8(IndexKindRelationshipBTree)
	pagedIndexLookup  = uint8(IndexKindRelationshipLookup)
	pagedIndexBSI     = uint8(IndexKindBSI)
)

// errPagedStatsUnavailable reports a statistics refresh on a store-backed
// engine whose statistics store could not be opened at construction.
var errPagedStatsUnavailable = errors.New("cypher: the paged store's statistics are unavailable on this engine")

// initPaged runs the construction steps of a store-backed engine: the DDL
// serialiser, the statistics binding and the catalogue load. A failure of
// either of the last two is logged and leaves the engine serviceable — without
// statistics, or without the catalogue entry of a definition, the planner keeps
// scan plans, which are correct.
func (e *Engine) initPaged(pg *paged.Graph[string, float64]) {
	e.pagedDDL = make(chan struct{}, 1)
	c := pg.Components()
	if c.Stats != nil && c.Budget != nil {
		// One account per store, shared by every engine over it
		// (paged.Graph.PlannerStatsAccount): a per-engine account would
		// collide on its name, and account names form a closed set.
		acct, err := pg.PlannerStatsAccount()
		if err == nil {
			e.pagedStats, err = stats.NewStore(stats.StoreConfig[expr.Value]{
				Persisted: c.Stats,
				Converter: statsValueConverter{},
				Account:   acct,
			})
		}
		if err != nil {
			slog.Default().Warn("cypher: paged statistics unavailable; the planner runs without statistics",
				slog.String("error", err.Error()))
		}
	}
	// The engine is not published yet: the catalogue is loaded without the
	// schema gate. Construction has no caller context. The generation is
	// read BEFORE the schema, so a definition committed during the load is
	// caught by the first statement's resync (syncPagedSchema).
	ctx := context.Background()
	e.pagedSchemaSeen.Store(pg.SchemaGeneration())
	for def, err := range c.Schema.All(ctx) {
		if err != nil {
			slog.Default().Warn("cypher: reading the paged schema failed; the planner catalogue is incomplete",
				slog.String("error", err.Error()))
			return
		}
		if def.State != record.SchemaOnline {
			continue
		}
		if err := e.registerPagedDef(ctx, pg, &def, true); err != nil {
			slog.Default().Warn("cypher: a paged schema definition is not in the planner catalogue",
				slog.String("name", def.Name), slog.String("error", err.Error()))
		}
	}
}

// registerPagedDef registers the catalogue entry of the ONLINE definition def.
// A relationship constraint, which the Cypher DDL cannot express, has none.
// invalidate is passed to [Engine.registerPagedIndexCatalogue] for an index.
func (e *Engine) registerPagedDef(ctx context.Context, pg *paged.Graph[string, float64], def *record.SchemaDef, invalidate bool) error {
	token, prop, err := pagedDefNames(ctx, pg.Tokens(), def)
	if err != nil {
		return err
	}
	if def.Kind == record.SchemaIndex {
		p, ok := pagedIndexIR(def, token, prop)
		if !ok {
			return fmt.Errorf("cypher: paged index %q has unknown kind %d", def.Name, def.SubKind)
		}
		return e.registerPagedIndexCatalogue(p, invalidate)
	}
	if def.Entity != record.SchemaNodes {
		return nil
	}
	kind, ok := execKindOfPaged(pagedindex.ConstraintKind(def.SubKind))
	if !ok {
		return fmt.Errorf("cypher: paged constraint %q has unknown kind %d", def.Name, def.SubKind)
	}
	return e.registerPagedConstraintCatalogue(def.Name, token, prop, kind, def.TypeText)
}

// pagedDefNames resolves the scoping token and the property key of def to
// their names; an absent token or key yields "".
func pagedDefNames(ctx context.Context, ts *record.TokenStore, def *record.SchemaDef) (token, prop string, err error) {
	kind := record.TokenLabel
	if def.Entity == record.SchemaRelationships {
		kind = record.TokenRelType
	}
	if def.TokenID != 0 {
		if token, _, err = ts.Resolve(ctx, kind, def.TokenID); err != nil {
			return "", "", fmt.Errorf("cypher: resolve token of schema %q: %w", def.Name, err)
		}
	}
	if def.PropKeyID != record.NoPropKey {
		if prop, _, err = ts.Resolve(ctx, record.TokenPropKey, def.PropKeyID); err != nil {
			return "", "", fmt.Errorf("cypher: resolve property key of schema %q: %w", def.Name, err)
		}
	}
	return token, prop, nil
}

// pagedIndexIR returns the CREATE INDEX statement def describes.
func pagedIndexIR(def *record.SchemaDef, token, prop string) (*ir.CreateIndex, bool) {
	p := &ir.CreateIndex{Name: def.Name, Label: token, Property: prop, Entity: ir.EntityNode}
	switch def.SubKind {
	case pagedIndexHash:
		p.Type = ir.IndexTypeHash
	case pagedIndexBTree:
		p.Type = ir.IndexTypeBTree
	case pagedIndexBSI:
		p.Type = ir.IndexTypeBSI
	case pagedIndexRelHash:
		p.Type, p.Entity = ir.IndexTypeHash, ir.EntityRelationship
	case pagedIndexRelTree:
		p.Type, p.Entity = ir.IndexTypeBTree, ir.EntityRelationship
	case pagedIndexLookup:
		p.Type, p.Entity = ir.IndexTypeLookup, ir.EntityRelationship
	default:
		return nil, false
	}
	return p, true
}

// pagedIndexSpec returns the store's specification of the index p creates.
func pagedIndexSpec(p *ir.CreateIndex) paged.IndexSpec {
	spec := paged.IndexSpec{Name: p.Name, Token: p.Label, PropKey: p.Property, Entity: record.SchemaNodes}
	if p.Entity == ir.EntityRelationship {
		spec.Entity = record.SchemaRelationships
		switch p.Type {
		case ir.IndexTypeLookup:
			// The relationship-type token index serves it: no scoping token
			// and no property key (paged.IndexSpec).
			spec.Token, spec.PropKey, spec.Kind = "", "", pagedIndexLookup
		case ir.IndexTypeBTree:
			spec.Kind = pagedIndexRelTree
		default:
			spec.Kind = pagedIndexRelHash
		}
		return spec
	}
	switch p.Type {
	case ir.IndexTypeBTree:
		spec.Kind = pagedIndexBTree
	case ir.IndexTypeBSI:
		spec.Kind = pagedIndexBSI
	default:
		spec.Kind = pagedIndexHash
	}
	return spec
}

// execKindOfPaged maps a store constraint kind to the engine's.
func execKindOfPaged(k pagedindex.ConstraintKind) (exec.ConstraintKind, bool) {
	switch k {
	case pagedindex.ConstraintUnique:
		return exec.ConstraintUnique, true
	case pagedindex.ConstraintNotNull:
		return exec.ConstraintNotNull, true
	case pagedindex.ConstraintPropertyType:
		return exec.ConstraintPropertyType, true
	}
	return 0, false
}

// pagedKindOfExec maps an engine constraint kind to the store's.
func pagedKindOfExec(k exec.ConstraintKind) pagedindex.ConstraintKind {
	switch k {
	case exec.ConstraintNotNull:
		return pagedindex.ConstraintNotNull
	case exec.ConstraintPropertyType:
		return pagedindex.ConstraintPropertyType
	}
	return pagedindex.ConstraintUnique
}

// registerPagedIndexCatalogue registers the catalogue descriptor of the index
// p describes — the in-memory index of its kind (with the numeric companion a
// node hash or btree index carries), never populated on the paged engine — and
// records its definition, then, when invalidate is set, invalidates the cached
// plans. An index already registered under p's name is left as it is.
//
// The reconciliation with a schema change made through another engine
// (syncPagedSchema) passes invalidate false: every plan-cache decision that
// depends on the catalogue is filed under the [index.Manager.CatalogEpoch] it
// was derived at and re-derived once the epoch advances (rmp #3099, #3329), so
// a cached plan stays valid across that change. A schema statement of this engine
// passes true.
func (e *Engine) registerPagedIndexCatalogue(p *ir.CreateIndex, invalidate bool) error {
	idxMgr := e.idxMgr
	if _, err := idxMgr.GetIndex(p.Name); err == nil {
		// The descriptor is in this engine's index manager already. Every engine
		// has a manager and a definition registry of its own; here they are made
		// to agree when the registry lacks the definition.
		if _, recorded := e.indexDefReg.get(p.Name); !recorded {
			e.recordPagedIndexDef(p)
			e.invalidatePlansIf(invalidate)
		}
		return nil
	}
	view := e.g.ReadAt(nil)
	if p.Entity == ir.EntityRelationship {
		kind := relKindOfIR(p.Type)
		if err := idxMgr.CreateIndex(p.Name, relprop.New(kind, p.Label, p.Property)); err != nil {
			return fmt.Errorf("exec: CreateIndex %q: %w", p.Name, err)
		}
		e.recordPagedIndexDef(p)
		e.invalidatePlansIf(invalidate)
		return nil
	}
	var sub index.Subscriber
	switch p.Type {
	case ir.IndexTypeBSI:
		idx, err := newBoundNodeBSIIndex(view, p.Label, p.Property)
		if err != nil {
			return fmt.Errorf("exec: CreateIndex %q: %w", p.Name, err)
		}
		sub = idx
	case ir.IndexTypeBTree:
		idx, err := newBoundNodeBTreeIndex(view, p.Label, p.Property)
		if err != nil {
			return fmt.Errorf("exec: CreateIndex %q: %w", p.Name, err)
		}
		sub = idx
	default:
		idx, err := newBoundNodeHashIndex(view, p.Label, p.Property)
		if err != nil {
			return fmt.Errorf("exec: CreateIndex %q: %w", p.Name, err)
		}
		sub = idx
	}
	if err := idxMgr.CreateIndex(p.Name, sub); err != nil {
		return fmt.Errorf("exec: CreateIndex %q: %w", p.Name, err)
	}
	if p.Type != ir.IndexTypeBSI {
		// The numeric companion the numeric seeks look up (#1652, #2226);
		// shared by every index on the pair, so ErrIndexExists is absorbed.
		if num, err := newBoundNodeBTreeIndexNumeric(view, p.Label, p.Property); err == nil {
			_ = idxMgr.CreateIndex(numericBTreeName(p.Label, p.Property), num) // shared companion: ErrIndexExists absorbed
		}
	}
	e.recordPagedIndexDef(p)
	e.invalidatePlansIf(invalidate)
	return nil
}

// invalidatePlansIf clears the plan cache when invalidate is set; see
// [Engine.registerPagedIndexCatalogue].
func (e *Engine) invalidatePlansIf(invalidate bool) {
	if invalidate {
		e.ClearPlanCache()
	}
}

// recordPagedIndexDef records the definition of the index p describes in this
// engine's index-definition registry.
func (e *Engine) recordPagedIndexDef(p *ir.CreateIndex) {
	e.indexDefReg.record(p.Name, indexDefOf(p))
}

// indexDefOf returns the registry entry of the index p describes. That of a lookup index
// has no label and no property, as the store has none for it.
func indexDefOf(p *ir.CreateIndex) indexDefEntry {
	switch {
	case p.Entity == ir.EntityRelationship && p.Type == ir.IndexTypeLookup:
		return indexDefEntry{rel: relKindOfIR(p.Type)}
	case p.Entity == ir.EntityRelationship:
		return indexDefEntry{rel: relKindOfIR(p.Type), label: p.Label, property: p.Property}
	}
	return indexDefEntry{bsi: p.Type == ir.IndexTypeBSI, hash: p.Type == ir.IndexTypeHash, label: p.Label, property: p.Property}
}

// unregisterPagedIndexCatalogue removes the catalogue entry of index name, with
// its numeric companion when no other index covers the pair, and reports
// whether one was registered. invalidate is as for
// [Engine.registerPagedIndexCatalogue].
func (e *Engine) unregisterPagedIndexCatalogue(name string, invalidate bool) bool {
	idxMgr := e.idxMgr
	if _, err := idxMgr.GetIndex(name); err != nil {
		// This engine's index manager has no descriptor of that name: only a
		// definition in its registry can remain to forget.
		if _, recorded := e.indexDefReg.get(name); !recorded {
			return false
		}
		e.forgetIndexDef(name)
		e.invalidatePlansIf(invalidate)
		return true
	}
	lbl, prop, hadCoverage := indexCoverage(idxMgr, name)
	_ = idxMgr.DropIndex(name) // present: checked above, under the DDL serialiser
	e.forgetIndexDef(name)
	if hadCoverage {
		dropNumericCompanionIfOrphaned(idxMgr, lbl, prop)
	}
	e.invalidatePlansIf(invalidate)
	return true
}

// registerPagedConstraintCatalogue registers the catalogue entry of a node
// constraint: the registry entry and, for UNIQUE, the backing index descriptor.
// No value set is seeded: the store enforces the constraint, and the paged
// write path passes no registry.
func (e *Engine) registerPagedConstraintCatalogue(name, label, prop string, kind exec.ConstraintKind, ptype string) error {
	if kind == exec.ConstraintUnique {
		backing := exec.UniqueIndexName(label, prop)
		if _, err := e.idxMgr.GetIndex(backing); err == nil {
			// The backing descriptor is in this engine's index manager already:
			// only the constraint entry can be missing.
			if !e.constraintReg.HasUnique(label, prop) {
				e.constraintReg.RegisterUnique(label, prop, backing)
				e.constraintReg.SetConstraintName(true, label, prop, name)
				e.ClearPlanCache()
			}
			return nil
		}
	}
	op := exec.NewCreateConstraintOp(name, label, prop, kind, true, e.idxMgr, e.constraintReg, e.ClearPlanCache).
		WithPropertyType(ptype)
	if kind == exec.ConstraintUnique {
		if b, err := newBoundNodeHashIndex(e.g.ReadAt(nil), label, prop); err == nil {
			op.WithBackingIndex(b)
		}
	}
	return applyDDLOp(context.Background(), op)
}

// lockPagedDDL takes the engine's schema-statement serialiser, waiting under
// ctx, and returns its release.
//
// The holder is recorded in pagedDDLHolder so that, when ctx carries a
// waitstate.Session (the isolation harness), a waiting statement is reported
// parked exactly while ANOTHER statement holds the serialiser. The holder is
// recorded after the acquisition and cleared before the release, so in either
// window the predicate reads "not blocked": the harness then polls again,
// never mistaking a waiter that has just acquired the serialiser for a parked
// one. A schema statement is a cold path; the extra Context.Value lookup and
// two atomic stores are not on any hot path.
func (e *Engine) lockPagedDDL(ctx context.Context) (func(), error) {
	ws := waitstate.From(ctx)
	holder := ws
	if holder == nil {
		holder = &e.pagedDDLAnon
	}
	release := func() {
		e.pagedDDLHolder.Store(nil)
		<-e.pagedDDL
	}
	select {
	case e.pagedDDL <- struct{}{}:
		e.pagedDDLHolder.Store(holder)
		return release, nil
	default:
	}
	if ws != nil {
		ws.Park(func() bool {
			h := e.pagedDDLHolder.Load()
			return h != nil && h != ws
		})
		defer ws.Unpark()
	}
	select {
	case e.pagedDDL <- struct{}{}:
		e.pagedDDLHolder.Store(holder)
		return release, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// pagedSchemaByName returns the committed definition of kind named name.
func pagedSchemaByName(ctx context.Context, pg *paged.Graph[string, float64], kind record.SchemaDefKind, name string) (record.SchemaDef, bool, error) {
	for def, err := range pg.Components().Schema.All(ctx) {
		if err != nil {
			return record.SchemaDef{}, false, err
		}
		if def.Kind == kind && def.Name == name {
			return def, true, nil
		}
	}
	return record.SchemaDef{}, false, nil
}

// settledSchemaByName is [pagedSchemaByName] once the definition is ONLINE or absent. A definition that
// is POPULATING belongs to a CREATE that has not succeeded: one of another engine or of the Go API that
// is still at work, which it waits for, or one that failed and could not drop it, which it drops. An
// answer that rests on such a definition would be untrue when that CREATE fails (rmp #4159). An open
// drops every such definition, so none waits for ever.
func settledSchemaByName(ctx context.Context, pg *paged.Graph[string, float64], kind record.SchemaDefKind, name string) (record.SchemaDef, bool, error) {
	const longest = 50 * time.Millisecond
	for delay := time.Millisecond; ; delay = min(2*delay, longest) {
		def, found, err := pagedSchemaByName(ctx, pg, kind, name)
		switch {
		case err != nil || !found || def.State == record.SchemaOnline:
			return def, found, err
		case def.State != record.SchemaPopulating:
			return def, true, fmt.Errorf("cypher: the definition %q is %s: drop it first", name, pagedSchemaStateName(def.State))
		}
		if err := pg.Health(); errors.Is(err, lpg.ErrStoreUnavailable) || errors.Is(err, lpg.ErrClosed) {
			return def, true, fmt.Errorf("cypher: another CREATE of %q is not finished: %w", name, err)
		}
		if err := pg.DropUnacknowledgedSchema(ctx); err != nil && !errors.Is(err, ErrCommitted) {
			return def, true, fmt.Errorf("cypher: the definition %q of an earlier CREATE that failed is still there: %w", name, commitfate.Without(err))
		}
		select {
		case <-ctx.Done():
			return def, true, fmt.Errorf("cypher: another CREATE of %q is not finished: %w", name, ctx.Err())
		case <-time.After(delay):
		}
	}
}

// otherPropertyType reports whether the property that p names has a type constraint for another type than
// that of p, and which one.
func (e *Engine) otherPropertyType(kind exec.ConstraintKind, p *ir.CreateConstraint) (has string, other bool) {
	if kind != exec.ConstraintPropertyType {
		return "", false
	}
	has, ok := e.constraintReg.PropertyTypeOf(p.Label, p.Property)
	if !ok {
		return "", false
	}
	want, err := proptype.Parse(p.PropertyType)
	return has, err != nil || want.String() != has
}

// dropPagedSchema drops definition id in one storage transaction. gone says that there was nothing to
// drop: another engine over the store has dropped it since the caller looked.
func dropPagedSchema(ctx context.Context, pg *paged.Graph[string, float64], id uint32) (gone bool, err error) {
	err = pg.Update(ctx, func(tx *paged.Tx[string, float64]) error { return tx.DropSchema(ctx, id) })
	if errors.Is(err, record.ErrInvalidSchema) || errors.Is(err, record.ErrSchemaNotFound) {
		if _, live, lerr := pg.Components().Schema.Committed(ctx, id); lerr == nil && !live {
			return true, nil
		}
	}
	return false, err
}

// runPagedDDL executes a schema statement on a store-backed engine (see the
// file comment).
func (e *Engine) runPagedDDL(ctx context.Context, pg *paged.Graph[string, float64], plan ir.LogicalPlan, params map[string]expr.Value) (res *Result, err error) {
	switch p := plan.(type) {
	case *ir.ShowConstraints:
		return e.runShowPagedConstraints(ctx, pg, p.Projection, params)
	case *ir.ShowIndexes:
		return e.runShowPagedIndexes(ctx, pg, p.Projection, params)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	defer func() {
		if r := recover(); r != nil { // one of its transactions may be committed
			res = nil
			convertQueryPanic(r, &err, "cypher schema statement", "cypher.RunInTx.panics")
			err = fmt.Errorf("%w: %w", ErrCommitUnknown, err)
		}
	}()
	release, err := e.lockPagedDDL(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	// The definition of a CREATE that failed and could not take it back would refuse the
	// same CREATE now (rmp #4038).
	if err := pg.DropUnacknowledgedSchema(ctx); err != nil {
		slog.Default().Warn("cypher: the definition of a failed CREATE is still there", slog.String("error", err.Error()))
	}
	if err := e.catchUpPagedSchema(ctx, pg); err != nil {
		switch plan.(type) {
		case *ir.DropIndex, *ir.DropConstraint:
			// A DROP reads the definition from the store, and it may be the one that
			// cannot be catalogued.
			slog.Default().Warn("cypher: a DROP goes on with an old planner catalogue", slog.String("error", err.Error()))
		default:
			return nil, err
		}
	}
	switch p := plan.(type) {
	case *ir.CreateIndex:
		return e.createPagedIndex(ctx, pg, p)
	case *ir.DropIndex:
		return e.dropPagedIndex(ctx, pg, p)
	case *ir.CreateConstraint:
		return e.createPagedConstraint(ctx, pg, p)
	case *ir.DropConstraint:
		return e.dropPagedConstraint(ctx, pg, p)
	default:
		return nil, fmt.Errorf("cypher: unsupported DDL plan %T", plan)
	}
}

// createPagedIndex executes CREATE INDEX: the store's online build, then the
// catalogue registration. The caller holds the DDL serialiser.
func (e *Engine) createPagedIndex(ctx context.Context, pg *paged.Graph[string, float64], p *ir.CreateIndex) (*Result, error) {
	exists := func() (*Result, error) {
		if p.IfNotExists {
			return emptyDDLResult(), nil
		}
		return nil, fmt.Errorf("exec: CreateIndex %q: %w", p.Name, fmt.Errorf("%w: %q", index.ErrIndexExists, p.Name))
	}
	if _, err := e.idxMgr.GetIndex(p.Name); err == nil {
		return exists()
	}
	gate := onlineGate{e: e}
	defer gate.release()
	spec := pagedIndexSpec(p)
	spec.BeforeOnline = gate.take
	for {
		def, found, err := settledSchemaByName(ctx, pg, record.SchemaIndex, p.Name)
		if err != nil {
			return nil, fmt.Errorf("exec: CreateIndex %q: %w", p.Name, err)
		}
		if found {
			// Created through another engine over the same store: catalogue it
			// here, and answer as for an existing index.
			if rerr := e.registerPagedSchemaLocked(ctx, pg, &def); rerr != nil {
				return nil, rerr
			}
			return exists()
		}
		_, err = pg.CreateIndex(ctx, spec)
		if err == nil {
			break
		}
		gate.release()
		if faster := (*paged.SchemaExistsError)(nil); errors.As(err, &faster) {
			continue // another engine was: look at what it made
		}
		return nil, fmt.Errorf("exec: CreateIndex %q: %w", p.Name, err)
	}
	if err := e.registerPagedIndexCatalogue(p, true); err != nil {
		return nil, notCatalogued(err)
	}
	return countedDDLResult(func(c *exec.QueryCounters) { c.IndexesAdded++ }), nil
}

// registerPagedSchemaLocked registers the catalogue entry of def under the
// schema gate.
func (e *Engine) registerPagedSchemaLocked(ctx context.Context, pg *paged.Graph[string, float64], def *record.SchemaDef) error {
	if err := e.lockSchemaForDDL(ctx); err != nil {
		return err
	}
	defer e.schemaGate.StrongUnlock()
	return e.registerPagedDef(ctx, pg, def, true)
}

// onlineGate is the strong hold of the schema gate of a CREATE. It is taken in the transaction that makes
// the definition ONLINE, before its commit (paged.ConstraintSpec.BeforeOnline), and kept until the catalogue
// has the entry. So a refused hold refuses the CREATE while no other engine has seen the definition; once
// ONLINE it is never taken back, for another engine may have answered IF NOT EXISTS by it (rmp #4159). The
// order is that of every writer, the write-admission slot before the gate ([Engine.schemaGate]), and the
// commit waits for no other slot.
type onlineGate struct {
	e    *Engine
	held bool
}

// take takes the hold under ctx unless it is there: the transaction may run again. The store calls undo
// when that transaction fails.
func (g *onlineGate) take(ctx context.Context) (undo func(), err error) {
	if !g.held {
		if err := g.e.lockSchemaForDDL(ctx); err != nil {
			return nil, err
		}
		g.held = true
	}
	return g.release, nil
}

// release gives the hold back, if there is one.
func (g *onlineGate) release() {
	if g.held {
		g.held = false
		g.e.schemaGate.StrongUnlock()
	}
}

// notCatalogued is the error of a CREATE whose definition is ONLINE and could not be entered in the
// planner catalogue of this engine: the next statement tries again ([Engine.syncPagedSchema]).
func notCatalogued(err error) error {
	return fmt.Errorf("cypher: %w: enter the definition in the planner catalogue: %w", ErrCommitted, err)
}

// dropPagedIndex executes DROP INDEX: the catalogue entry first, then the
// store's definition. The caller holds the DDL serialiser.
func (e *Engine) dropPagedIndex(ctx context.Context, pg *paged.Graph[string, float64], p *ir.DropIndex) (*Result, error) {
	def, found, err := pagedSchemaByName(ctx, pg, record.SchemaIndex, p.Name)
	if err != nil {
		return nil, fmt.Errorf("exec: DropIndex %q: %w", p.Name, err)
	}
	if _, cerr := e.idxMgr.GetIndex(p.Name); cerr != nil && !found {
		// Neither catalogued nor stored: the operator's own IF EXISTS / not
		// found outcome, with its error shape and no counter (rmp #2818).
		return e.runDDLOpCounted(ctx, exec.NewDropIndexOp(p.Name, p.IfExists, e.idxMgr, e.ClearPlanCache), nil)
	}
	if err := e.lockSchemaForDDL(ctx); err != nil {
		return nil, err
	}
	catalogued := e.unregisterPagedIndexCatalogue(p.Name, true)
	e.schemaGate.StrongUnlock()
	if found {
		gone, err := dropPagedSchema(ctx, pg, def.ID)
		switch {
		case gone && p.IfExists:
			return emptyDDLResult(), nil
		case gone:
			return nil, fmt.Errorf("exec: DropIndex %q: %w", p.Name, index.ErrIndexNotFound)
		case err != nil:
			if catalogued && def.State == record.SchemaOnline && !errors.Is(err, ErrCommitted) {
				// The definition stays: so does its catalogue entry.
				err = errors.Join(err, e.registerPagedSchemaLocked(context.WithoutCancel(ctx), pg, &def))
			}
			return nil, fmt.Errorf("exec: DropIndex %q: %w", p.Name, err)
		}
	}
	return countedDDLResult(dropIndexCounter(true)), nil
}

// createPagedConstraint executes CREATE CONSTRAINT: the store's creation and
// validation of the pre-existing data, then the catalogue registration. The
// caller holds the DDL serialiser.
func (e *Engine) createPagedConstraint(ctx context.Context, pg *paged.Graph[string, float64], p *ir.CreateConstraint) (*Result, error) {
	kind := execConstraintKind(p.Kind)
	// Name conflict with a different constraint: always an error, IF NOT
	// EXISTS included (#1907), as on the in-memory engine.
	if rk, rl, rp, found := e.constraintReg.NameInUse(p.Name); found &&
		(rk != kind || rl != p.Label || rp != p.Property) {
		return nil, fmt.Errorf("cypher: cannot create constraint %q: %w: name is already used by the %s constraint on (:%s).%s",
			p.Name, exec.ErrConstraintNameConflict, constraintKindString(rk), rl, rp)
	}
	if e.constraintAlreadyRegistered(kind, p.Label, p.Property) {
		if has, other := e.otherPropertyType(kind, p); other {
			return nil, fmt.Errorf("cypher: cannot create constraint %q: %w: a constraint for the type %s on (:%s).%s already exists",
				p.Name, exec.ErrConstraintAlreadyExists, has, p.Label, p.Property)
		}
		if p.IfNotExists {
			return emptyDDLResult(), nil
		}
		return nil, fmt.Errorf("cypher: cannot create constraint %q: %w: an equivalent %s constraint on (:%s).%s already exists",
			p.Name, exec.ErrConstraintAlreadyExists, constraintKindString(kind), p.Label, p.Property)
	}
	gate := onlineGate{e: e}
	defer gate.release()
	for look := p.Name; ; { // and then the name of a constraint of the same rule that is in the way
		def, found, err := settledSchemaByName(ctx, pg, record.SchemaConstraint, look)
		if err != nil {
			return nil, fmt.Errorf("cypher: cannot create constraint %q: %w", p.Name, err)
		}
		if found {
			return e.existingPagedConstraint(ctx, pg, p, kind, &def)
		}
		if look != p.Name { // it has gone meanwhile
			look = p.Name
			continue
		}
		_, err = pg.CreateConstraint(ctx, paged.ConstraintSpec{
			Name: p.Name, Token: p.Label, PropKey: p.Property, TypeText: p.PropertyType,
			Entity: record.SchemaNodes, Kind: pagedKindOfExec(kind), BeforeOnline: gate.take,
		})
		if err == nil {
			break
		}
		gate.release()
		if faster := (*paged.SchemaExistsError)(nil); errors.As(err, &faster) {
			look = faster.Name // another engine was: look at what it made
			continue
		}
		return nil, fmt.Errorf("cypher: cannot create %s constraint on (:%s).%s: %w",
			constraintKindString(kind), p.Label, p.Property,
			exec.FromPagedConstraintError(err, pagedConstraintNames{ts: pg.Tokens()}))
	}
	if err := e.registerPagedConstraintCatalogue(p.Name, p.Label, p.Property, kind, p.PropertyType); err != nil {
		return nil, notCatalogued(err)
	}
	return countedDDLResult(func(c *exec.QueryCounters) { c.ConstraintsAdded++ }), nil
}

// existingPagedConstraint answers a CREATE CONSTRAINT whose name, or whose rule, is that of def, which is
// ONLINE and was created through another engine over the same store or through the Go API.
func (e *Engine) existingPagedConstraint(ctx context.Context, pg *paged.Graph[string, float64], p *ir.CreateConstraint, kind exec.ConstraintKind, def *record.SchemaDef) (*Result, error) {
	if err := e.registerPagedSchemaLocked(ctx, pg, def); err != nil {
		return nil, err
	}
	token, prop, err := pagedDefNames(ctx, pg.Tokens(), def)
	if err != nil {
		return nil, err
	}
	if def.Entity != record.SchemaNodes || pagedindex.ConstraintKind(def.SubKind) != pagedKindOfExec(kind) || token != p.Label || prop != p.Property {
		// Another rule: always an error, IF NOT EXISTS included.
		return nil, fmt.Errorf("cypher: cannot create constraint %q: %w: name is already used by a constraint on %s.%s",
			p.Name, exec.ErrConstraintNameConflict, token, prop)
	}
	if has, other := e.otherPropertyType(kind, p); other {
		return nil, fmt.Errorf("cypher: cannot create constraint %q: %w: it exists for the type %s",
			p.Name, exec.ErrConstraintAlreadyExists, has)
	}
	if p.IfNotExists {
		return emptyDDLResult(), nil
	}
	return nil, fmt.Errorf("cypher: cannot create constraint %q: %w: it exists with the name %q",
		p.Name, exec.ErrConstraintAlreadyExists, def.Name)
}

// dropPagedConstraint executes DROP CONSTRAINT: the catalogue entry first,
// then the store's definition. The caller holds the DDL serialiser.
func (e *Engine) dropPagedConstraint(ctx context.Context, pg *paged.Graph[string, float64], p *ir.DropConstraint) (*Result, error) {
	def, found, err := pagedSchemaByName(ctx, pg, record.SchemaConstraint, p.Name)
	if err != nil {
		return nil, fmt.Errorf("cypher: drop constraint %q: %w", p.Name, err)
	}
	if err := e.lockSchemaForDDL(ctx); err != nil {
		return nil, err
	}
	if !found {
		// Not stored: the catalogue's own outcome (IF EXISTS, not found).
		defer e.schemaGate.StrongUnlock()
		return e.dropConstraintLocked(ctx, p, e.idxMgr)
	}
	q := *p
	q.IfExists = true // stored but possibly not catalogued here
	r, cerr := e.dropConstraintLocked(ctx, &q, e.idxMgr)
	e.schemaGate.StrongUnlock()
	if r != nil {
		_ = r.Close() // the catalogue step's own result; the statement's is built below
	}
	if cerr != nil {
		return nil, cerr
	}
	gone, err := dropPagedSchema(ctx, pg, def.ID)
	switch {
	case gone && p.IfExists:
		return emptyDDLResult(), nil
	case gone:
		return nil, fmt.Errorf("cypher: DROP CONSTRAINT %q: %w", p.Name, exec.ErrConstraintNotFound)
	case err != nil:
		if def.State == record.SchemaOnline && !errors.Is(err, ErrCommitted) {
			// The definition stays: so does its catalogue entry.
			err = errors.Join(err, e.registerPagedSchemaLocked(context.WithoutCancel(ctx), pg, &def))
		}
		return nil, fmt.Errorf("cypher: drop constraint %q: %w", p.Name, err)
	}
	return countedDDLResult(func(c *exec.QueryCounters) { c.ConstraintsRemoved++ }), nil
}

// pagedSchemaStateName renders a definition state for the listings.
func pagedSchemaStateName(st record.SchemaState) string {
	switch st {
	case record.SchemaPopulating:
		return "POPULATING"
	case record.SchemaFailed:
		return "FAILED"
	default:
		return showIndexStateOnline
	}
}

// pagedConstraintTypeName renders a constraint kind as the listings do
// (exec.ConstraintRegistry.ListConstraintRows).
func pagedConstraintTypeName(k pagedindex.ConstraintKind) string {
	switch k {
	case pagedindex.ConstraintNotNull:
		return "NOT_NULL"
	case pagedindex.ConstraintPropertyType:
		return "PROPERTY_TYPE"
	default:
		return "UNIQUE"
	}
}

// pagedIndexTypeName renders an index kind as the listings do (the in-memory
// index's Kind: hash, btree, lookup, bsi).
func pagedIndexTypeName(sub uint8) string {
	switch sub {
	case pagedIndexBTree, pagedIndexRelTree:
		return "btree"
	case pagedIndexLookup:
		return "lookup"
	case pagedIndexBSI:
		return "bsi"
	default:
		return "hash"
	}
}

// pagedEntityName renders a definition's entity for the listings.
func pagedEntityName(e record.SchemaEntity) string {
	if e == record.SchemaRelationships {
		return showEntityTypeRelationship
	}
	return showEntityTypeNode
}

// runShowPagedIndexes executes SHOW INDEXES from the store's schema: one row
// per index definition, and one per UNIQUE constraint's backing index (named
// as the in-memory engine names it, with empty label and property lists, as
// its listing reports it), sorted by name.
func (e *Engine) runShowPagedIndexes(ctx context.Context, pg *paged.Graph[string, float64], proj *ir.ShowProjection, params map[string]expr.Value) (*Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	type named struct {
		name string
		row  exec.Row
	}
	var rows []named
	ts := pg.Tokens()
	for def, err := range pg.Components().Schema.All(ctx) {
		if err != nil {
			return nil, fmt.Errorf("cypher: SHOW INDEXES: %w", err)
		}
		token, prop, err := pagedDefNames(ctx, ts, &def)
		if err != nil {
			return nil, fmt.Errorf("cypher: SHOW INDEXES: %w", err)
		}
		state := expr.StringValue(pagedSchemaStateName(def.State))
		switch {
		case def.Kind == record.SchemaIndex:
			var labels, props expr.Value = expr.ListValue{expr.StringValue(token)}, expr.ListValue{expr.StringValue(prop)}
			if def.SubKind == pagedIndexLookup {
				labels, props = expr.Null, expr.Null
			}
			rows = append(rows, named{def.Name, exec.Row{
				expr.StringValue(def.Name), state, expr.StringValue(pagedIndexTypeName(def.SubKind)),
				expr.StringValue(pagedEntityName(def.Entity)), labels, props,
			}})
		case pagedindex.ConstraintKind(def.SubKind) == pagedindex.ConstraintUnique && def.Entity == record.SchemaNodes:
			name := exec.UniqueIndexName(token, prop)
			rows = append(rows, named{name, exec.Row{
				expr.StringValue(name), state, expr.StringValue("hash"),
				expr.StringValue(showEntityTypeNode), expr.ListValue{}, expr.ListValue{},
			}})
		}
	}
	slices.SortStableFunc(rows, func(a, b named) int { return cmp.Compare(a.name, b.name) })
	out := make([]exec.Row, 0, len(rows))
	for i, r := range rows {
		if i > 0 && rows[i-1].name == r.name {
			continue // two UNIQUE constraints on one pair share one backing index
		}
		out = append(out, r.row)
	}
	return e.newShowResult(ctx, ir.ShowIndexColumns, out, proj, params)
}

// runShowPagedConstraints executes SHOW CONSTRAINTS from the store's schema:
// one row per constraint definition, sorted by name.
func (e *Engine) runShowPagedConstraints(ctx context.Context, pg *paged.Graph[string, float64], proj *ir.ShowProjection, params map[string]expr.Value) (*Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	type named struct {
		name string
		row  exec.Row
	}
	var rows []named
	ts := pg.Tokens()
	for def, err := range pg.Components().Schema.All(ctx) {
		if err != nil {
			return nil, fmt.Errorf("cypher: SHOW CONSTRAINTS: %w", err)
		}
		if def.Kind != record.SchemaConstraint {
			continue
		}
		token, prop, err := pagedDefNames(ctx, ts, &def)
		if err != nil {
			return nil, fmt.Errorf("cypher: SHOW CONSTRAINTS: %w", err)
		}
		ptype := expr.Value(expr.Null)
		if def.TypeText != "" {
			ptype = expr.StringValue(def.TypeText)
		}
		rows = append(rows, named{def.Name, exec.Row{
			expr.StringValue(def.Name),
			expr.StringValue(pagedConstraintTypeName(pagedindex.ConstraintKind(def.SubKind))),
			expr.StringValue(pagedEntityName(def.Entity)),
			expr.ListValue{expr.StringValue(token)},
			expr.ListValue{expr.StringValue(prop)},
			ptype,
		}})
	}
	slices.SortStableFunc(rows, func(a, b named) int { return cmp.Compare(a.name, b.name) })
	out := make([]exec.Row, len(rows))
	for i := range rows {
		out[i] = rows[i].row
	}
	return e.newShowResult(ctx, ir.ShowConstraintColumns, out, proj, params)
}

// pagedStatisticsCollector returns the statistics collector of a store-backed
// engine, publishing the store's persisted set into it on the first call
// ([stats.Store.EnsureLoaded]: one atomic load afterwards). A failed load is
// counted, returned and retried by the next call; the collector is returned either
// way, and a lookup it cannot answer makes the planner fall back.
func (e *Engine) pagedStatisticsCollector(ctx context.Context) (*statsCollector, error) {
	if e.pagedStats == nil {
		return e.statsCollector.Load(), nil
	}
	c := e.statsCollectorOrInit()
	err := e.pagedStats.EnsureLoaded(ctx, c)
	if err != nil {
		cmetrics.IncCounter("cypher.stats.paged.load_errors", 1)
	}
	return c, err
}

// refreshPagedStatistics rebuilds the statistics of a store-backed engine from
// a bounded block sample at one pinned snapshot, persists them, then publishes
// them ([refreshStatisticsPaged]), and with them the statistics of relationships, which stay
// in memory ([buildRelStatistics]). An error wrapping record.ErrStatsCleanup —
// the set was persisted and published and only the retirement of the replaced
// generation is pending — is logged and the refresh reported successful.
func (e *Engine) refreshPagedStatistics(ctx context.Context, pg *paged.Graph[string, float64]) error {
	if e.pagedStats == nil {
		return errPagedStatsUnavailable
	}
	start := time.Now()
	snap := pg.BeginRead()
	defer pg.EndRead(snap)
	at := mvcc.Snapshot{StartTS: snap.StartTS()}
	rels, err := buildRelStatistics(ctx, pg, at, relStatsMaxPages)
	if err != nil {
		return err
	}
	src := &pagedStatsSource{Kernel: pg.Kernel(), NodeIDs: pg.Components().NodeIDs, Store: e.pagedStats}
	rep, err := refreshStatisticsPaged(ctx, src, at, e.statsCollectorOrInit())
	if err != nil {
		if !errors.Is(err, record.ErrStatsCleanup) {
			return err
		}
		slog.Default().Warn("cypher: paged statistics refreshed; retiring the replaced set is pending",
			slog.String("error", err.Error()))
	}
	e.relStats.Store(rels)
	e.statsSamples.Store(&rep.samples)
	e.misestimated.reset()
	cmetrics.IncCounter(statsMetricRefresh, 1)
	cmetrics.ObserveLatency(statsMetricRefreshLatency, time.Since(start))
	return nil
}
