package paged

// resume.go — the schema services the Cypher engines over one store share
// (task 3458): the schema generation, the settlement of the schema work an
// open finds unfinished, and the planner-statistics memory account.
//
// # Unacknowledged schema definitions
//
// [Graph.CreateIndex] and [Graph.CreateConstraint] commit their definition
// POPULATING and return only once it is ONLINE; on a failure they drop it. A
// definition still POPULATING at the next open therefore belongs to a CREATE
// that was never acknowledged: the process crashed during the build or the
// validation, or the build failed and the store, fail-stopped, refused the
// drop. The two cannot be told apart on disk, and an unacknowledged statement
// may leave nothing, which is what a failed CREATE documents. So an open
// never rebuilds such a definition: it drops it (rmp #3752).
//
// [Components.Start] registers each POPULATING definition as the build or
// validation left it (writers maintain its index, readers do not use it) and
// lists it; [Graph.DropUnacknowledgedSchema] then drops every listed
// definition in one write transaction, on the opener's goroutine and bounded
// by the open's context, before the open returns: no statement ever sees
// such a definition. The drops are counted (paged.schema.resume.dropped). A
// failure fails the open and leaves the definitions for the next open (rmp
// #3752 DECISION). The drop writes one SCHEMA version per definition, so its
// undo and WAL are bounded by the schema's size.
//
// A CREATE that fails while the store is open drops its definition itself. When that
// drop fails too, for example because an open snapshot keeps the commit-status rings
// full, the definition joins the list, and every later schema statement drops the
// list first (rmp #4038). Until then writers maintain its index, and a constraint
// stays in force. These drops are not refused for undo space.
//
// Prior art: Neo4j re-populates an index interrupted by a crash and keeps a
// failed population as a FAILED index until dropped; there CREATE INDEX is
// acknowledged when its schema transaction commits and the population is
// asynchronous, so the index exists for the user. Here it is acknowledged
// only once ONLINE (rmp #3752 DECISION).

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	cmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// PlannerStatsAccountName is the name of the store's one memory account for
// the planner statistics the Cypher engines over it load
// ([Graph.PlannerStatsAccount]).
const PlannerStatsAccountName = "planner-statistics"

// metricResumeDropped counts the unacknowledged definitions an open dropped.
const metricResumeDropped = "paged.schema.resume.dropped"

// metricLeftoverFailures counts the failed attempts of a schema statement to drop the
// definitions of earlier CREATEs that failed.
const metricLeftoverFailures = "paged.schema.leftover.drop_failures"

// populatingDef is one definition [Components.Start] loaded POPULATING, or that a failed
// CREATE left so.
type populatingDef struct {
	id uint32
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

// unackedCount returns the number of listed definitions.
func (g *Graph[N, W]) unackedCount() int {
	g.unackedMu.Lock()
	defer g.unackedMu.Unlock()
	return len(g.unacked)
}

// DropUnacknowledgedSchema drops, in one write transaction, every schema
// definition [Components.Start] found POPULATING, or that a failed CREATE could not
// drop (see the file comment), and returns once that transaction is committed and visible, so no later
// snapshot lists them. The store opens call it before they return the store
// to their caller ([OpenInMemory], OpenInMemoryDir, store.OpenPagedCtx); a
// caller that builds the graph itself with [New] calls it before it serves
// any statement. [Graph.CreateIndex] and [Graph.CreateConstraint] call it first, and
// so does a Cypher schema statement. With nothing to drop it returns after one length
// check.
//
// An error leaves every listed definition POPULATING on disk, for the next
// open to drop, and the open must fail: the store would otherwise list the
// definition of a statement never acknowledged. A store-level failure
// fail-stops the store (wrapping pagefile.ErrStoreUnavailable). A definition
// whose newest version a recovery loser wrote is dropped once the rollback
// pool has undone it: the drop waits for that rollback, bounded by ctx
// (rmp #3752 F5). Safe for concurrent use; after a success later calls do
// nothing.
func (g *Graph[N, W]) DropUnacknowledgedSchema(ctx context.Context) error {
	if g.unackedCount() == 0 {
		return nil
	}
	select {
	case g.unackedTurn <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("paged: drop unacknowledged schema definitions: %w", ctx.Err())
	}
	defer func() { <-g.unackedTurn }()
	g.unackedMu.Lock()
	defs := slices.Clone(g.unacked) // another failed CREATE may append meanwhile
	g.unackedMu.Unlock()
	if len(defs) == 0 {
		return nil
	}
	var dropped uint64
	drop := func(tx *Tx[N, W]) error {
		dropped = 0
		tx.pastLimit = true
		for _, d := range defs {
			def, ok, err := g.c.Schema.Committed(ctx, d.id)
			if err != nil {
				return err
			}
			if !ok || def.State != record.SchemaPopulating {
				continue
			}
			if err := tx.DropSchema(ctx, d.id); err != nil {
				return err
			}
			dropped++
		}
		return nil
	}
	// A recovery loser may own the newest version of a listed definition
	// until the rollback pool, started by Components.Start, undoes it
	// (newest record first, so after the loser's later writes). Update waits
	// for it within mvcc.DefaultWaitBudget; a larger rollback exhausts that
	// budget, so the drop runs again while ctx lives (rmp #3752 F5). A
	// stopped store ends the loop: its next attempt fails with the fail-stop
	// error, which is not a wait-budget error.
	err := g.Update(ctx, drop)
	for errors.Is(err, mvcc.ErrWaitBudgetExceeded) && ctx.Err() == nil {
		err = g.Update(ctx, drop)
	}
	if err != nil {
		return fmt.Errorf("paged: drop %d unacknowledged schema definitions: %w", len(defs), err)
	}
	g.unackedMu.Lock()
	g.unacked = g.unacked[len(defs):]
	g.unackedMu.Unlock()
	if dropped > 0 {
		cmetrics.IncCounter(metricResumeDropped, dropped)
	}
	return nil
}
