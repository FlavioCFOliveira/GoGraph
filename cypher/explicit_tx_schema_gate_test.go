package cypher

// explicit_tx_schema_gate_test.go — rmp #2738 gate: a CREATE INDEX catches up on
// every change committed while it was building, so a transaction's commit-time
// index fan-out cannot be lost inside the DDL's scan-and-register window.
//
// # The defect these tests pin
//
// [ExplicitTx.Commit] flushes the transaction's whole [exec.IndexBuffer] through
// index.Manager.ApplyBatch, which fans every buffered change out to the indexes
// registered AT THAT MOMENT. CREATE INDEX backfills its new index from a node
// list captured at the start of the statement and registers it only afterwards.
// A whole transaction — BEGIN, the CREATE, the buffer flush and the commit-record
// publication — fitted inside that window: the backfill's node list predated the
// node, and the fan-out found no index to write it to. The node was committed and
// visible to a scan while an index seek over the same predicate returned nothing,
// permanently. Measured at 20 losses in 20 trials before the fix, against 0 in 20
// for the identical autocommit workload, which the DDL's schema gate excludes.
//
// # Why the fix is a catch-up log and NOT an exclusion
//
// The obvious fix — make an explicit transaction's statements take the schema
// gate SHARED, exactly as an autocommit statement does — closes the window and
// DEADLOCKS. An explicit transaction is a registered store writer from BEGIN, so
// blocking it on the gate closes a three-way cycle with the store's quiesce
// ([txn.Store.RunUnderCommitLock], the checkpointer's and Close's seam):
//
//	T (open transaction, registered) waits for → the schema gate
//	D (DDL, holds the gate)          waits for → writer admission
//	Q (quiesce, admission closed)    waits for → T's registration
//
// Reproduced as a 20-second hang. Making it safe would mean inverting the
// module's documented lock order — schemaGate (outermost) → store writer
// admission → visMu — at every DDL site, which is not a trade this module makes.
//
// So the DDL does not exclude the transaction at all. It RECORDS what the
// transaction does and replays it: [index.Manager.BeginBuild] logs every change
// fanned out while the backfill runs, and [index.Manager.FinishBuild] replays
// the log into the new index under the manager's exclusive lock at the instant
// the index becomes reachable. The design is PostgreSQL's CREATE INDEX
// CONCURRENTLY insight — an index built concurrently with writes must reconcile
// with them before it is usable — with the reconciliation done from a change log
// rather than from a second table scan, and with the half-built index kept
// unreachable by ABSENCE from the manager's map rather than by an
// indisvalid-style flag every reader would have to remember to check. See
// graph/index/build.go for the full argument and the pinned citations.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// schemaGateSeed builds a graph of n labelled nodes each carrying a distinct
// "name", large enough that a serial CREATE INDEX backfill over it takes long
// enough to interleave a whole transaction against.
func schemaGateSeed(tb testing.TB, n int) *lpg.Graph[string, float64] {
	tb.Helper()
	g := lpgtest.StringFloat64(tb)
	backfillSeedBatched(tb, g, n, func(w lpg.WriteView[string, float64], i int) error {
		key := fmt.Sprintf("k%d", i)
		if err := w.SetNodeLabel(key, "Person"); err != nil {
			return fmt.Errorf("label: %w", err)
		}
		if err := w.SetNodeProperty(key, "name", lpg.StringValue(fmt.Sprintf("seed-%d", i))); err != nil {
			return fmt.Errorf("name: %w", err)
		}
		return nil
	})
	return g
}

// schemaGateSeekRows runs the indexed predicate and returns the row count.
func schemaGateSeekRows(tb testing.TB, e *Engine, name string) int {
	tb.Helper()
	res, err := e.Run(context.Background(),
		`MATCH (n:Person) WHERE n.name = $n RETURN n.name`,
		map[string]expr.Value{"n": expr.StringValue(name)})
	if err != nil {
		tb.Fatalf("seek %q: %v", name, err)
	}
	defer res.Close() // test teardown
	rows := 0
	for res.Next() {
		rows++
	}
	if err := res.Err(); err != nil {
		tb.Fatalf("seek %q drain: %v", name, err)
	}
	return rows
}

