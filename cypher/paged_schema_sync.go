package cypher

// paged_schema_sync.go — the planner catalogue of a store-backed engine follows
// the schema changes made through other engines over the same store (task
// 3458).
//
// Each engine keeps its own catalogue (constraint registry, index-definition
// registry), loaded at construction from the store's ONLINE definitions and
// maintained by its own schema statements. Several engines may run over one
// paged graph; a definition created or dropped through one must reach the
// others' planners. The store counts the committed transactions that change a
// definition (paged.Graph.SchemaGeneration); every statement compares it with
// the generation its engine's catalogue reflects — one atomic load each —
// and, when they differ, reconciles the catalogue with the committed schema
// before planning: ONLINE definitions it lacks are registered, and entries
// whose definition is no longer ONLINE, or has another shape under the same
// name, are removed first. A constraint change clears
// the plan cache; an index change does not, because the cached decisions that
// depend on the index catalogue are filed under its catalogue epoch and
// re-derived once it advances (Engine.registerPagedIndexCatalogue).
//
// The reconciliation takes the engine's schema-statement serialiser without
// waiting: while one of this engine's own schema statements runs (an online
// build may take long), statements keep planning on the catalogue they have —
// whose every entry the store can serve or answers by a scan (DECISION 5019)
// — and the next statement after it reconciles. The catalogue mutations run
// under the schema gate, as a schema statement's do; the wait for it is
// bounded (pagedSchemaSyncGateWait), and a reconciliation that cannot take it
// in time is retried by the next statement.
//
// A schema statement decides from the catalogue whether a definition exists, so
// it does not go on with an old one (rmp #4029): once it holds the serialiser it
// reconciles again, waiting for the gate as long as its context allows
// (Engine.catchUpPagedSchema).

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/proptype"
	pagedindex "github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// pagedSchemaSyncGateWait bounds the wait of a reconciliation for the schema
// gate: long enough to pass the statements in flight on a busy engine, short
// enough that a statement whose own goroutine holds the gate shared is
// delayed by no more than this before it plans on the current catalogue.
const pagedSchemaSyncGateWait = 10 * time.Millisecond

// syncPagedSchema reconciles the planner catalogue of a store-backed engine
// with the committed schema when another engine (or the store's resumption of
// crash-interrupted work) changed it since the catalogue was last reconciled.
// It does nothing on an in-memory engine and costs one atomic load when the
// schema did not change. A failed reconciliation is logged and retried by the
// next statement; planning proceeds on the current catalogue.
func (e *Engine) syncPagedSchema(ctx context.Context) {
	if e.pagedDDL == nil {
		return
	}
	pg := pagedGraphOf(e.g)
	if pg == nil || pg.SchemaGeneration() == e.pagedSchemaSeen.Load() {
		return
	}
	select {
	case e.pagedDDL <- struct{}{}:
	default:
		return // one of this engine's schema statements runs; a later statement reconciles
	}
	defer func() { <-e.pagedDDL }()
	if err := e.reconcilePagedSchema(ctx, pg, pagedSchemaSyncGateWait); err != nil {
		slog.Default().Warn("cypher: reconciling the planner catalogue with the paged schema failed; retried by the next statement",
			slog.String("error", err.Error()))
	}
}

// catchUpPagedSchema reconciles the catalogue for a schema statement, which holds the
// schema-statement serialiser. It waits for the schema gate under ctx alone.
func (e *Engine) catchUpPagedSchema(ctx context.Context, pg *paged.Graph[string, float64]) error {
	if pg.SchemaGeneration() == e.pagedSchemaSeen.Load() {
		return nil
	}
	if err := e.reconcilePagedSchema(ctx, pg, 0); err != nil {
		return fmt.Errorf("cypher: read the schema changes of another engine: %w", err)
	}
	return nil
}

// pagedCatalogue is what the committed schema wants in the catalogue of an engine, by
// name: the shape of each index and of each node constraint.
type pagedCatalogue struct {
	indexes     map[string]indexDefEntry
	constraints map[string]exec.ConstraintInfo
	online      []record.SchemaDef
}

