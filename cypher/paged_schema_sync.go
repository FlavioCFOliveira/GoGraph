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
// before planning: ONLINE definitions it lacks are registered and entries
// whose definition is no longer ONLINE are removed. A constraint change clears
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

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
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
	if err := e.reconcilePagedSchema(ctx, pg); err != nil {
		slog.Default().Warn("cypher: reconciling the planner catalogue with the paged schema failed; retried by the next statement",
			slog.String("error", err.Error()))
	}
}

// reconcilePagedSchema runs one reconciliation (see the file comment). The
// caller holds the schema-statement serialiser.
func (e *Engine) reconcilePagedSchema(ctx context.Context, pg *paged.Graph[string, float64]) error {
	// The generation is read BEFORE the schema: a change committed during the
	// read leaves the recorded generation behind, and the next statement
	// reconciles again.
	gen := pg.SchemaGeneration()
	var online []record.SchemaDef
	for def, err := range pg.Components().Schema.All(ctx) {
		if err != nil {
			return err
		}
		if def.State == record.SchemaOnline {
			online = append(online, def)
		}
	}
	indexes := make(map[string]struct{}, len(online))
	constraints := make(map[string]struct{}, len(online))
	for i := range online {
		if online[i].Kind == record.SchemaIndex {
			indexes[online[i].Name] = struct{}{}
		} else {
			constraints[online[i].Name] = struct{}{}
		}
	}
	// Bounded wait: a caller may hold the gate shared on this goroutine (an
	// open streamed Result) while it issues this statement; an unbounded
	// wait would then last until ctx. Giving up withdraws the request
	// (mvcc.Gate.StrongLockCtx) and leaves the generation unrecorded, so the
	// next statement retries.
	gctx, cancel := context.WithTimeout(ctx, pagedSchemaSyncGateWait)
	err := e.lockSchemaForDDL(gctx)
	cancel()
	if err != nil {
		return err
	}
	defer e.schemaGate.StrongUnlock()
	var errs []error
	// Removals first, so a name dropped and re-created with another shape
	// is registered afresh.
	for _, name := range e.indexDefReg.names() {
		if _, ok := indexes[name]; !ok {
			e.unregisterPagedIndexCatalogue(name, false)
		}
	}
	for _, ci := range e.constraintReg.Constraints() {
		if _, ok := constraints[ci.Name]; ok {
			continue
		}
		op := exec.NewDropConstraintOp(ci.Name, ci.Label, ci.Property, ci.Kind, true, e.idxMgr, e.constraintReg, e.ClearPlanCache)
		if err := applyDDLOp(ctx, op); err != nil {
			errs = append(errs, err)
		}
	}
	for i := range online {
		def := &online[i]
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