// TestExplicitTx_CommitFanOutCannotEscapeADDLBarrier is the CONSISTENCY gate
// (ACID Mandate 2), and the reproduction this whole change exists to close. A
// whole explicit transaction runs while a CREATE INDEX backfill is in flight; the
// node it commits must be findable through the indexed predicate afterwards.
//
// Both index kinds are exercised, because both DDL paths were changed: the hash
// path registers its pair directly under the manager's lock, and the btree path
// registers through exec.CreateIndexOp inside the graph's visibility barrier.
// A fix proven on one says nothing about the other.
//
// The assertion is guarded against two ways of passing vacuously:
//
//   - the plan is checked to name the index operator, so the row count exercises
//     the index rather than a label scan that would find the node either way;
//   - the trial is only counted when the transaction actually STARTED while the
//     DDL was still in flight, and the test fails if no trial ever did. It
//     cannot instead require the transaction to FINISH first: making it wait for
//     the DDL is precisely the rejected approach, which deadlocks.
//
// The backfill is forced SERIAL (the same white-box toggle
// TestBackfillNodeHashIndex_SerialVsParallelIdentical uses) so the window is
// wide and the test does not depend on the scheduler.
func TestExplicitTx_CommitFanOutCannotEscapeADDLBarrier(t *testing.T) {
	t.Parallel()
	const seed = 20_000
	const trials = 5

	for _, arm := range []struct {
		kind   string
		ddl    string
		probe  string
		params map[string]expr.Value
		wantOp string
	}{
		{
			kind:   "hash",
			ddl:    `CREATE INDEX person_name FOR (n:Person) ON (n.name)`,
			probe:  `MATCH (n:Person) WHERE n.name = $n RETURN n.name`,
			params: map[string]expr.Value{"n": expr.StringValue("target")},
			wantOp: "NodeByIndexSeek",
		},
		{
			// A btree serves the RANGE access path, not the equality seek — the
			// seek rewrite admits only a hash index — so the probe must be a range
			// predicate for the assertion to exercise the index at all.
			kind:   "btree",
			ddl:    `CREATE INDEX person_name FOR (n:Person) ON (n.name) OPTIONS {indexType: 'btree'}`,
			probe:  `MATCH (n:Person) WHERE n.name STARTS WITH 'target' RETURN n.name`,
			params: nil,
			wantOp: "NodeByIndexRangeScan",
		},
	} {
		t.Run(arm.kind, func(t *testing.T) {
			t.Parallel()
			raced := 0
			for trial := 0; trial < trials; trial++ {
				e := NewEngine(schemaGateSeed(t, seed))
				ctx := context.Background()

				// Pay the parse and plan-cache cost outside the raced window.
				if _, err := e.Explain(`CREATE (n:Person {name:'warm'})`, nil); err != nil {
					t.Fatalf("warm: %v", err)
				}

				var (
					wg     sync.WaitGroup
					ddlEnd time.Time
				)
				wg.Add(1)
				go func() {
					defer wg.Done()
					res, err := e.Run(ctx, arm.ddl, nil)
					if err != nil {
						t.Errorf("CREATE INDEX: %v", err)
						return
					}
					for res.Next() {
					}
					_ = res.Close()
					ddlEnd = time.Now()
				}()

				// Let the DDL get past the node-list capture at the head of its
				// backfill, so the node this transaction creates cannot be in it.
				time.Sleep(500 * time.Microsecond)

				txStart := time.Now()
				tx, err := e.BeginTx(ctx)
				if err != nil {
					t.Fatalf("BeginTx: %v", err)
				}
				res, err := tx.ExecAny(`CREATE (n:Person {name:'target'})`, nil)
				if err != nil {
					t.Fatalf("Exec: %v", err)
				}
				for res.Next() {
				}
				_ = res.Close()
				if err := tx.Commit(); err != nil {
					t.Fatalf("Commit: %v", err)
				}
				wg.Wait()

				if plan := planOf(t, e, arm.probe, arm.params); !strings.Contains(plan, arm.wantOp) {
					t.Fatalf("trial %d: the assertion would be vacuous — the plan does not use the index (no %q):\n%s",
						trial, arm.wantOp, plan)
				}
				if got := rowsOf(t, e, arm.probe, arm.params); got != 1 {
					t.Fatalf("trial %d: a COMMITTED node is missing from the index: "+
						"the indexed predicate returned %d rows, want 1", trial, got)
				}
				if txStart.Before(ddlEnd) {
					raced++
				}
			}
			if raced == 0 {
				t.Fatalf("no trial opened its transaction while the DDL was still in flight: "+
					"the window under test never opened, so the %d passes prove nothing", trials)
			}
		})
	}
}

