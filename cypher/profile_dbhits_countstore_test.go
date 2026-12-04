package cypher_test

// profile_dbhits_countstore_test.go — the end-to-end db-hits gate on the two
// count-store leaves (rmp #2777).
//
// Both answer a group-by-less count from a maintained counter, and both have a
// fallback behind that counter which reads records. rmp #2760 classified them
// together as UNKNOWN for that reason; rmp #2773 narrowed LabelCountScan's
// fallback and reopened the question. It was settled by MEASURING which arm
// answers on the shapes a real query plans, and the two leaves came out
// DIFFERENTLY:
//
//   - AllNodesCountScan's fallback is INSIDE the operator — Init walks
//     WalkNodeIDs itself — so the operator can count it, and does. Its cell is one
//     count-store read on the counter path and a real count on the walk.
//   - LabelCountScan's is BEHIND THE RESOLVER: lpg.Graph.LabelCountAsOf resolves
//     the filtered bitmap when the churn concerns the counted label, and
//     ResolveLabelCountAsOf reports only (count, ok), so the operator cannot tell
//     which arm answered. rmp #2777 left its cell "?"; rmp #2789 charges it one
//     db-hit per count READ, the unit Neo4j 5.26.0 charges for
//     NodeCountFromCountStore, which does not depend on the arm.
//
// What makes this a gate rather than a restatement is the FALLBACK ARM. The
// reachability was measured, not assumed: ReadView.LiveNodeCountExact declines
// whenever a node-life record is invisible to the reader's snapshot, so an
// ordinary `MATCH (n) RETURN count(*)` takes the walk while ANY other transaction
// holds an uncommitted create — which is what countStoreOpenTx constructs here.
//
// Race-clean; short layer. Nothing here spawns a goroutine of its own.

