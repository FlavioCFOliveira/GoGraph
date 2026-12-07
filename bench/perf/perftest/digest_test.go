package perftest

import (
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/cli"
)

// verifiedOutsideDo are the task types whose result digest reads the whole
// output (rendered rows, a per-node vector, a bitmap, an encoded buffer):
// rmp #3277 F5 moved that work from the measured Do to the unmeasured Verify,
// so their Do returns digest 0 and Verify supplies the recorded digest.
var verifiedOutsideDo = []string{
	// paths
	"BFS", "BFSDirectionOpt", "DFS", "Dijkstra", "BellmanFord", "YenK", "APSP",
	// structure
	"WCC", "WCCParallel", "TarjanSCC", "KCore", "CountTriangles", "CountTrianglesParallel",
	"TopologicalSort", "Hierholzer", "HierholzerUndirected", "BCC", "Hungarian",
	// analytics
	"PageRank", "PersonalisedPushPageRank", "Betweenness", "BetweennessParallel", "WeightedBetweenness",
	"Closeness", "Harmonic", "Eigenvector", "Katz", "Leiden", "LabelPropagation",
	// tier2
	"ExternBFS", "ExternPageRank",
	// quality
	"Modularity", "PageRankError", "GraphalyticsCheck",
	// indexes
	"SeekEq", "SeekRange", "BSISum", "LabelScan", "CountLookup", "RelPropSeek", "StatsEstimate",
	// interchange
	"CSVWrite", "JSONLWrite", "GraphMLWrite", "DOTWrite",
	// execution
	"CypherQuery", "CypherQueryCold", "CypherExplain", "CypherProfile", "CypherFunction", "CypherProcedure", "FluentQuery",
	// graphcore
	"AdjAddEdges",
}

// TestDigestsAreComputedOutsideDo (rmp #3277 F5): over the shipped scripts at
// scale tiny with one worker, every execution of every task type in
// verifiedOutsideDo returns digest 0 from its measured Do, and its Verify
// supplies a digest; CSRFileScan's Do returns its one-add-per-element
// consumer sum and Verify the full digest. Before, each computed its digest
// inside Do, so its Do digest was the recorded one.
func TestDigestsAreComputedOutsideDo(t *testing.T) {
	t.Parallel()
	base, err := cli.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	reg, spied, err := Spy(base)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		"paths/traversal", "paths/allpairs", "structure/structure", "analytics/analytics", "tier2/tier2",
		"quality/quality", "quality/graphalytics-examples", "indexes/indexes", "interchange/interchange",
		"execution/ldbc-read", "execution/builtins", "graphcore/core",
	} {
		RunRegistry(t, reg, "../scripts/"+s+".bench", "scale=tiny", "workers=1")
	}
	for _, name := range verifiedOutsideDo {
		d := spied.Of(name)
		if d == nil {
			t.Errorf("%s: no execution in the scripts run", name)
			continue
		}
		if i := slices.IndexFunc(d.Do, func(x uint64) bool { return x != 0 }); i >= 0 {
			t.Errorf("%s: execution %d of %d returned digest %#x from Do; the digest belongs in Verify", name, i, len(d.Do), d.Do[i])
		}
		if !slices.ContainsFunc(d.Verify, func(x uint64) bool { return x != 0 }) {
			t.Errorf("%s: Verify supplied no digest in %d executions", name, len(d.Verify))
		}
	}
	d := spied.Of("CSRFileScan")
	if d == nil || len(d.Do) == 0 {
		t.Fatal("CSRFileScan: no execution")
	}
	for i := range d.Do {
		if d.Do[i] == d.Verify[i] {
			t.Errorf("CSRFileScan: execution %d recorded Do's own digest %#x", i, d.Do[i])
		}
	}
}