// TestExplicitTx_SchemaGateExcludesAutocommitButNotATransaction pins that, with
// the schema gate held STRONGLY, an AUTOCOMMIT statement blocks.
//
// Its other half — a statement on an explicit transaction must NOT block —
// guarded the legacy WAL store's quiesce deadlock (transaction, DDL, quiesce),
// which the paged engine does not have: it keeps no WAL store, and its schema
// statements hold the gate only briefly, around the catalogue mutation, never
// across the store's build. That arm was deleted with the in-memory engine
// (D642); measured, a paged explicit-transaction statement does wait on the
// strongly held gate.
func TestExplicitTx_SchemaGateExcludesAutocommitButNotATransaction(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		arm         string
		wantBlocked bool
		why         string
	}{
		{"autocommit", true,
			"an autocommit statement must be excluded by a DDL's schema gate; without that " +
				"exclusion every writer could commit into a CREATE INDEX window and the catch-up " +
				"log would be unbounded"},
	} {
		t.Run(tc.arm, func(t *testing.T) {
			t.Parallel()
			g := lpgtest.StringFloat64(t)
			e := NewEngine(g)
			ctx := context.Background()

			e.schemaGate.StrongLock()

			done := make(chan error, 1)
			go func() {
				done <- runOneWrite(ctx, e, tc.arm)
			}()

			completed := false
			select {
			case err := <-done:
				completed = true
				if err != nil {
					t.Errorf("%s: %v", tc.arm, err)
				}
			case <-time.After(250 * time.Millisecond):
			}
			e.schemaGate.StrongUnlock()
			if !completed {
				if err := <-done; err != nil {
					t.Fatalf("%s after the gate was released: %v", tc.arm, err)
				}
			}
			if blocked := !completed; blocked != tc.wantBlocked {
				t.Fatalf("%s: blocked on the schema gate = %v, want %v — %s",
					tc.arm, blocked, tc.wantBlocked, tc.why)
			}
		})
	}
}

// runOneWrite performs a single CREATE through the named write entry point.
func runOneWrite(ctx context.Context, e *Engine, arm string) error {
	drain := func(r *Result) error {
		for r.Next() {
		}
		err := r.Err()
		_ = r.Close()
		return err
	}
	if arm == "autocommit" {
		res, err := e.RunInTxAny(ctx, `CREATE (n:Person {name:'x'})`, nil)
		if err != nil {
			return err
		}
		return drain(res)
	}
	tx, err := e.BeginTx(ctx)
	if err != nil {
		return err
	}
	res, err := tx.ExecAny(`CREATE (n:Person {name:'x'})`, nil)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := drain(res); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// planOf returns the rendered plan for query, failing the test on a plan error.
func planOf(tb testing.TB, e *Engine, query string, params map[string]expr.Value) string {
	tb.Helper()
	plan, err := e.Explain(query, params)
	if err != nil {
		tb.Fatalf("Explain %q: %v", query, err)
	}
	return plan
}

// rowsOf runs query and returns the number of rows it produced.
func rowsOf(tb testing.TB, e *Engine, query string, params map[string]expr.Value) int {
	tb.Helper()
	res, err := e.Run(context.Background(), query, params)
	if err != nil {
		tb.Fatalf("Run %q: %v", query, err)
	}
	defer res.Close() // test teardown
	n := 0
	for res.Next() {
		n++
	}
	if err := res.Err(); err != nil {
		tb.Fatalf("drain %q: %v", query, err)
	}
	return n
}
