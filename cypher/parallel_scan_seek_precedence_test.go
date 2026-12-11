package cypher

// parallel_scan_seek_precedence_test.go — the morsel-parallel scan must not
// pre-empt an index access path (rmp #3327).
//
// [tryBuildParallelScanProject] claimed `Projection → Selection(n.k = $v) →
// NodeByLabelScan` above the parallel threshold before the Selection build could
// turn the equality into a NodeByIndexSeek. On Portal BASE that walked 250 516
// contracts for a unique-key lookup: 16.9 ms against 42 µs for the seek
// (docs/benchmarks/portalbase-results.md § 5 P2).
//
// The gate asserts PLANS, never wall-clock, and every arm runs the query and
// compares its rows with a plan that uses neither the parallel tier nor any
// index. The unindexed arm is the non-vacuity control: it proves the fixture is
// above the parallel threshold, so "the plan is not parallel" in the indexed
// arms is true for the reason under test.

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// sspNodes is the :Item population and sspThreshold the parallel threshold the
// gate sets: the label is above it, so the parallel tier is eligible.
const (
	sspNodes     = 400
	sspThreshold = 100
)

// sspSchema indexes each property a different way: code through a uniqueness
// constraint, tag through an explicit hash index, rank (an integer) through a
// btree range index. free carries no index.
var sspSchema = []string{
	"CREATE CONSTRAINT ssp_code FOR (n:Item) REQUIRE n.code IS UNIQUE",
	"CREATE INDEX ssp_tag FOR (n:Item) ON (n.tag) OPTIONS {indexType: 'hash'}",
	"CREATE INDEX ssp_rank FOR (n:Item) ON (n.rank) OPTIONS {indexType: 'btree'}",
}

func seedSSPGraph(t *testing.T) *lpg.Graph[string, float64] {
	t.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	for i := range sspNodes {
		k := "i" + strconv.Itoa(i)
		if err := g.AddNode(k); err != nil {
			t.Fatalf("AddNode: %v", err)
		}
		if err := g.SetNodeLabel(k, "Item"); err != nil {
			t.Fatalf("SetNodeLabel: %v", err)
		}
		for prop, v := range map[string]lpg.PropertyValue{
			"code": lpg.StringValue("c" + strconv.Itoa(i)),
			"tag":  lpg.StringValue("t" + strconv.Itoa(i)),
			"rank": lpg.Int64Value(int64(i)),
			"free": lpg.StringValue("f" + strconv.Itoa(i)),
			"v":    lpg.Int64Value(int64(10 * i)),
		} {
			if err := g.SetNodeProperty(k, prop, v); err != nil {
				t.Fatalf("SetNodeProperty: %v", err)
			}
		}
	}
	g.SetIndexManager(index.NewManager())
	return g
}

// sspEngine returns an engine over g with the gate's threshold and opts.
func sspEngine(g *lpg.Graph[string, float64], opts *EngineOptions) *Engine {
	opts.MaxResultRows = MaxResultRowsUnlimited
	opts.ParallelScanThreshold = sspThreshold
	return NewEngineWithOptions(g, *opts)
}

// sspRows runs query and returns its rows rendered and sorted, so two plans are
// compared as multisets.
func sspRows(t *testing.T, e *Engine, query string, params map[string]expr.Value) []string {
	t.Helper()
	res, err := e.Run(context.Background(), query, params)
	if err != nil {
		t.Fatalf("Run %q: %v", query, err)
	}
	var rows []string
	for res.Next() {
		rows = append(rows, fmt.Sprint(res.Record()))
	}
	if err := res.Err(); err != nil {
		t.Fatalf("Err %q: %v", query, err)
	}
	if err := res.Close(); err != nil {
		t.Fatalf("Close %q: %v", query, err)
	}
	slices.Sort(rows)
	return rows
}

