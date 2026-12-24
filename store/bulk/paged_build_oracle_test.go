package bulk_test

// Oracle tests of the paged bulk builder (sprint 382 task 3501): a store
// built by bulk.Build equals the same graph committed through the paged
// engine's transactional stack.
//
// Layer: short.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// stringKeys are the codec names of a weightless store with string keys.
var stringKeys = pagefile.CodecNames{Key: "gograph/string-u32"}

// namesFor returns the codec names of a store with string keys and the weights w: the
// tests have float64 weights of a fixed width and int64 weights as varints.
func namesFor(w pagefile.WeightEncoding) pagefile.CodecNames {
	n := stringKeys
	switch w.Kind {
	case pagefile.WeightFixed:
		n.Weight = "gograph/float64-le"
	case pagefile.WeightCodec:
		n.Weight = "gograph/varint"
	}
	return n
}

// smallBuild returns build options whose memory forces every external sort
// to spill several runs and merge in more than one pass (fan-in 2).
func smallBuild(w pagefile.WeightEncoding) bulk.BuildOptions {
	return bulk.BuildOptions{
		Codecs:         namesFor(w),
		Weight:         w,
		MemoryBytes:    bulk.MinBuildPageCacheBytes + 2<<20,
		PageCacheBytes: bulk.MinBuildPageCacheBytes,
	}
}

// TestBuildEqualsTransactional is the oracle: for every weight encoding, the
// bulk-built store renders exactly as the transactionally built one —
// tokens, schema, records, adjacency order, dense placement, token-index
// scans, property-index trees, user keys, counters, id high-waters — and the
// bulk store's counters are frozen (lastChangeTS 0).
func TestBuildEqualsTransactional(t *testing.T) {
	t.Run("fixed-copy", func(t *testing.T) {
		t.Parallel()
		runOracle(t, weightKit[float64]{codec: txn.NewFloat64WeightCodec(), of: func(i int64) float64 { return float64(i) / 8 }}, 500)
	})
	t.Run("codec", func(t *testing.T) {
		t.Parallel()
		runOracle(t, weightKit[int64]{codec: txn.NewInt64WeightCodec(), of: func(i int64) int64 { return i }}, 500)
	})
	t.Run("weightless", func(t *testing.T) {
		t.Parallel()
		runOracle(t, weightKit[float64]{}, 500)
	})
	// Enough relationships for the adjacency sort (512 KiB buffer: 40 bytes
	// per buffered entry) to spill runs and merge them: unsorted input
	// through the external sort.
	t.Run("spilling-sorts", func(t *testing.T) {
		t.Parallel()
		runOracle(t, weightKit[float64]{codec: txn.NewFloat64WeightCodec(), of: func(i int64) float64 { return float64(i) }}, 9000)
	})
}