import (
	"context"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// countStoreNodes is the population both leaves count. It is deliberately not a
// round power of two, so a figure that happened to be a capacity or a chunk size
// could not be mistaken for the count.
const countStoreNodes = 37

// newCountStoreEngine builds countStoreNodes :N nodes and drains the MVCC
// history, so the counter paths are genuinely reachable before any arm below
// deliberately makes them decline.
func newCountStoreEngine(t *testing.T) *cypher.Engine {
	t.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	for i := 0; i < countStoreNodes; i++ {
		id := fmt.Sprintf("cs%d", i)
		if err := g.AddNode(id); err != nil {
			t.Fatalf("AddNode %s: %v", id, err)
		}
		if err := g.SetNodeLabel(id, "N"); err != nil {
			t.Fatalf("SetNodeLabel %s: %v", id, err)
		}
	}
	g.ReclaimNow()
	return cypher.NewEngine(g)
}

// countStoreOpenTx opens an explicit write transaction, creates one labelled node
// inside it, and leaves it UNCOMMITTED for the rest of the subtest. That is the
// state in which a snapshot reader cannot be given the present-time live count,
// so the whole-graph count pushdown must walk instead.
//
// label is the label the uncommitted node carries, and it matters: a write under
// the label being counted also makes lpg.Graph.LabelCountAsOf take its bitmap
// arm, while a write elsewhere leaves it on the raw counter.
func countStoreOpenTx(t *testing.T, eng *cypher.Engine, label string) {
	t.Helper()
	tx, err := eng.BeginTx(context.Background())
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	r, err := tx.Exec("CREATE (x:"+label+" {v:1})", nil)
	if err != nil {
		t.Fatalf("uncommitted CREATE: %v", err)
	}
	for r.Next() {
	}
	if err := r.Err(); err != nil {
		t.Fatalf("uncommitted CREATE drain: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("uncommitted CREATE close: %v", err)
	}
}

// countStoreCell profiles q and returns the named operator's rows and db-hits
// cell. An absent operator is a HARD failure: the arm would otherwise assert
// something about a plan it never built.
func countStoreCell(t *testing.T, eng *cypher.Engine, q, operator string) (rows, hits int64, known bool, plan string) {
	t.Helper()
	plan, err := eng.Profile(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("Profile(%q): %v", q, err)
	}
	r, d, k, found := profiledCells(plan, operator)
	if !found {
		t.Fatalf("the plan for %q holds no %s, so this arm exercises nothing:\n%s",
			q, operator, plan)
	}
	return r, d, k, plan
}

// TestProfileDbHits_CountStoreLeaves is rmp #2777's end-to-end acceptance gate:
// the classification asserted through the public PROFILE surface, on planned
// queries, in both of AllNodesCountScan's directions.
func TestProfileDbHits_CountStoreLeaves(t *testing.T) {
	t.Parallel()
	const (
		allNodes = "MATCH (n) RETURN count(*) AS c"
		labelled = "MATCH (n:N) RETURN count(n) AS c"
	)

	// ── AllNodesCountScan, counter path: ONE count-store read ────────────────
	t.Run("AllNodesCountScan_counterPathIsOneRead", func(t *testing.T) {
		t.Parallel()
		eng := newCountStoreEngine(t)
		rows, hits, known, plan := countStoreCell(t, eng, allNodes, "AllNodesCountScan")
		if !known {
			t.Fatalf("the O(1) count pushdown rendered db-hits %q. It makes one count-store "+
				"read, which is a figure — and it is 1:\n%s",
				exec.DbHitsUnknown, plan)
		}
		if hits != 1 {
			t.Errorf("the O(1) count pushdown reported dbhits=%d, want 1 — one count-store read, "+
				"the charge Neo4j 5.26.0 makes for NodeCountFromCountStore (rmp #2789):\n%s",
				hits, plan)
		}
		// Non-vacuity: a figure measured over an operator that answered nothing, or
		// answered wrongly, would prove nothing at all.
		if rows != 1 {
			t.Fatalf("the count leaf emitted %d rows, want 1:\n%s", rows, plan)
		}
		if got := countStoreScalar(t, eng, allNodes); got != countStoreNodes {
			t.Fatalf("the query returned %d, want %d — the figure describes the wrong "+
				"answer", got, countStoreNodes)
		}
	})

	// ── AllNodesCountScan, fallback: a REAL COUNT ────────────────────────────
	//
	// The direction the acceptance criterion names, and the one a type-level
	// noStorageAccess marker would have got wrong.
	t.Run("AllNodesCountScan_fallbackCountsItsWalk", func(t *testing.T) {
		t.Parallel()
		eng := newCountStoreEngine(t)

		// The control comes FIRST, on the same engine, so the difference below is
		// attributable to the uncommitted transaction and to nothing else.
		_, quiet, quietKnown, quietPlan := countStoreCell(t, eng, allNodes, "AllNodesCountScan")
		if !quietKnown || quiet != 1 {
			t.Fatalf("control: the drained substrate reported dbhits=%d (known=%v), want a "+
				"known 1; without that baseline the arm below compares against nothing:\n%s",
				quiet, quietKnown, quietPlan)
		}

		countStoreOpenTx(t, eng, "N")

		rows, hits, known, plan := countStoreCell(t, eng, allNodes, "AllNodesCountScan")
		if !known {
			t.Fatalf("the fallback rendered db-hits %q; the walk counts its own node ids:\n%s",
				exec.DbHitsUnknown, plan)
		}
		if hits != countStoreNodes {
			t.Errorf("the fallback reported dbhits=%d for a walk of %d live nodes. The charge "+
				"is one node reference per node id WalkNodeIDs yielded, which is what the "+
				"equivalent AllNodesScan reports for the same walk:\n%s",
				hits, countStoreNodes, plan)
		}
		if rows != 1 {
			t.Fatalf("the count leaf emitted %d rows, want 1:\n%s", rows, plan)
		}
		// The two directions must genuinely differ, or a flat figure passes both.
		if hits == quiet {
			t.Errorf("the counter path and the fallback both reported dbhits=%d, so this gate "+
				"no longer distinguishes them:\n%s", hits, plan)
		}
		// The independent oracle: the same whole-graph walk done by the DERIVED
		// scan, which charges one node reference per emitted row. The count leaf's
		// fallback reads the same node ids, so the two may not disagree.
		_, scanHits, scanKnown, scanPlan := countStoreCell(t, eng,
			"MATCH (n) RETURN n", "AllNodesScan")
		if !scanKnown || scanHits != hits {
			t.Errorf("AllNodesScan reported dbhits=%d (known=%v) for the same whole-graph walk "+
				"the count leaf's fallback reported %d for:\n%s",
				scanHits, scanKnown, hits, scanPlan)
		}
		// And the answer is still the snapshot's, so the walk was not a licence to
		// read the uncommitted node.
		if got := countStoreScalar(t, eng, allNodes); got != countStoreNodes {
			t.Errorf("the fallback returned %d, want %d — the uncommitted node must not be "+
				"visible", got, countStoreNodes)
		}
	})

	// ── LabelCountScan: ONE count read, in every substrate state ─────────────
	//
	// The three states differ in whether lpg.Graph.LabelCountAsOf materialises the
	// filtered bitmap, and the operator cannot tell them apart. The charge is per
	// count READ (rmp #2789, user decision D4), so it must be the same 1 in all
	// three; a figure that moved with the arm would be claiming knowledge the
	// operator does not have.
	t.Run("LabelCountScan_chargesOneReadInEveryState", func(t *testing.T) {
		t.Parallel()
		for _, arm := range []struct {
			name  string
			setup func(*testing.T, *cypher.Engine)
		}{
			{"drained substrate", func(*testing.T, *cypher.Engine) {}},
			{"uncommitted write on ANOTHER label", func(t *testing.T, e *cypher.Engine) {
				countStoreOpenTx(t, e, "ZZOther")
			}},
			{"uncommitted write on the COUNTED label", func(t *testing.T, e *cypher.Engine) {
				countStoreOpenTx(t, e, "N")
			}},
		} {
			t.Run(arm.name, func(t *testing.T) {
				t.Parallel()
				eng := newCountStoreEngine(t)
				arm.setup(t, eng)
				rows, hits, known, plan := countStoreCell(t, eng, labelled, "LabelCountScan")
				if !known || hits != 1 {
					t.Errorf("LabelCountScan reported dbhits=%d (known=%v) on a %s, want a "+
						"known 1: one count read per Init, whichever resolver arm answered "+
						"(rmp #2789):\n%s", hits, known, arm.name, plan)
				}
				if rows != 1 {
					t.Fatalf("LabelCountScan emitted %d rows, want 1 — the arm did not run the "+
						"query it names:\n%s", rows, plan)
				}
				if got := countStoreScalar(t, eng, labelled); got != countStoreNodes {
					t.Errorf("the labelled count returned %d, want %d", got, countStoreNodes)
				}
			})
		}
	})
}

// countStoreScalar runs q and returns its single integer column, which is the
// oracle that every db-hits assertion above describes a query that actually
// answered correctly.
func countStoreScalar(t *testing.T, eng *cypher.Engine, q string) int64 {
	t.Helper()
	res, err := eng.Run(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("Run(%q): %v", q, err)
	}
	defer func() { _ = res.Close() }()
	if !res.Next() {
		t.Fatalf("Run(%q) produced no row (err=%v)", q, res.Err())
	}
	v := res.ValueAt(0)
	iv, ok := v.(expr.IntegerValue)
	if !ok {
		t.Fatalf("Run(%q) column 0 is %T, want an integer", q, v)
	}
	return int64(iv)
}