func TestParallelScanYieldsToIndexSeek(t *testing.T) {
	g := seedSSPGraph(t)
	e := sspEngine(g, &EngineOptions{})
	for _, q := range sspSchema {
		if _, err := e.RunInTx(context.Background(), q, nil); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// The reference plan: no parallel tier and no index access path, so every
	// arm's rows are checked against a label scan and a filter.
	ref := sspEngine(g, &EngineOptions{
		DisableParallelScan:          true,
		DisableIndexSeek:             true,
		DisableRangeIndexSeek:        true,
		DisablePrefixIndexSeek:       true,
		DisableRelationshipIndexSeek: true,
	})

	cases := []struct {
		name   string
		query  string
		params map[string]expr.Value
		// access is the operator the plan must contain; parallel says whether the
		// parallel tier must (control) or must not claim the shape.
		access   string
		parallel bool
		rows     int
	}{
		// The Portal BASE Q001 form: a property map on a unique key, plain property
		// projection. The columnar recogniser declines it for the seek first.
		{"unique/map/plain", "MATCH (n:Item {code: $p}) RETURN n.code AS c, n.v AS v",
			map[string]expr.Value{"p": expr.StringValue("c42")}, "NodeByIndexSeek", false, 1},
		// A computed projection the columnar recogniser never reaches, so the
		// parallel tier's own probe decides.
		{"unique/where/computed", "MATCH (n:Item) WHERE n.code = $p RETURN n.v + 1 AS v",
			map[string]expr.Value{"p": expr.StringValue("c42")}, "NodeByIndexSeek", false, 1},
		{"hash/where/plain", "MATCH (n:Item) WHERE n.tag = $p RETURN n.code AS c",
			map[string]expr.Value{"p": expr.StringValue("t7")}, "NodeByIndexSeek", false, 1},
		{"hash/literal/computed", "MATCH (n:Item {tag: 't7'}) RETURN n.v + 1 AS v",
			nil, "NodeByIndexSeek", false, 1},
		{"range-equality/plain", "MATCH (n:Item {rank: $p}) RETURN n.code AS c",
			map[string]expr.Value{"p": expr.IntegerValue(99)}, "NodeByIndexRangeScan", false, 1},
		{"range-equality/computed", "MATCH (n:Item) WHERE n.rank = $p RETURN n.v + 1 AS v",
			map[string]expr.Value{"p": expr.IntegerValue(99)}, "NodeByIndexRangeScan", false, 1},
		// Controls: an unindexed predicate keeps the parallel tier.
		{"unindexed/computed", "MATCH (n:Item) WHERE n.free = $p RETURN n.v + 1 AS v",
			map[string]expr.Value{"p": expr.StringValue("f42")}, "ParallelScanProject", true, 1},
		{"unindexed/plain", "MATCH (n:Item {free: 'f42'}) RETURN n.code AS c, n.v + 0 AS v",
			nil, "ParallelScanProject", true, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := e.Explain(tc.query, tc.params)
			if err != nil {
				t.Fatalf("Explain: %v", err)
			}
			if got := strings.Contains(plan, "ParallelScanProject"); got != tc.parallel {
				t.Errorf("ParallelScanProject in plan = %v, want %v; plan:\n%s", got, tc.parallel, plan)
			}
			if !strings.Contains(plan, tc.access) {
				t.Errorf("plan lacks %s:\n%s", tc.access, plan)
			}
			got := sspRows(t, e, tc.query, tc.params)
			want := sspRows(t, ref, tc.query, tc.params)
			if len(got) != tc.rows || !slices.Equal(got, want) {
				t.Errorf("rows = %v, want %v (%d rows)", got, want, tc.rows)
			}
		})
	}
}

// TestParallelScanReusesPendingSeekVerdict pins that the parallel tier answers
// from a verdict the columnar recogniser already recorded for the same Selection
// instead of probing again: the recorded seek is the one later adopted, so the
// seek is still built once per execution (rmp #3096, #3327).
func TestParallelScanReusesPendingSeekVerdict(t *testing.T) {
	e := seekProbeRig(t, 200)
	ctx := context.Background()
	entry, _, err := e.parseAndAnalyse("MATCH (n:Account {name: $p}) RETURN n.balance AS b")
	if err != nil {
		t.Fatal(err)
	}
	proj := firstProjection(entry.plan)
	if proj == nil {
		t.Fatal("no Projection in the plan")
	}
	sel, ok := proj.Child.(*ir.Selection)
	if !ok {
		t.Fatalf("Projection child is %T, want *ir.Selection", proj.Child)
	}
	params := map[string]expr.Value{"p": expr.StringValue("a42")}
	snap := e.g.BeginRead()
	defer e.g.EndRead(snap)
	rv := e.g.ReadAt(snap)
	var sc readBuildScaffold
	walker, labelSrc, bopts := (&sc).init(ctx, e, rv, newNowAwareRegistry(e.reg, time.Now()))
	bopts.indexSeekEnabled = e.indexSeekEnabled
	bopts.idxSnap = indexSeekSnapshotOf(rv, e.trustIndexSnapshotForTest)
	bopts.parallelScanEnabled = true
	bopts.parallelScanThreshold = 10

	if !indexSeekWouldFire(sel, walker, labelSrc, params, map[string]int{}, e.g.IndexManager(), bopts) {
		t.Fatal("probe did not fire")
	}
	recorded := bopts.seekProbe.op
	op, claimed, err := tryBuildParallelScanProject(proj, walker, labelSrc, e.reg, params,
		map[string]int{}, e.g.IndexManager(), e.procReg, bopts)
	if err != nil {
		t.Fatal(err)
	}
	if claimed {
		_ = op.Close()
		t.Fatal("the parallel tier claimed a Selection an index seek answers")
	}
	if bopts.seekProbe.op != recorded {
		t.Fatal("the parallel tier probed again instead of reusing the pending verdict")
	}
	bopts.seekProbe.release()
}

// firstProjection returns the first Projection reachable from plan.
func firstProjection(plan ir.LogicalPlan) *ir.Projection {
	if p, ok := plan.(*ir.Projection); ok {
		return p
	}
	for _, c := range plan.Children() {
		if p := firstProjection(c); p != nil {
			return p
		}
	}
	return nil
}
