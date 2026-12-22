package paged

// resume.go — the schema services the Cypher engines over one store share
// (task 3458): the schema generation, the resumption of schema work a crash
// interrupted, and the planner-statistics memory account.
//
// # Resuming crash-interrupted schema work
//
// [Graph.CreateIndex] and [Graph.CreateConstraint] return only once their
// definition is ONLINE; a crash before that leaves it POPULATING in the
// committed schema. [Components.Start] registers such a definition as the
// build or validation left it (writers maintain its index, readers do not use
// it) and lists it; [New] then resumes every listed definition in the
// background, one at a time (concurrency bound 1), on one goroutine labelled
// gograph.goroutine=paged.schema-resume and stopped by [Graph.Close]:
//
//   - a property index is populated again ([Graph.PopulateIndex]) and made
//     ONLINE;
//   - a constraint's pre-existing data is validated again (its backing index
//     filled for UNIQUE) and the constraint made ONLINE.
//
// A resumption that fails gets the outcome a failed CREATE gets (the
// definition is dropped: a failed CREATE leaves nothing), and the failure is
// logged and counted. A resumption stopped by Close or by a fail-stop of the
// store leaves the definition, and every one after it, POPULATING for the
// next open to resume, so no definition stays POPULATING
// for longer than the store stays open with work to do. The resumption never
// runs on the open path: opening costs one pass over the schema, which Start
// already makes.

import (
	"context"
	"errors"
	"log/slog"
	"runtime/pprof"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	cmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// PlannerStatsAccountName is the name of the store's one memory account for
// the planner statistics the Cypher engines over it load
// ([Graph.PlannerStatsAccount]).
const PlannerStatsAccountName = "planner-statistics"

// Metrics of the schema resumption.
const (
	metricResumeOnline  = "paged.schema.resume.online"
	metricResumeDropped = "paged.schema.resume.dropped"
)

// populatingDef is one definition [Components.Start] loaded POPULATING.
type populatingDef struct {
	id         uint32
	constraint bool
}

// SchemaGeneration returns the number of committed transactions that changed
// a schema definition (creation, state change, drop) since g was built. It
// only grows. A caller that keeps a catalogue derived from the committed
// schema reloads it when the generation differs from the one it loaded at;
// the definitions a generation counts are committed and registered before
// the generation is published. One atomic load; safe for concurrent use.
func (g *Graph[N, W]) SchemaGeneration() uint64 { return g.schemaGen.Load() }

// PlannerStatsAccount returns the store's one memory account for planner
// statistics, named [PlannerStatsAccountName], created on the first call and
// returned to every later caller, so every engine over the store charges the
// statistics it loads to the same account. It fails when the store has no
// memory budget or the budget refuses the account. Safe for concurrent use.
func (g *Graph[N, W]) PlannerStatsAccount() (*memtrack.Account, error) {
	g.statsAcctOnce.Do(func() {
		if g.c.Budget == nil {
			g.statsAcctErr = errors.New("paged: the store has no memory budget")
			return
		}
		g.statsAcct, g.statsAcctErr = g.c.Budget.Account(PlannerStatsAccountName)
	})
	return g.statsAcct, g.statsAcctErr
}

// startResume starts the resumer of the definitions Start loaded POPULATING;
// it starts nothing when there are none.
func (g *Graph[N, W]) startResume() {
	defs := g.c.populating
	g.c.populating = nil
	if len(defs) == 0 {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	g.resumeStop, g.resumeDone = cancel, make(chan struct{})
	go func() {
		defer close(g.resumeDone)
		defer cancel() // releases the context once the work is done; Close may call it again
		pprof.Do(ctx, pprof.Labels("gograph.goroutine", "paged.schema-resume"), func(ctx context.Context) {
			g.resumeContained(ctx, defs)
		})
	}()
}

// errResumePanic is the cause of the fail-stop a panic on the schema resumer
// raises ([Graph.resumeContained]).
var errResumePanic = errors.New("paged: panic in the schema resumer")

// resumeContained runs [Graph.resumeSchema] on the resumer goroutine, which
// the library owns. A panic (a resumption calls the store's metrics backend)
// is recovered only to be reported, as CLAUDE.md allows (sprint 382 D653): it
// is logged and counted ([cmetrics.Contained], counter
// paged.schema.resume.panics), and the store fail-stops with the panic in its
// error — an index or constraint build it interrupted may be half done — and
// the goroutine exits. The definitions left POPULATING resume at the next
// open. The process does not crash.
func (g *Graph[N, W]) resumeContained(ctx context.Context, defs []populatingDef) {
	defer func() {
		if r := recover(); r != nil {
			_ = g.failStop(cmetrics.Contained(r, "paged.schema.resume.panics", errResumePanic)) // the store's fail-stop error is reported by every later operation
		}
	}()
	g.resumeSchema(ctx, defs)
}

// stopResume stops the resumer and waits for it to return.
func (g *Graph[N, W]) stopResume() {
	if g.resumeStop == nil {
		return
	}
	g.resumeStop()
	<-g.resumeDone
}

// resumeSchema resumes defs in order until ctx ends.
func (g *Graph[N, W]) resumeSchema(ctx context.Context, defs []populatingDef) {
	for _, d := range defs {
		if ctx.Err() != nil {
			return
		}
		def, ok, err := g.c.Schema.Committed(ctx, d.id)
		if err != nil {
			if g.stopped(ctx) {
				return
			}
			slog.Default().Warn("paged: reading a definition to resume failed; it stays POPULATING until the next open",
				slog.Uint64("schema_id", uint64(d.id)), slog.String("error", err.Error()))
			continue
		}
		if !ok || def.State != record.SchemaPopulating {
			continue // dropped or settled since the open
		}
		if d.constraint {
			err = g.validateConstraint(ctx, d.id)
		} else {
			err = g.PopulateIndex(ctx, d.id)
		}
		switch {
		case err == nil:
			cmetrics.IncCounter(metricResumeOnline, 1)
		case g.stopped(ctx):
			return // stays POPULATING: the next open resumes it
		case errors.Is(err, record.ErrSchemaNotFound), errors.Is(err, ErrNotPopulating):
			// Dropped or settled by a schema statement meanwhile.
		default:
			derr := g.dropFailed(ctx, d.id)
			cmetrics.IncCounter(metricResumeDropped, 1)
			slog.Default().Warn("paged: resuming a crash-interrupted schema definition failed; it was dropped",
				slog.String("name", def.Name), slog.Uint64("schema_id", uint64(d.id)),
				slog.String("error", errors.Join(err, derr).Error()))
		}
	}
}

// stopped reports whether a failed resumption step failed because the store
// is closing, has fail-stopped, or ctx ended, in which case the definition
// stays POPULATING. A fail-stopped store refuses every later read and write,
// so neither the next definitions nor the drop of this one can run (rmp
// #3745: the resumer went on over a stopped store, logging one failure per
// remaining definition and reporting drops that had failed).
func (g *Graph[N, W]) stopped(ctx context.Context) bool {
	return ctx.Err() != nil || g.c.Closing() || g.failStopCause() != nil || errors.Is(g.usable(), ErrClosed)
}