func runOracle[W any](t *testing.T, k weightKit[W], random int) {
	enc := weightEncoding(t, k)
	threshold := record.Threshold(record.EntryBytesFor(enc))
	g := exampleGraph(threshold, random)

	txDir, bulkDir := ramDir(t), ramDir(t)+"/store"
	buildTransactional(t, txDir, g, k)
	stats, err := bulk.Build(t.Context(), bulkDir, bulkInput(g, k, false), smallBuild(enc))
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if stats.Nodes != uint64(len(g.nodes)) || stats.Rels != uint64(len(g.rels)) {
		t.Fatalf("stats nodes %d rels %d, want %d %d", stats.Nodes, stats.Rels, len(g.nodes), len(g.rels))
	}
	if stats.NodeHighWater != uint64(len(g.nodes))+1 || stats.RelHighWater != uint64(len(g.rels))+1 {
		t.Fatalf("stats high-waters %d %d, want %d %d", stats.NodeHighWater, stats.RelHighWater, len(g.nodes)+1, len(g.rels)+1)
	}
	if left := dirEntries(t, bulkDir); slices.ContainsFunc(left, func(s string) bool { return s == ".bulk-build" }) {
		t.Fatalf("staging directory left after a successful build: %v", left)
	}

	to := mustOpen(t, txDir, k)
	want := renderStore(t, to)
	bo := mustOpen(t, bulkDir, k)
	got := renderStore(t, bo)
	// Both builds pack chain remainders (format 1.1): the oracle compares
	// stores that hold head runs, and the bulk store respects the cap.
	for name, o := range map[string]*store.Opened[string, W]{"transactional": to, "bulk": bo} {
		heads, maxPerOwner := headRuns(t, o.Paged().Components())
		if heads == 0 || maxPerOwner > record.MaxPackedChains {
			t.Errorf("%s store: %d head runs, at most %d per record (cap %d)", name, heads, maxPerOwner, record.MaxPackedChains)
		}
	}

	for _, kind := range []record.TokenKind{record.TokenLabel, record.TokenRelType, record.TokenPropKey} {
		diffLines(t, fmt.Sprintf("tokens %v", kind), want.tokens[kind], got.tokens[kind])
	}
	diffLines(t, "schema", want.schema, got.schema)
	diffLines(t, "nodes", want.nodes, got.nodes)
	diffLines(t, "relationships", want.rels, got.rels)
	diffLines(t, "adjacency", want.adjacency, got.adjacency)
	// The page-fit guard (§8.6) moves the largest inline group dense when
	// the body would overflow. The transactional path applies it at the
	// insert that overflows, so its choice depends on the insertion order;
	// the build applies it to the final groups. Both are layouts §8.6
	// allows and both read the same adjacency (compared above), so node
	// pageFitNode's placement and its DEGREE counters are checked against the
	// rule rather than against the transactional store.
	diffLines(t, "dense placement", withoutNode(want.dense, pageFitNode), withoutNode(got.dense, pageFitNode))
	diffLines(t, "label scans", want.labelScan, got.labelScan)
	diffLines(t, "type scans", want.typeScan, got.typeScan)
	diffLines(t, "property index trees", want.propTrees, got.propTrees)
	if want.order != got.order || want.size != got.size {
		t.Errorf("order/size: transactional %d/%d, bulk %d/%d", want.order, want.size, got.order, got.size)
	}
	if got.order != uint64(len(g.nodes)) || got.size != uint64(len(g.rels)) {
		t.Errorf("bulk order/size %d/%d, want %d/%d", got.order, got.size, len(g.nodes), len(g.rels))
	}
	// The id high-waters are last id + 1 (the transactional store's are
	// extent-aligned allocator marks, not comparable), and no built id is
	// free.
	if got.nodeHW != uint64(len(g.nodes))+1 || got.relHW != uint64(len(g.rels))+1 {
		t.Errorf("bulk id high-waters %d/%d, want %d/%d", got.nodeHW, got.relHW, len(g.nodes)+1, len(g.rels)+1)
	}
	assertFree(t, bo, pagefile.IDNode, 1, got.nodeHW, nil)
	assertFree(t, bo, pagefile.IDRel, 1, got.relHW, nil)
	// Ids from 1, dense, in stream order.
	for i, id := range got.nodeIDs {
		if id != uint64(i)+1 {
			t.Fatalf("bulk node ids %v… do not run 1, 2, 3, …", got.nodeIDs[:min(i+1, 8)])
		}
	}
	for i, id := range got.relIDs {
		if id != uint64(i)+1 {
			t.Fatalf("bulk relationship ids do not run 1, 2, 3, … at %d: %d", i, id)
		}
	}
	if len(got.nodes) != len(g.nodes) || len(got.rels) != len(g.rels) || len(got.propTrees) != 7 {
		t.Fatalf("bulk rendering holds %d nodes, %d relationships, %d property trees; want %d, %d, 7",
			len(got.nodes), len(got.rels), len(got.propTrees), len(g.nodes), len(g.rels))
	}
	for _, l := range got.propTrees {
		if strings.HasSuffix(l, " []") {
			t.Fatalf("property tree is empty: %s", l)
		}
	}
	// Threshold placement (D12a, §8.6), by node id (index + 1): node 4 holds
	// exactly T(t) KNOWS entries inline, node 6 holds T(t)+1 dense, node 2 is
	// a dense hub, and node 8's two inline-sized groups overflow the record,
	// so the page-fit guard moves one of them dense.
	dense := map[uint64]string{}
	for _, l := range got.dense {
		var id uint64
		if _, err := fmt.Sscanf(l, "%d ", &id); err != nil {
			t.Fatalf("dense line %q: %v", l, err)
		}
		dense[id] = l
	}
	for id, want := range map[uint64]string{
		2: "2 all=false types=[KNOWS] flag=true",
		6: "6 all=false types=[KNOWS] flag=true",
	} {
		if random > 1000 {
			continue // the random relationships may reach the threshold nodes
		}
		if dense[id] != want {
			t.Errorf("node %d dense placement %q, want %q (dense nodes: %v)", id, dense[id], want, got.dense)
		}
	}
	// Four equal groups: the largest is the first in type order, LIKES.
	if want := "8 all=false types=[LIKES] flag=true"; dense[pageFitNode] != want {
		t.Errorf("node %d dense placement %q, want %q (page-fit guard, largest group first)", pageFitNode, dense[pageFitNode], want)
	}
	if l, ok := dense[4]; ok && random <= 1000 {
		t.Errorf("node 3 holds exactly T(t)=%d entries but is dense: %q", threshold, l)
	}

	// Counters: every key either store holds, read through the kernel.
	keys := map[count.Key]struct{}{}
	for key := range want.countsTree {
		keys[key] = struct{}{}
	}
	for key := range got.countsTree {
		keys[key] = struct{}{}
	}
	all := sortedKeys(keys)
	wc := countsAt(t, to, all)
	gc := countsAt(t, bo, all)
	pageFit := map[count.Key]bool{}
	for rt := range uint32(len(got.tokens[record.TokenRelType])) {
		for _, d := range []count.KeyDir{count.DirOut, count.DirLoop, count.DirIn} {
			pageFit[count.DegreeKey(pageFitNode, rt+record.FirstTokenID, d)] = true
		}
	}
	for _, key := range all {
		if pageFit[key] {
			continue
		}
		if wc[key] != gc[key] {
			t.Errorf("counter %v: transactional %d, bulk %d", key, wc[key], gc[key])
		}
	}
	for key, v := range got.countsTree {
		if v[1] != 0 {
			t.Errorf("bulk counter %v has lastChangeTS %d, want 0 (FrozenTS)", key, v[1])
		}
		if v[0] == 0 {
			t.Errorf("bulk counter %v is stored with count 0", key)
		}
	}

	// Statistics generation 1, empty without a statistics builder.
	gen, err := bo.Paged().Components().Stats.Generation(t.Context())
	if err != nil || gen != 1 {
		t.Errorf("statistics generation %d (%v), want 1", gen, err)
	}
	if err := bo.Paged().Components().Stats.Read(t.Context(), 1<<20, func(b record.StatsBundle) error {
		return fmt.Errorf("bundle (%d, %d) without a statistics builder", b.Label, b.Prop)
	}); err != nil {
		t.Error(err)
	}

	// The bulk store accepts writes after the build.
	if err := writeAfterBuild(t.Context(), bo); err != nil {
		t.Fatalf("write after build: %v", err)
	}
}

// writeAfterBuild creates one node and one relationship in o, after the
// highest built ids.
func writeAfterBuild[W any](ctx context.Context, o *store.Opened[string, W]) error {
	var zero W
	return o.Paged().Update(ctx, func(tx *paged.Tx[string, W]) error {
		id, created, err := tx.CreateKeyedNode(ctx, "after-build", []string{"Person"},
			[]paged.Property{{Key: "name", Value: lpg.StringValue("after-build")}, {Key: "age", Value: lpg.Int64Value(1)}})
		if err != nil {
			return err
		}
		if !created {
			return fmt.Errorf("node not created")
		}
		_, err = tx.CreateRel(ctx, id, 1, "KNOWS", zero, nil)
		return err
	})
}

// pageFitNode is the node of exampleGraph whose groups overflow the record.
const pageFitNode = 8

// withoutNode drops the rendering line of node id.
func withoutNode(lines []string, id uint64) []string {
	prefix := fmt.Sprintf("%d ", id)
	return slices.DeleteFunc(slices.Clone(lines), func(l string) bool { return strings.HasPrefix(l, prefix) })
}
