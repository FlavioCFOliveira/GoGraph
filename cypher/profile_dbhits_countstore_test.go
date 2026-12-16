package cypher_test

// profile_dbhits_countstore_test.go — the end-to-end db-hits gate on the count-store
// leaf (rmp #2777, ported to the paged engine by rmp #3564).
//
// The paged planner answers a group-by-less count with PagedNodeCount, for every
// node and for one label. It reads the durable count store (kernel.CountCursor)
// and charges one db-hit per count read — the unit Neo4j 5.26.0 charges for
// NodeCountFromCountStore (DelegatingQueryContext.scala:596 singleDbHit; rmp
// #2789, user decision D4).
//
// The deleted in-memory AllNodesCountScan declined its counter whenever another
// transaction held an uncommitted create, and this gate measured that fallback
// walk. The paged counter does not decline there: it is exact for any snapshot
// whose deltas are still in its RAM log, plus the reader's own transaction deltas
// (D24, graph/index/count/durable.go), so another transaction's uncommitted write
// changes neither the answer nor the charge. The arms below assert exactly that.
// The counter declines only for a snapshot older than a forced trim of the RAM
// log, which no short public-API scenario reaches.
//
// Race-clean; short layer. Nothing here spawns a goroutine of its own.

import (
	"context"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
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
	g := lpgtest.StringFloat64(t)
	for i := 0; i < countStoreNodes; i++ {
		id := fmt.Sprintf("cs%d", i)
		if err := g.AddNode(id); err != nil {
			t.Fatalf("AddNode %s: %v", id, err)
		}
		if err := g.SetNodeLabel(id, "N"); err != nil {
			t.Fatalf("SetNodeLabel %s: %v", id, err)
		}
	}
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
// queries, for the whole-graph and the labelled count.
func TestProfileDbHits_CountStoreLeaves(t *testing.T) {
	t.Parallel()
	const (
		allNodes = "MATCH (n) RETURN count(*) AS c"
		labelled = "MATCH (n:N) RETURN count(n) AS c"
	)

	// ── Whole-graph count, counter path: ONE count-store read ────────────────
	t.Run("AllNodesCount_counterPathIsOneRead", func(t *testing.T) {
		t.Parallel()
		eng := newCountStoreEngine(t)
		rows, hits, known, plan := countStoreCell(t, eng, allNodes, "PagedNodeCount")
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

	// ── Whole-graph count under another transaction's uncommitted write ──────
	//
	// The deleted AllNodesCountScan declined here and walked every node. The
	// paged counter stays exact — another transaction's deltas are not in the
	// reader's snapshot and are not the reader's own — so the charge stays one
	// count read, the answer stays the snapshot's, and the leaf must not walk.
	t.Run("AllNodesCount_anotherTxsUncommittedWriteIsStillOneRead", func(t *testing.T) {
		t.Parallel()
		eng := newCountStoreEngine(t)
		countStoreOpenTx(t, eng, "N")

		rows, hits, known, plan := countStoreCell(t, eng, allNodes, "PagedNodeCount")
		if !known || hits != 1 {
			t.Errorf("the count leaf reported dbhits=%d (known=%v) while another "+
				"transaction holds an uncommitted create, want a known 1: the paged "+
				"counter answers that snapshot exactly, so nothing is walked:\n%s",
				hits, known, plan)
		}
		if rows != 1 {
			t.Fatalf("the count leaf emitted %d rows, want 1:\n%s", rows, plan)
		}
		// The control: the whole-graph walk the deleted leaf fell back to, which
		// reads one node reference per node. The count leaf must report less.
		_, scanHits, scanKnown, scanPlan := countStoreCell(t, eng,
			"MATCH (n) RETURN n", "AllNodesScan")
		if !scanKnown || scanHits != countStoreNodes {
			t.Fatalf("control: AllNodesScan reported dbhits=%d (known=%v), want %d:\n%s",
				scanHits, scanKnown, countStoreNodes, scanPlan)
		}
		// The uncommitted node must not be visible to the count.
		if got := countStoreScalar(t, eng, allNodes); got != countStoreNodes {
			t.Errorf("the count returned %d, want %d — the uncommitted node must not be "+
				"visible", got, countStoreNodes)
		}
	})

	// ── Labelled count: ONE count read, in every substrate state ─────────────
	//
	// The charge is per count READ (rmp #2789, user decision D4). The paged label
	// counter is exact in all three states — no uncommitted write, one on another
	// label, one on the counted label — so the figure is the same 1 in each.
	t.Run("LabelCount_chargesOneReadInEveryState", func(t *testing.T) {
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
				rows, hits, known, plan := countStoreCell(t, eng, labelled, "PagedNodeCount")
				if !known || hits != 1 {
					t.Errorf("PagedNodeCount reported dbhits=%d (known=%v) on a %s, want a "+
						"known 1: one count read per Init (rmp #2789):\n%s",
						hits, known, arm.name, plan)
				}
				if rows != 1 {
					t.Fatalf("PagedNodeCount emitted %d rows, want 1 — the arm did not run the "+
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
