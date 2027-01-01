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
	// (BSISum, RelPropSeek and StatsEstimate retired with the in-memory
	// index kinds, sprint 382 D571)
	"SeekEq", "SeekRange", "LabelScan", "CountLookup",
	// interchange
	"CSVWrite", "JSONLWrite", "GraphMLWrite", "DOTWrite",
	// execution
	"CypherQuery", "CypherQueryCold", "CypherExplain", "CypherProfile", "CypherFunction", "CypherProcedure", "FluentQuery",
	// graphcore
	"AdjAddEdges",
	// rmp #3285: digests that read O(1) of the output, moved out of Do too
	"BiBFS", "BidirectionalDijkstra", "AStar", "PrimMST",
	"MaxFlow", "EdmondsKarp", "PushRelabelMaxFlow", "MinCostMaxFlow",
	"BulkLoad", "CSRFileOpen", "IndexBuild", "IndexedWrite",
	"AdjNeighbours", "UnionFind", "GenerationOpen", "GenerationAcquire",
	// rmp #3285: fixture rows; the logical fingerprint of the opened or
	// built content (the digest) and its annotation are Verify's work
	"SelfFixture", "StoreDB", "CypherEngine", "InterchangeOpen", "RecoveryLog",
}

// countedOutsideDo are the task types whose work count is derived from their
// output by a scan (rmp #3285): their Do returns count 0 and VerifyCount
// (perf.CountingVerifier) supplies the recorded count.
var countedOutsideDo = []string{"Dijkstra", "BellmanFord", "PrimMST"}

// TestDigestsAreComputedOutsideDo (rmp #3277 F5, #3285): over the shipped
// scripts at scale tiny with one worker, every execution of every task type in
// verifiedOutsideDo returns digest 0 from its measured Do, and its Verify
// supplies a digest; every execution of every task type in countedOutsideDo
// returns count 0 from Do and records a positive count from VerifyCount; CSRFileScan's Do returns its one-add-per-element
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
		"selftest", "durability/recovery",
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
	for _, name := range countedOutsideDo {
		d := spied.Of(name)
		if d == nil {
			t.Errorf("%s: no execution in the scripts run", name)
			continue
		}
		if i := slices.IndexFunc(d.DoCount, func(c int64) bool { return c != 0 }); i >= 0 {
			t.Errorf("%s: execution %d of %d returned count %d from Do; the count belongs in VerifyCount", name, i, len(d.DoCount), d.DoCount[i])
		}
		if i := slices.IndexFunc(d.Count, func(c int64) bool { return c < 1 }); i >= 0 {
			t.Errorf("%s: execution %d of %d recorded count %d; VerifyCount must count at least the source", name, i, len(d.Count), d.Count[i])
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