// readPagedCatalogue reads the ONLINE definitions. One that has no catalogue entry, or whose
// entry cannot be derived, is in online only.
func readPagedCatalogue(ctx context.Context, pg *paged.Graph[string, float64]) (*pagedCatalogue, error) {
	c := &pagedCatalogue{indexes: map[string]indexDefEntry{}, constraints: map[string]exec.ConstraintInfo{}}
	for def, err := range pg.Components().Schema.All(ctx) {
		if err != nil {
			return nil, err
		}
		if def.State == record.SchemaOnline {
			c.online = append(c.online, def)
		}
	}
	for i := range c.online {
		def := &c.online[i]
		token, prop, err := pagedDefNames(ctx, pg.Tokens(), def)
		if err != nil {
			return nil, err
		}
		if def.Kind == record.SchemaIndex {
			if p, ok := pagedIndexIR(def, token, prop); ok {
				c.indexes[def.Name] = indexDefOf(p)
			}
			continue
		}
		kind, ok := execKindOfPaged(pagedindex.ConstraintKind(def.SubKind))
		if !ok || def.Entity != record.SchemaNodes {
			continue
		}
		info := exec.ConstraintInfo{Name: def.Name, Label: token, Property: prop, Kind: kind, KindUnique: kind == exec.ConstraintUnique}
		if t, err := proptype.Parse(def.TypeText); err == nil && kind == exec.ConstraintPropertyType {
			info.PropertyType = t.String() // as the registry gives it
		}
		c.constraints[def.Name] = info
	}
	return c, nil
}

// reconcilePagedSchema runs one reconciliation (see the file comment). The
// caller holds the schema-statement serialiser. wait bounds the wait for the schema
// gate; 0 leaves it to ctx.
func (e *Engine) reconcilePagedSchema(ctx context.Context, pg *paged.Graph[string, float64], wait time.Duration) error {
	// The generation is read BEFORE the schema: a change committed during the
	// read leaves the recorded generation behind, and the next statement
	// reconciles again.
	gen := pg.SchemaGeneration()
	want, err := readPagedCatalogue(ctx, pg)
	if err != nil {
		return err
	}
	// Bounded wait of a statement that only plans: a caller may hold the gate
	// shared on this goroutine (an open streamed Result) while it issues this
	// statement; an unbounded wait would then last until ctx. Giving up withdraws
	// the request (mvcc.Gate.StrongLockCtx) and leaves the generation unrecorded,
	// so the next statement retries.
	gctx, cancel := ctx, context.CancelFunc(func() {})
	if wait > 0 {
		gctx, cancel = context.WithTimeout(ctx, wait)
	}
	err = e.lockSchemaForDDL(gctx)
	cancel()
	if err != nil {
		return err
	}
	defer e.schemaGate.StrongUnlock()
	var errs []error
	// Removals first, so a name dropped and re-created with another shape
	// is registered afresh.
	for _, name := range e.indexDefReg.names() {
		have, _ := e.indexDefReg.get(name)
		if def, ok := want.indexes[name]; !ok || def != have {
			e.unregisterPagedIndexCatalogue(name, false)
		}
	}
	for _, have := range e.constraintReg.Constraints() {
		if def, ok := want.constraints[have.Name]; ok && def == have {
			continue
		}
		op := exec.NewDropConstraintOp(have.Name, have.Label, have.Property, have.Kind, true, e.idxMgr, e.constraintReg, e.ClearPlanCache)
		if err := applyDDLOp(ctx, op); err != nil {
			errs = append(errs, err)
		}
	}
	for i := range want.online {
		def := &want.online[i]
		if def.Kind == record.SchemaIndex {
			if _, recorded := e.indexDefReg.get(def.Name); recorded {
				continue
			}
		} else if _, _, _, found := e.constraintReg.NameInUse(def.Name); found {
			continue
		}
		if err := e.registerPagedDef(ctx, pg, def, false); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	e.pagedSchemaSeen.Store(gen)
	return nil
}
