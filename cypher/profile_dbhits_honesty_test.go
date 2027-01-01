package cypher_test

// profile_dbhits_honesty_test.go — rmp #2720.
//
// PROFILE's `dbhits=` column is not one kind of figure. For a scan or seek it is
// DERIVED from the emitted row count on the contract that such an operator reads
// one record per row; for a variable-length expansion it is MEASURED; for several
// operators that read storage it was 0, indistinguishable from a genuine zero —
// until rmp #2760 gave the figure an explicit UNKNOWN state, rendered "?". The
// output still does not say whether a NUMBER is measured or derived; it does now
// say when there is no number at all.
//
// This file is the gate on the parts of that which are claims about behaviour
// rather than about presentation. Each test is written so it FAILS on the
// misleading form:
//
//  1. A variable-length expansion's db-hits must NOT be its row count. The
//     control is the same BFS with a wider emission window: `[*1..3]` and
//     `[*3..3]` traverse the SAME relationship slots on this graph and emit 202
//     rows and 1 row, so a figure that tracks rows moves 202x while the storage
//     work does not move at all. Before the counter was wired, `[*3..3]` reported
//     dbhits=1.
//  2. A type-filtered single-hop expand under-reports, and the test pins the
//     CURRENT number rather than a corrected one — deliberately. The correction
//     needs a per-slot counter the operator does not have and that a non-PROFILE
//     run would pay for, so the divergence stands as a known property. Pinning it
//     is what stops it being re-described as an exact count in a future doc: the
//     test fails if the number silently changes, in EITHER direction.
//  3. The morsel-parallel leaves must report the node references their workers
//     consumed, and must report the SAME figure as the serial plan for the same
//     query on the same graph. This gate inverted at rmp #2762: it used to assert
//     the cell rendered "?" because nothing counted the walk, having asserted
//     before rmp #2760 only that the plan line said so in words (#2720). What it
//     asserts now is parity across the parallel threshold — the setting the reader
//     did not choose — for all THREE leaves, each driven by a query whose row count
//     differs from its node walk so that a rows-derived figure cannot pass.
//
// Peer behaviour these gates were calibrated against, read in source: Neo4j
// 5.26.16 counts REAL kernel cursor accesses (OperatorProfileEvent implements
// KernelReadTracer) and charges a hit for a record it read and then rejected
// (DefaultNodeCursor.java:199-210), and leaves a cell it could not measure BLANK
// rather than zero (renderAsTreeTable.scala:415-431), printing "x + ?" for an
// incomplete total (renderSummary.scala:37-44). Memgraph's ACTUAL HITS is a count
// of Pull() invocations (scoped_profile.hpp:58), not of storage accesses, so it is
// derived too — GoGraph's derivation is not unusual among the incumbents; the
// absence of a marker for it is.

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// runHonestyWrite executes a writing statement and drains it. The name is local
// to this file: cypher_test already has a runWrite with a different signature.
func runHonestyWrite(t *testing.T, eng *cypher.Engine, q string) {
	t.Helper()
	r, err := eng.RunInTx(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("run %q: %v", q, err)
	}
	for r.Next() {
	}
	if err := r.Err(); err != nil {
		t.Fatalf("drain %q: %v", q, err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("close %q: %v", q, err)
	}
}

// profiledCells returns the (rows, dbhits) an operator reported, located by the
// prefix of its rendered line, plus whether the db-hits cell was a FIGURE at all.
// It reads Engine.Profile's indented tree rather than the table so a change to
// either renderer cannot make the gate vacuous by simply not finding the
// operator — found is returned and every caller asserts it.
//
// dbhitsKnown is false when the cell rendered as exec.DbHitsUnknown ("?"), in
// which case dbhits is 0 and means nothing. Parsing the "?" explicitly rather
// than letting a numeric scan fail is deliberate: since rmp #2760 a "?" is a
// legitimate rendering, and a parser that returned found=false for it would turn
// every gate below into a t.Fatalf about the harness instead of a statement
// about the engine.
func profiledCells(plan, operator string) (rows, dbhits int64, dbhitsKnown, found bool) {
	for _, line := range strings.Split(plan, "\n") {
		trimmed := strings.TrimLeft(line, "│└├─ ")
		if !strings.HasPrefix(trimmed, operator) {
			continue
		}
		f, ok := profiledFields(trimmed)
		if !ok {
			return 0, 0, false, false
		}
		r, err := strconv.ParseInt(f["rows"], 10, 64)
		if err != nil {
			return 0, 0, false, false
		}
		cell, present := f["dbhits"]
		if !present {
			return 0, 0, false, false
		}
		if cell == exec.DbHitsUnknown {
			return r, 0, false, true
		}
		d, err := strconv.ParseInt(cell, 10, 64)
		if err != nil {
			return 0, 0, false, false
		}
		return r, d, true, true
	}
	return 0, 0, false, false
}

// profiledFields splits the "(k=v, k=v, ...)" measurement suffix of one rendered
// plan line into its pairs.
//
// It replaced an fmt.Sscanf of the fixed shape "(rows=%d, dbhits=%s time=%s",
// which broke the moment rmp #2764 inserted an OPTIONAL "removed=" cell between
// two of those three. A positional parser encodes the renderer's field ORDER into
// every caller; this one encodes only the separator, so adding, moving or omitting
// a cell leaves the gates below reading the cells they actually name.
//
// No rendered value contains ", ", which is what makes the split exact: rows,
// db-hits and removed are decimal counts or "?", the estimate is a count with an
// optional "~" and a one-word provenance tag, and a time.Duration rounded to a
// microsecond never contains a space.
//
// The ANCHOR is the one thing that is still positional, and it has to be: the
// group has to be found before it can be split. rmp #2765 put an OPTIONAL
// "est. rows=" cell at the FRONT of it — where both reference engines put the
// estimate, immediately before the row count it is compared with — so the group no
// longer always begins with "rows=". Both openings are tried, and the estimate's
// first because it is the one that can precede the other.
func profiledFields(trimmed string) (map[string]string, bool) {
	i := strings.Index(trimmed, "(est. rows=")
	if i < 0 {
		i = strings.Index(trimmed, "(rows=")
	}
	if i < 0 {
		return nil, false
	}
	body := trimmed[i+1:]
	j := strings.LastIndex(body, ")")
	if j < 0 {
		return nil, false
	}
	out := map[string]string{}
	for _, kv := range strings.Split(body[:j], ", ") {
		k, v, found := strings.Cut(kv, "=")
		if !found {
			return nil, false
		}
		out[k] = v
	}
	return out, true
}

// profiledRemoved reports the "removed=" cell of the first line naming operator,
// and whether that cell was rendered at all (rmp #2764).
//
// The two booleans are distinct on purpose and both are load bearing. found=false
// means no line named the operator, which is a HARNESS failure — the query did not
// plan what the test believed. known=false means the line was there and carried NO
// removed cell, which is an ENGINE statement: this operator removes no rows. A
// helper that collapsed the two would let a mis-planned query pass as a proof that
// the figure is correctly omitted.
func profiledRemoved(plan, operator string) (removed int64, known, found bool) {
	for _, line := range strings.Split(plan, "\n") {
		trimmed := strings.TrimLeft(line, "│└├─ ")
		if !strings.HasPrefix(trimmed, operator) {
			continue
		}
		f, ok := profiledFields(trimmed)
		if !ok {
			return 0, false, false
		}
		cell, present := f["removed"]
		if !present {
			return 0, false, true
		}
		n, err := strconv.ParseInt(cell, 10, 64)
		if err != nil {
			return 0, false, false
		}
		return n, true, true
	}
	return 0, false, false
}

// broomGraph builds a Root with `fan` out-edges, of which exactly one continues
// into a 3-hop chain. A BFS bounded at 3 hops therefore traverses fan+2
// relationship slots WHATEVER emission window it is given, which is what makes
// the two arms of the first gate comparable.
func broomGraph(t *testing.T, fan int) *cypher.Engine {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	eng := cypher.NewEngine(g)
	t.Cleanup(func() { _ = eng.Close() })
	runHonestyWrite(t, eng, "CREATE (:Root {k:0})")
	for i := 0; i < fan; i++ {
		runHonestyWrite(t, eng, fmt.Sprintf("MATCH (r:Root) CREATE (r)-[:E]->(:Mid {i:%d})", i))
	}
	runHonestyWrite(t, eng, "MATCH (m:Mid {i:0}) CREATE (m)-[:E]->(:X {i:0})")
	runHonestyWrite(t, eng, "MATCH (x:X {i:0}) CREATE (x)-[:E]->(:Y {i:0})")
	return eng
}

// TestProfileDbHits_VarLengthExpandCountsTraversalsNotRows is gate 1.
//
// The oracle is a CONTROL ARM, not a constant: `[*1..3]` emits one row per
// relationship slot the BFS enqueues, so its row count IS the number of slots
// traversed, measured by the engine itself on this run. `[*3..3]` runs the same
// BFS to the same depth and emits one row. A db-hits figure derived from rows
// reports the control's count for the control and 1 for the narrow window; a
// figure measured at the traversal reports the same count for both.
func TestProfileDbHits_VarLengthExpandCountsTraversalsNotRows(t *testing.T) {
	t.Parallel()
	const fan = 200
	eng := broomGraph(t, fan)
	ctx := context.Background()

	wide, err := eng.Profile(ctx, "MATCH (r:Root)-[*1..3]->(z) RETURN z", nil)
	if err != nil {
		t.Fatalf("Profile(wide): %v", err)
	}
	narrow, err := eng.Profile(ctx, "MATCH (r:Root)-[*3..3]->(z) RETURN z", nil)
	if err != nil {
		t.Fatalf("Profile(narrow): %v", err)
	}

	wideRows, wideHits, wideKnown, ok := profiledCells(wide, "PagedVarLengthExpand")
	if !ok {
		t.Fatalf("no PagedVarLengthExpand in the wide plan, so this gate covers nothing:\n%s", wide)
	}
	narrowRows, narrowHits, narrowKnown, ok := profiledCells(narrow, "PagedVarLengthExpand")
	if !ok {
		t.Fatalf("no PagedVarLengthExpand in the narrow plan, so this gate covers nothing:\n%s", narrow)
	}

	// Non-vacuity: the two arms must really differ in what they EMIT, or the
	// comparison below proves nothing.
	if wideRows == narrowRows {
		t.Fatalf("both arms emitted %d rows; the graph no longer separates the "+
			"emission window from the traversal, so this gate is vacuous\nwide:\n%s\nnarrow:\n%s",
			wideRows, wide, narrow)
	}
	if narrowRows != 1 {
		t.Errorf("the narrow arm emitted %d rows, want 1 — the broom graph has exactly "+
			"one 3-hop path:\n%s", narrowRows, narrow)
	}
	// The traversal count the control measured.
	// Both arms must report a FIGURE. Since rmp #2760 an operator that claims none
	// of the three db-hits markers renders "?", so an accidental removal of
	// VarLengthExpand's storageAccessCounter would make every comparison below
	// compare 0 with 0 and pass. This is the guard against that.
	if !wideKnown || !narrowKnown {
		t.Fatalf("VarLengthExpand rendered its db-hits as unknown (wide known=%v, "+
			"narrow known=%v). It implements exec's storageAccessCounter, so its "+
			"figure is MEASURED and must render as a number:\nwide:\n%s\nnarrow:\n%s",
			wideKnown, narrowKnown, wide, narrow)
	}
	if wideHits != wideRows {
		t.Errorf("wide arm: dbhits=%d but rows=%d; on `[*1..3]` every enqueued slot "+
			"becomes a row, so the two must agree:\n%s", wideHits, wideRows, wide)
	}
	if narrowHits != wideHits {
		t.Errorf("VarLengthExpand reported dbhits=%d for `[*3..3]` and dbhits=%d for "+
			"`[*1..3]`. Both run the SAME level-synchronous BFS over the same %d "+
			"relationship slots and differ only in which hop counts they emit, so a "+
			"db-hits figure that moves between them is tracking rows, not storage "+
			"reads (rmp #2720).\nnarrow:\n%s\nwide:\n%s",
			narrowHits, wideHits, wideHits, narrow, wide)
	}
	if narrowHits <= narrowRows {
		t.Errorf("narrow arm: dbhits=%d <= rows=%d. A traversal that emitted one row "+
			"after walking a %d-way fan cannot honestly report %d storage reads:\n%s",
			narrowHits, narrowRows, fan, narrowHits, narrow)
	}
}

// TestProfileDbHits_TypeFilteredExpandCountsSlotsWalked is gate 2: a single-hop
// PagedExpand must report the adjacency slots it READ, not the ones it emitted.
//
// The paged adjacency is grouped by relationship type (store/kernel
// RelTraversalCursor). The untyped arm reads every group of the Root, 8 slots;
// the typed arm reads the :KNOWS group alone, 1 slot, and never the 7 :LIKES
// slots. The two arms must therefore differ by exactly the 7 slots of the groups
// the typed hop skips. On the deleted CSR engine both arms walked the same run and
// reported 8 (rmp #2761); the definition — one db-hit per slot read — is
// unchanged, only the storage stopped performing the extra reads (rmp #3564).
//
// The rows are asserted too, in both arms, so a figure that merely tracked rows
// cannot pass on the untyped arm's 8 without also matching the typed arm's 1.
//
// Neo4j 5.26.16 defines the figure the same way: RecordRelationshipTraversalCursor
// calls tracer.onRelationship() per record it reads, and a typed traversal over a
// node with relationship groups reads only the requested group.
func TestProfileDbHits_TypeFilteredExpandCountsSlotsWalked(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	eng := cypher.NewEngine(g)
	t.Cleanup(func() { _ = eng.Close() })
	// Seven :LIKES and one :KNOWS: eight slots in two type groups. An untyped
	// hop reads both groups; a :KNOWS hop reads its one-slot group alone.
	const others = 7
	const slots = others + 1
	runHonestyWrite(t, eng, "CREATE (:Root {k:0})")
	for i := 0; i < others; i++ {
		runHonestyWrite(t, eng, fmt.Sprintf("MATCH (r:Root) CREATE (r)-[:LIKES]->(:Leaf {i:%d})", i))
	}
	runHonestyWrite(t, eng, "MATCH (r:Root) CREATE (r)-[:KNOWS]->(:Leaf {i:999})")

	ctx := context.Background()
	all, err := eng.Profile(ctx, "MATCH (r:Root)-->(b) RETURN b", nil)
	if err != nil {
		t.Fatalf("Profile(unfiltered): %v", err)
	}
	filtered, err := eng.Profile(ctx, "MATCH (r:Root)-[:KNOWS]->(b) RETURN b", nil)
	if err != nil {
		t.Fatalf("Profile(filtered): %v", err)
	}

	allRows, allHits, allKnown, ok := profiledCells(all, "PagedExpand")
	if !ok {
		t.Fatalf("no PagedExpand in the unfiltered plan:\n%s", all)
	}
	filteredRows, filteredHits, filteredKnown, ok := profiledCells(filtered, "PagedExpand")
	if !ok {
		t.Fatalf("no PagedExpand in the filtered plan:\n%s", filtered)
	}

	// Expand implements exec.storageAccessCounter since rmp #2761, so both cells are
	// MEASURED figures and must render as numbers. A "?" here would mean the counter
	// was dropped, which would make every assertion below unobservable.
	if !allKnown || !filteredKnown {
		t.Fatalf("Expand rendered its db-hits as unknown (unfiltered known=%v, "+
			"filtered known=%v); it counts its own adjacency slots, so the cell is a "+
			"measured figure:\nunfiltered:\n%s\nfiltered:\n%s",
			allKnown, filteredKnown, all, filtered)
	}
	if allRows != slots || filteredRows != 1 {
		t.Fatalf("the arms emitted %d and %d rows, want %d and 1 — the graph no longer "+
			"has the shape this gate needs:\nunfiltered:\n%s\nfiltered:\n%s",
			allRows, filteredRows, slots, all, filtered)
	}
	if allHits != slots {
		t.Errorf("the unfiltered expand reported dbhits=%d, want %d — one per slot of "+
			"the Root's adjacency, every type group read:\n%s", allHits, slots, all)
	}
	// The paged adjacency is grouped by relationship type (store/kernel
	// RelTraversalCursor), so the typed hop reads the :KNOWS group alone and
	// never reads the 7 :LIKES slots. Charging them would report reads that did
	// not happen; Neo4j charges a typed traversal over a grouped node the same
	// way, per record of the requested group (rmp #3564).
	if filteredHits != 1 {
		t.Errorf("the type-filtered expand reported dbhits=%d, want 1 — the one slot "+
			"of the :KNOWS group it read. The %d :LIKES slots live in another type "+
			"group the cursor never opens:\n%s", filteredHits, others, filtered)
	}
	if got := allHits - filteredHits; got != others {
		t.Errorf("the two arms differ by %d db-hits, want %d — exactly the slots of the "+
			"type groups the typed hop does not read:\nunfiltered:\n%s\nfiltered:\n%s",
			got, others, all, filtered)
	}
}

// TestProfileDbHits_ColumnarExpandCountsSlotsWalked is gate 2's columnar arm.
//
// The columnar presentation of a traversal is a DIFFERENT operator in the plan —
// `columnarPagedExpand`, an exec.columnarPagedExpand embedding the same
// *exec.PagedExpand — and it is driven through FillChunk, not Next, so it advances
// the same cursor from a different state machine
// ([PagedExpand.advanceInputChunk] rather than [PagedExpand.Next]). A correction
// applied to the row path alone would leave the identical query reporting two
// different figures according to whether the planner chose the chunked chain,
// which is the very failure mode rmp #2720 recorded for the parallel threshold.
//
// The chain is engaged by a post-traversal property filter over the far node
// (rmp #2106): scan → columnarPagedExpand → ColumnarFilter → ColumnarProject. The
// operator name in the rendered plan is what proves it engaged; a fallback to row
// mode would print "PagedExpand" and this test would not find its subject.
func TestProfileDbHits_ColumnarExpandCountsSlotsWalked(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	eng := cypher.NewEngine(g)
	t.Cleanup(func() { _ = eng.Close() })
	// Seven :LIKES and one :KNOWS: eight slots in two type groups. An untyped
	// hop reads both groups; a :KNOWS hop reads its one-slot group alone.
	const others = 7
	const slots = others + 1
	runHonestyWrite(t, eng, "CREATE (:Root {k:0})")
	for i := 0; i < others; i++ {
		runHonestyWrite(t, eng, fmt.Sprintf("MATCH (r:Root) CREATE (r)-[:LIKES]->(:Leaf {v:%d})", i))
	}
	runHonestyWrite(t, eng, "MATCH (r:Root) CREATE (r)-[:KNOWS]->(:Leaf {v:999})")

	ctx := context.Background()
	all, err := eng.Profile(ctx, "MATCH (r:Root)-->(p) WHERE p.v >= 0 RETURN p.v", nil)
	if err != nil {
		t.Fatalf("Profile(unfiltered): %v", err)
	}
	filtered, err := eng.Profile(ctx, "MATCH (r:Root)-[:KNOWS]->(p) WHERE p.v >= 0 RETURN p.v", nil)
	if err != nil {
		t.Fatalf("Profile(filtered): %v", err)
	}

	allRows, allHits, allKnown, ok := profiledCells(all, "columnarPagedExpand")
	if !ok {
		t.Fatalf("no columnarPagedExpand in the unfiltered plan — the columnar chain did not "+
			"engage, so this test has no subject:\n%s", all)
	}
	filteredRows, filteredHits, filteredKnown, ok := profiledCells(filtered, "columnarPagedExpand")
	if !ok {
		t.Fatalf("no columnarPagedExpand in the filtered plan — the columnar chain did not "+
			"engage, so this test has no subject:\n%s", filtered)
	}
	if !allKnown || !filteredKnown {
		t.Fatalf("columnarExpand rendered its db-hits as unknown (unfiltered known=%v, "+
			"filtered known=%v); it embeds *exec.Expand and inherits its counter:\n"+
			"unfiltered:\n%s\nfiltered:\n%s", allKnown, filteredKnown, all, filtered)
	}
	if allRows != slots || filteredRows != 1 {
		t.Fatalf("the arms emitted %d and %d rows, want %d and 1 — the graph no longer "+
			"has the shape this gate needs:\nunfiltered:\n%s\nfiltered:\n%s",
			allRows, filteredRows, slots, all, filtered)
	}
	if allHits != slots || filteredHits != 1 {
		t.Errorf("the columnar arms reported dbhits=%d and dbhits=%d, want %d and 1. The "+
			"FillChunk path reads the same type groups as the Next path — every group "+
			"untyped, the :KNOWS group alone typed — and must report the same slot "+
			"counts (rmp #2761, #3564):\nunfiltered:\n%s\nfiltered:\n%s",
			allHits, filteredHits, slots, all, filtered)
	}
}

// parallelHonestyNodes is the fixture size for gate 3. It sits above the subject
// arm's threshold and below the control arm's, which is the only difference
// between the two engines.
const parallelHonestyNodes = 2000

// parallelHonestyGroups is the number of distinct `v` values the fixture carries,
// so a GROUP BY over `v` yields far fewer rows than there are nodes. That gap is
// what makes gate 3's aggregate arm discriminating.
const parallelHonestyGroups = 100

// parallelHonestyEngine seeds a fresh engine holding parallelHonestyNodes :B
// nodes, each with a group property `v` in [0, parallelHonestyGroups) and a
// distinct `k`. threshold is the engine's ParallelScanThreshold: pass a low value
// for the parallel arm and one above the node count for the serial control.
func parallelHonestyEngine(t *testing.T, threshold int) *cypher.Engine {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	eng := cypher.NewEngineWithOptions(g, cypher.EngineOptions{ParallelScanThreshold: threshold})
	t.Cleanup(func() { _ = eng.Close() })
	for i := 0; i < parallelHonestyNodes; i++ {
		runHonestyWrite(t, eng, fmt.Sprintf("CREATE (:B {v:%d, k:%d})", i%parallelHonestyGroups, i))
	}
	return eng
}

// TestProfileDbHits_ParallelLeavesCountTheirWorkersNodeWalk is gate 3.
//
// # What it used to assert, and why that inverted
//
// This gate was TestProfileDbHits_ParallelLeafDeclaresItsGap, and it asserted the
// OPPOSITE of what it asserts now: that a morsel-parallel leaf renders its db-hits
// cell as unknown ("?") because nothing counted its workers' node walk. Its own
// failure message said what would have to happen for it to be rewritten — "if a
// later task (#2762) taught the leaf to count, this gate is what forces its
// documentation and its markers to be updated together". rmp #2762 is that task,
// and this is that rewrite.
//
// # The shape of each arm
//
// One arm per leaf, and each arm is a PAIR of PROFILE runs over IDENTICAL graphs
// that differ only in ParallelScanThreshold — the setting a reader never chose and
// cannot see in the output. The subject arm plans the morsel-parallel leaf; the
// control arm plans the serial pipeline. The assertion is that the two report the
// SAME db-hits figure for the same work, which is precisely what
// docs/explain-profile-honesty-audit-2026-09-03.md §3 refutation 3 measured them
// failing to do:
//
//	ParallelScanThreshold = 20000 :  NodeByLabelScan     rows=2000  dbhits=2000
//	ParallelScanThreshold = 10    :  ParallelScanProject rows=2000  dbhits=0
//
// # Why each arm is discriminating rather than coincidental
//
// A gate whose expected db-hits equalled the expected rows would pass on a leaf
// marked [exec.StorageRecordScan], which derives db-hits FROM rows — the exact
// misreport rmp #2762 had to avoid. Every arm therefore drives a shape whose row
// count differs from its node walk:
//
//   - the fused scan carries a WHERE admitting 1 in parallelHonestyGroups nodes,
//     so rows=20 against dbhits=2000;
//   - the aggregate groups 2000 nodes into 100, so rows=100;
//   - the bare count is no longer a parallel arm: since rmp #3192 it plans the
//     O(1) count store on both sides of the threshold, which is what its arm
//     asserts instead.
//
// Each arm asserts the inequality explicitly, so an accidental fixture change that
// made rows equal the node count would fail here rather than quietly making the
// arm vacuous.
func TestProfileDbHits_ParallelLeavesCountTheirWorkersNodeWalk(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// profile runs q at the given threshold and returns the rendered plan.
	profile := func(t *testing.T, threshold int, q string) string {
		t.Helper()
		plan, err := parallelHonestyEngine(t, threshold).Profile(ctx, q, nil)
		if err != nil {
			t.Fatalf("Profile(threshold=%d, %q): %v", threshold, q, err)
		}
		return plan
	}
	const (
		parallelThreshold = 10
		serialThreshold   = parallelHonestyNodes * 10
	)

	// cells locates one operator and fails the arm — rather than returning a zero —
	// when it is absent, because an absent operator means the arm planned something
	// else entirely and proved nothing.
	cells := func(t *testing.T, plan, operator, role string) (rows, hits int64) {
		t.Helper()
		r, d, known, ok := profiledCells(plan, operator)
		if !ok {
			t.Fatalf("the %s arm planned no %s, so this arm covers NOTHING — it did not "+
				"exercise the operator it names:\n%s", role, operator, plan)
		}
		if !known {
			t.Fatalf("the %s arm's %s rendered its db-hits as %q. Since rmp #2762 every "+
				"operator in this gate counts or derives its accesses, so an unknown cell "+
				"means the marker interface was dropped:\n%s",
				role, operator, exec.DbHitsUnknown, plan)
		}
		return r, d
	}

	t.Run("ParallelScanProject", func(t *testing.T) {
		t.Parallel()
		// `n.k + 1` rather than a bare `n.k`: the columnar filter chain claims a plain
		// property projection at every threshold, and the parallel tier would then never
		// be reached (the same reason recorded in
		// docs/benchmarks/min-label-anchor-vs-parallel-scan-2026-08-26.md).
		const q = "MATCH (n:B) WHERE n.v = 0 RETURN n.k + 1"
		wantRows := int64(parallelHonestyNodes / parallelHonestyGroups)

		serial := profile(t, serialThreshold, q)
		_, serialHits := cells(t, serial, "NodeByLabelScan", "serial control")
		if serialHits != parallelHonestyNodes {
			t.Fatalf("control: NodeByLabelScan reported dbhits=%d, want %d. The control is "+
				"the baseline the subject is compared against, so a wrong baseline makes the "+
				"comparison meaningless:\n%s", serialHits, parallelHonestyNodes, serial)
		}

		parallel := profile(t, parallelThreshold, q)
		parRows, parHits := cells(t, parallel, "ParallelScanProject", "parallel subject")
		if parRows != wantRows {
			t.Fatalf("the parallel leaf emitted %d rows, want %d. This arm is discriminating "+
				"only because the predicate admits far fewer rows than it scans:\n%s",
				parRows, wantRows, parallel)
		}
		if parHits != serialHits {
			t.Errorf("ParallelScanProject reported dbhits=%d where the serial plan for the "+
				"IDENTICAL query on an identical graph reported %d. The two arms differ only "+
				"in ParallelScanThreshold, a setting the reader did not choose and cannot see "+
				"in the output, so the figures must agree (rmp #2762, audit §3 refutation 3)."+
				"\nparallel:\n%s\nserial control:\n%s", parHits, serialHits, parallel, serial)
		}
		if parHits == parRows {
			t.Errorf("ParallelScanProject reported dbhits=%d equal to its %d emitted rows. "+
				"The fused sub-plan filtered %d nodes down to %d, so a figure that tracks "+
				"rows is the exact under-report a StorageRecordScan marker would have "+
				"produced:\n%s", parHits, parRows, parallelHonestyNodes, parRows, parallel)
		}
	})

	t.Run("ParallelAggregateScan", func(t *testing.T) {
		t.Parallel()
		const q = "MATCH (n) RETURN n.v AS g, count(*) AS c ORDER BY g"

		serial := profile(t, serialThreshold, q)
		_, serialHits := cells(t, serial, "AllNodesScan", "serial control")
		if serialHits != parallelHonestyNodes {
			t.Fatalf("control: AllNodesScan reported dbhits=%d, want %d:\n%s",
				serialHits, parallelHonestyNodes, serial)
		}

		parallel := profile(t, parallelThreshold, q)
		parRows, parHits := cells(t, parallel, "ParallelAggregateScan", "parallel subject")
		if parRows != parallelHonestyGroups {
			t.Fatalf("the aggregate leaf emitted %d rows, want %d groups:\n%s",
				parRows, parallelHonestyGroups, parallel)
		}
		if parHits != serialHits {
			t.Errorf("ParallelAggregateScan reported dbhits=%d where the serial pipeline's "+
				"AllNodesScan reported %d over the same graph. Both walk every node; only "+
				"the threshold differs (rmp #2762).\nparallel:\n%s\nserial control:\n%s",
				parHits, serialHits, parallel, serial)
		}
		if parHits == parRows {
			t.Errorf("ParallelAggregateScan reported dbhits=%d equal to its %d emitted rows. "+
				"Its rows are GROUPS: a figure tracking them would report the size of the "+
				"aggregate's OUTPUT for a walk of %d nodes:\n%s",
				parHits, parRows, parallelHonestyNodes, parallel)
		}
	})

	t.Run("BareCountAboveThresholdIsTheCountStore", func(t *testing.T) {
		t.Parallel()
		const q = "MATCH (n) RETURN count(*)"

		// Since rmp #3192 the O(1) count pushdown is tried before the parallel count
		// reduce, so this query plans the count-store leaf (PagedNodeCount on the
		// paged engine) on BOTH sides of the
		// threshold and no engine-planned query reaches ParallelCountScan. Its
		// per-morsel db-hits accounting is gated at the operator level by
		// cypher/exec's parallel_storage_accesses_test.go. What this arm holds is
		// the property the threshold must not change: the same bare count reports
		// the same figure — one count-store read (rmp #2789) — whichever side of the
		// threshold the graph is on, and never a walk of every node.
		for _, threshold := range []int{serialThreshold, parallelThreshold} {
			plan := profile(t, threshold, q)
			rows, hits, known, found := profiledCells(plan, "PagedNodeCount")
			if !found {
				t.Fatalf("threshold %d: %q no longer plans a PagedNodeCount:\n%s",
					threshold, q, plan)
			}
			if strings.Contains(plan, "ParallelCountScan") {
				t.Fatalf("threshold %d: %q planned the parallel count reduce, which walks every "+
					"node, ahead of the O(1) count store (rmp #3192):\n%s", threshold, q, plan)
			}
			if !known || hits != 1 || rows != 1 {
				t.Errorf("threshold %d: PagedNodeCount reported rows=%d dbhits=%d (known=%v), "+
					"want one row and one count-store read:\n%s", threshold, rows, hits, known, plan)
			}
		}
	})
}

// TestProfileDbHits_ParallelLeafPlanDetailNoLongerClaimsItIsUncounted is the
// documentation half of gate 3.
//
// The rendered plan carries two statements about a parallel leaf: the db-hits
// number, and the PlanDetail beside the operator name. Until rmp #2762 that detail
// read "parallel tier; db-hits not counted", which was true. It is not any more,
// and a plan line that contradicts its own number is worse than one that says
// nothing — so this asserts the old words are GONE and that what replaced them
// still names the tier.
//
// Asserting the absence alone would pass on a leaf that rendered no detail at all,
// which would lose the one thing the detail is for: telling a reader that an
// operator's whole fused sub-plan — filter, projection, every worker and every
// morsel — collapsed into this single line, with no children below it to subtract.
func TestProfileDbHits_ParallelLeafPlanDetailNoLongerClaimsItIsUncounted(t *testing.T) {
	t.Parallel()

	plan, err := parallelHonestyEngine(t, 10).Profile(context.Background(), "MATCH (n) RETURN n.k", nil)
	if err != nil {
		t.Fatalf("Profile: %v", err)
	}
	if _, _, _, ok := profiledCells(plan, "ParallelScanProject"); !ok {
		t.Fatalf("no ParallelScanProject in the plan, so this gate covers nothing:\n%s", plan)
	}
	if strings.Contains(plan, "db-hits not counted") {
		t.Errorf("the parallel leaf's plan line still says its db-hits are not counted, "+
			"beside a db-hits number it now measures (rmp #2762). A detail that "+
			"contradicts the cell next to it is a worse defect than the missing figure "+
			"it used to describe:\n%s", plan)
	}
	if !strings.Contains(plan, "parallel tier") {
		t.Errorf("the parallel leaf renders no \"parallel tier\" detail at all. The "+
			"detail is what tells a reader the whole fused phase — filter, projection, "+
			"every worker, every morsel — is attributed to this one line with no children "+
			"to subtract; removing it rather than correcting it loses that:\n%s", plan)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Gate 4 — shortestPath and allShortestPaths (rmp #2763)
// ─────────────────────────────────────────────────────────────────────────────
//
// Both operators read relationship records across a BFS and reported none of it:
// they implemented none of the three markers, so the cell rendered "?" from
// rmp #2760 and a bare 0 before that. The counter they DID have,
// totalEdgesTraversed, is incremented only in the exhaustive path-predicate
// search, so wiring it would have printed an authoritative-looking 0 for the
// common path — which is why the audit left the gap rather than half-closing it
// (docs/explain-profile-honesty-audit-2026-09-03.md §6).
//
// The four gates below are written so each FAILS on a plausible wrong figure, not
// merely on a zero:
//
//   - a row-derived figure fails: shortestPath emits exactly one row for a walk
//     of any size, and allShortestPaths' rows move in the OPPOSITE direction from
//     its walk between the two arms of gate 6;
//   - a constant fails: gate 4's two arms differ by exactly the slots added while
//     the rows do not move;
//   - a figure counting ADMITTED ARCS rather than SLOTS READ fails gate 5, where a
//     type filter rejects half the run the search still had to walk;
//   - a figure reset in Init fails gate 7, which drives the operator once per
//     outer row under a CorrelatedApply and requires the total to be linear in the
//     row count.

// shortestBroomGraph builds `components` disjoint copies of the fixture the
// numbers below are derived from. Copy c is:
//
//	(:A {k:c}) ──E──▶ (:M {k:c, i:0}) ──E──▶ (:B {k:c})
//	           ├──E──▶ (:M {k:c, i:1})
//	           ├─ …                             (fan of them in all)
//	           └──E──▶ (:M {k:c, i:fan-1})
//
// plus `decoys` further out-edges from A of a DIFFERENT relationship type, which
// exist only so a typed pattern has something to reject.
//
// When allToB is set every mid continues to B, so the number of shortest paths
// becomes fan instead of 1 while the slots walked stay a function of the shape.
func shortestBroomGraph(t *testing.T, components, fan, decoys int, allToB bool) *cypher.Engine {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	eng := cypher.NewEngine(g)
	t.Cleanup(func() { _ = eng.Close() })
	for c := 0; c < components; c++ {
		runHonestyWrite(t, eng, fmt.Sprintf("CREATE (:A {k:%d})", c))
		runHonestyWrite(t, eng, fmt.Sprintf("CREATE (:B {k:%d})", c))
		for i := 0; i < fan; i++ {
			runHonestyWrite(t, eng, fmt.Sprintf(
				"MATCH (a:A {k:%d}) CREATE (a)-[:E]->(:M {k:%d, i:%d})", c, c, i))
		}
		for i := 0; i < decoys; i++ {
			runHonestyWrite(t, eng, fmt.Sprintf(
				"MATCH (a:A {k:%d}) CREATE (a)-[:O]->(:D {k:%d, i:%d})", c, c, i))
		}
		if allToB {
			runHonestyWrite(t, eng, fmt.Sprintf(
				"MATCH (m:M {k:%d}) MATCH (b:B {k:%d}) CREATE (m)-[:E]->(b)", c, c))
		} else {
			runHonestyWrite(t, eng, fmt.Sprintf(
				"MATCH (m:M {k:%d, i:0}) MATCH (b:B {k:%d}) CREATE (m)-[:E]->(b)", c, c))
		}
	}
	return eng
}

// profiledShortest profiles q on eng and returns the named operator's rows and
// db-hits, failing when the operator is absent or its cell is not a figure.
func profiledShortest(t *testing.T, eng *cypher.Engine, operator, q string) (rows, dbhits int64) {
	t.Helper()
	plan, err := eng.Profile(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("Profile %q: %v", q, err)
	}
	rows, dbhits, known, found := profiledCells(plan, operator)
	if !found {
		t.Fatalf("no %s in the plan for %q, so this gate covers nothing:\n%s", operator, q, plan)
	}
	if !known {
		t.Fatalf("%s still reports db-hits %q for %q. Since rmp #2763 it counts the "+
			"adjacency slots its searches read; a %q here means the marker is gone "+
			"again and the figure nobody counted is back:\n%s",
			operator, exec.DbHitsUnknown, q, exec.DbHitsUnknown, plan)
	}
	return rows, dbhits
}

// TestProfileDbHits_ShortestPathCountsItsBFSFrontier is gate 4.
//
// The two-sided search on this fixture expands the forward frontier once — node
// A's whole out-run, `fan` slots — and then the backward frontier once — B's
// incoming run, 1 slot — and meets at a mid, whose out-run, 1 slot, it reads for the
// second half of the path (rmp #4019). So the figure is fan + 2, for exactly ONE
// emitted row whatever fan is.
//
// The control arm is the second fan. Between the arms the graph gains a known
// number of relationship slots and the emitted row count does not move at all, so
// the figure must move by exactly that number. That refutes a row-derived figure
// (1 in both arms), a constant, and an estimate scaled from anything the plan
// already reports.
func TestProfileDbHits_ShortestPathCountsItsBFSFrontier(t *testing.T) {
	t.Parallel()

	const q = `MATCH (a:A), (b:B) MATCH p = shortestPath((a)-[*]->(b)) RETURN count(p) AS c`

	small, large := 100, 200
	rowsS, hitsS := profiledShortest(t, shortestBroomGraph(t, 1, small, 0, false), "PagedShortestPath", q)
	rowsL, hitsL := profiledShortest(t, shortestBroomGraph(t, 1, large, 0, false), "PagedShortestPath", q)

	if rowsS != 1 || rowsL != 1 {
		t.Fatalf("the operator emitted %d and %d rows; the gate needs exactly one in "+
			"both arms for the row-derived figure to be refutable", rowsS, rowsL)
	}
	if want := int64(small + 2); hitsS != want {
		t.Errorf("fan=%d: dbhits=%d, want %d — node A's out-run of %d slots plus B's "+
			"in-run of 1 and the mid's out-run of 1, which is every slot the two-sided BFS enumerated",
			small, hitsS, want, small)
	}
	if want := int64(large + 2); hitsL != want {
		t.Errorf("fan=%d: dbhits=%d, want %d", large, hitsL, want)
	}
	if got, want := hitsL-hitsS, int64(large-small); got != want {
		t.Errorf("the figure moved by %d between the two arms; %d relationship slots "+
			"were added and the emitted row count stayed at 1 in both. A figure that "+
			"tracks rows, or a constant, cannot produce this delta", got, want)
	}
}

// TestProfileDbHits_ShortestPathTypedSearchChargesOnlyItsTypeGroup is gate 5, and
// it is the one that pins the DEFINITION rather than a total.
//
// Both arms run over the identical graph, in which A has `fan` :E out-edges and
// `decoys` :O out-edges. The definition is one db-hit per relationship entry the
// search READ. The untyped search reads every type group of A: fan + decoys + 1.
// The paged adjacency is grouped by relationship type, so the typed search reads
// the :E group alone and never the :O slots: fan + 1.
//
// It was TestProfileDbHits_ShortestPathChargesSlotsTheTypeFilterRejected, written
// for the deleted CSR, which held one run per node and had to read an :O slot to
// learn its type; that read was charged, and so the typed arm reported
// fan + decoys + 1. The definition is unchanged; the storage no longer performs
// those reads (rmp #3564). Neo4j 5.26 charges the same way: tracer.onRelationship()
// fires per record its traversal cursor reads, and a typed traversal of a node
// with relationship groups reads only the requested group.
func TestProfileDbHits_ShortestPathTypedSearchChargesOnlyItsTypeGroup(t *testing.T) {
	t.Parallel()

	const fan, decoys = 100, 100
	eng := shortestBroomGraph(t, 1, fan, decoys, false)

	untypedRows, untypedHits := profiledShortest(t, eng, "PagedShortestPath",
		`MATCH (a:A), (b:B) MATCH p = shortestPath((a)-[*]->(b)) RETURN count(p) AS c`)
	typedRows, typedHits := profiledShortest(t, eng, "PagedShortestPath",
		`MATCH (a:A), (b:B) MATCH p = shortestPath((a)-[:E*]->(b)) RETURN count(p) AS c`)

	if untypedRows != 1 || typedRows != 1 {
		t.Fatalf("rows were %d and %d, want 1 in both arms", untypedRows, typedRows)
	}
	if want := int64(fan + decoys + 2); untypedHits != want {
		t.Errorf("untyped=%d, want %d: A's whole run of %d :E plus %d :O slots, and the "+
			"one slot into B, and the mid's one slot read again for the path", untypedHits, want, fan, decoys)
	}
	if want := int64(fan + 2); typedHits != want {
		t.Errorf("typed=%d, want %d: the paged adjacency is grouped by relationship "+
			"type, so the :E search reads A's %d-slot :E group, B's one slot and the mid's, and "+
			"never opens the %d-slot :O group. Charging the :O slots would report "+
			"reads that did not happen (rmp #3564).", typedHits, want, fan, decoys)
	}
}

// TestProfileDbHits_AllShortestPathsCountsItsBFS is gate 6.
//
// allShortestPaths does NOT use the two-sided search — reconstructing the
// multi-predecessor DAG across a meeting point is materially harder, so the
// operator stays level-synchronous — and this gate is written from that BFS:
//
//	level 1: A's out-run                         = fan slots
//	level 2: each mid's out-run                  = 1 slot per mid that has one
//	level 3: dst was found at level 2 → stop
//
// The two arms move rows and db-hits in OPPOSITE directions, which is what makes
// them a control rather than two spot checks. With one mid reaching B the
// operator emits 1 row for fan+1 slots; with every mid reaching B it emits fan
// rows for 2·fan slots. A figure derived from rows reports 1 and fan; no scaling
// of the row count fits both.
func TestProfileDbHits_AllShortestPathsCountsItsBFS(t *testing.T) {
	t.Parallel()

	const fan = 100
	const q = `MATCH (a:A), (b:B) MATCH p = allShortestPaths((a)-[*]->(b)) RETURN count(p) AS c`

	oneRows, oneHits := profiledShortest(t,
		shortestBroomGraph(t, 1, fan, 0, false), "PagedAllShortestPaths", q)
	allRows, allHits := profiledShortest(t,
		shortestBroomGraph(t, 1, fan, 0, true), "PagedAllShortestPaths", q)

	if oneRows != 1 {
		t.Errorf("one-mid arm emitted %d rows, want 1", oneRows)
	}
	if allRows != int64(fan) {
		t.Errorf("all-mids arm emitted %d rows, want %d", allRows, fan)
	}
	if want := int64(fan + 1); oneHits != want {
		t.Errorf("one-mid arm: dbhits=%d, want %d (A's %d-slot run plus the one mid's "+
			"single out-slot)", oneHits, want, fan)
	}
	if want := int64(2 * fan); allHits != want {
		t.Errorf("all-mids arm: dbhits=%d, want %d (A's %d-slot run plus one out-slot "+
			"per mid)", allHits, want, fan)
	}
	if oneHits <= oneRows && allHits <= allRows {
		t.Errorf("db-hits (%d, %d) never exceeded rows (%d, %d) in either arm, so this "+
			"gate would pass on a figure derived from rows", oneHits, allHits, oneRows, allRows)
	}
	if oneRows > allRows && oneHits > allHits {
		t.Errorf("rows and db-hits moved the same way between the arms (%d→%d rows, "+
			"%d→%d db-hits); the arms are supposed to move them in opposite directions",
			oneRows, allRows, oneHits, allHits)
	}
}

// TestProfileDbHits_ShortestPathReportsItsWholeLifetimeUnderApply is gate 7, and
// it is the acceptance criterion "an operator driven once per outer row reports
// its whole lifetime, not the last invocation".
//
// Both operators are planned under a CorrelatedApply here, which re-Inits its
// inner plan for EVERY outer row. `k` disjoint copies of the fixture, paired by
// their k property, give exactly k outer rows and k identical searches, so the
// figure must be exactly k times the one-component figure. A counter reset in
// Init pins the total at the one-component figure whatever k is — which is the
// specific wrong answer this gate exists to catch, and it is invisible at k=1.
func TestProfileDbHits_ShortestPathReportsItsWholeLifetimeUnderApply(t *testing.T) {
	t.Parallel()

	const fan = 10
	for _, op := range []struct {
		name, fn string
		want     int64
	}{
		// A's fan slots, then B's one incoming slot, which meets the fan, then the slot
		// of the mid read again for the path (rmp #4019).
		{"PagedShortestPath", "shortestPath", fan + 2},
		{"PagedAllShortestPaths", "allShortestPaths", fan + 1},
	} {
		t.Run(op.name, func(t *testing.T) {
			t.Parallel()
			q := fmt.Sprintf(
				`MATCH (a:A), (b:B) WHERE a.k = b.k MATCH p = %s((a)-[*]->(b)) RETURN count(p) AS c`,
				op.fn)

			var base int64
			for _, k := range []int{1, 2, 3} {
				rows, hits := profiledShortest(t, shortestBroomGraph(t, k, fan, 0, false), op.name, q)
				if rows != int64(k) {
					t.Fatalf("k=%d: the operator was driven for %d rows, want %d; the gate "+
						"needs one search per component", k, rows, k)
				}
				if k == 1 {
					base = hits
					if base != op.want {
						t.Fatalf("k=1: dbhits=%d, want %d", base, op.want)
					}
					continue
				}
				if want := base * int64(k); hits != want {
					t.Errorf("k=%d: dbhits=%d, want %d — %d identical searches at %d slots "+
						"each. A counter reset in Init reports %d for every k, which is "+
						"indistinguishable from the correct answer at k=1.",
						k, hits, want, k, base, base)
				}
			}
		})
	}
}
