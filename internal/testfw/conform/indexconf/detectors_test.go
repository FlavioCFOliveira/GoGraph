package indexconf_test

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RoaringBitmap/roaring/v2/roaring64"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/bsi"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/btree"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/hash"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/label"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/relprop"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/stats"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/indexconf"
	storebtree "github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// mutantEnv names the mutant a child process runs in TestHelperMutant.
const mutantEnv = "GOGRAPH_INDEXCONF_MUTANT"

// serializable claims the serializer contract.
func serializable() indexconf.Caps { return indexconf.Caps{Serializable: true} }

func hashOf(wrap func(*hash.Index[string]) indexconf.HashIndex[string]) indexconf.HashFactory[string] {
	return func(b hash.Binding[string]) (indexconf.HashIndex[string], error) {
		x, err := hash.NewBound(b)
		if err != nil {
			return nil, err
		}
		return wrap(x), nil
	}
}

func btreeOf(wrap func(*btree.Index[float64]) indexconf.BTreeIndex[float64]) indexconf.BTreeFactory[float64] {
	return func(b btree.Binding[float64]) (indexconf.BTreeIndex[float64], error) {
		x, err := btree.NewBound(b)
		if err != nil {
			return nil, err
		}
		return wrap(x), nil
	}
}

// realStats is the stats factory over package stats; mutants replace one
// field.
func realStats() indexconf.StatsFactory {
	return indexconf.StatsFactory{
		NewHLL: func() indexconf.HLLEstimator { return stats.NewHLL() },
		BuildHistogram: func(v, f []int64, b int, heavy func(int64) bool) indexconf.HistogramEstimator {
			return stats.BuildEquiDepth(v, f, b, heavy)
		},
		BuildTopK:    func(all []stats.MCVEntry[int64], k int) indexconf.MCVLister { return stats.BuildTopK(all, k) },
		AppendBundle: stats.AppendBundle[int64],
		DecodeBundle: stats.DecodeBundle[int64],
	}
}

// mutants are deliberately broken index wrappers; each must make its suite
// fail in a child process with the output TestDetectorsFire lists.
var mutants = map[string]func(t *testing.T){
	// Deletions are dropped: property deletes and label removals never
	// reach the index.
	"hash/drops-deletions": func(t *testing.T) {
		indexconf.RunHash(t, indexconf.StringKeys(), hashOf(func(x *hash.Index[string]) indexconf.HashIndex[string] {
			return dropsDeletions{x}
		}), serializable())
	},
	// Lookup omits the smallest node of a multi-node key.
	"hash/wrong-lookup": func(t *testing.T) {
		indexconf.RunHash(t, indexconf.StringKeys(), hashOf(func(x *hash.Index[string]) indexconf.HashIndex[string] {
			return wrongLookup{x}
		}), serializable())
	},
	// Deserialize swallows ErrIndexCorrupted.
	"hash/accepts-corruption": func(t *testing.T) {
		indexconf.RunHash(t, indexconf.StringKeys(), hashOf(func(x *hash.Index[string]) indexconf.HashIndex[string] {
			return acceptsCorruption{x}
		}), serializable())
	},
	// The build-log replay applies nothing: deltas committed during the
	// build are lost.
	"hash/lost-build-delta": func(t *testing.T) {
		indexconf.RunHash(t, indexconf.StringKeys(), hashOf(func(x *hash.Index[string]) indexconf.HashIndex[string] {
			return lostBuildDelta{x}
		}), serializable())
	},
	// Lookup caches its last answer in unsynchronised fields.
	"hash/racy-memo": func(t *testing.T) {
		indexconf.RunHash(t, indexconf.StringKeys(), hashOf(func(x *hash.Index[string]) indexconf.HashIndex[string] {
			return &racyMemo{Index: x}
		}), serializable())
	},
	// Range treats its upper bound as exclusive.
	"btree/off-by-one-range": func(t *testing.T) {
		indexconf.RunBTree(t, indexconf.NumericKeys(), btreeOf(func(x *btree.Index[float64]) indexconf.BTreeIndex[float64] {
			return offByOneRange{x}
		}), serializable())
	},
	// BulkLoadSorted sorts unsorted input instead of refusing it.
	"btree/accepts-unsorted": func(t *testing.T) {
		indexconf.RunBTree(t, indexconf.NumericKeys(), btreeOf(func(x *btree.Index[float64]) indexconf.BTreeIndex[float64] {
			return acceptsUnsorted{x}
		}), serializable())
	},
	// A node-scoped index also takes edge-label changes.
	"label/ignores-scope": func(t *testing.T) {
		indexconf.RunLabel(t, func(s label.Scope) indexconf.LabelIndex {
			if s == label.ScopeEdge {
				return label.NewEdgeIndex()
			}
			return ignoresScope{label.NewNodeIndex()}
		}, serializable())
	},
	// Seeks drop self-loop instances.
	"relprop/drops-self-loops": func(t *testing.T) {
		indexconf.RunRelProp(t, relprop.KindLookup, func(k relprop.Kind, b relprop.Binding) indexconf.RelPropIndex {
			return dropsSelfLoops{relprop.New(k, b)}
		})
	},
	// Sum truncates the high word of its 128-bit parts.
	"bsi/wrong-overflow": func(t *testing.T) {
		indexconf.RunBSI(t, func(b bsi.Binding) (indexconf.BSIIndex, error) {
			x, err := bsi.New(b)
			if err != nil {
				return nil, err
			}
			return wrongOverflow{indexconf.BSI(x)}, nil
		})
	},
	// Every fourth published transaction is dropped.
	"count/lost-delta": func(t *testing.T) {
		indexconf.RunCounts(t, func(t *testing.T, _ *testfw.Env) indexconf.CountsStore {
			return &lostDelta{Counts: conformCounts(t)}
		})
	},
	// Decrements are ignored.
	"countstore/drops-decrements": func(t *testing.T) {
		indexconf.RunCountStore(t, func() indexconf.CountStore { return dropsDecrements{count.New(0)} })
	},
	// The HLL estimate is 10% high.
	"stats/hll-overestimates": func(t *testing.T) {
		f := realStats()
		f.NewHLL = func() indexconf.HLLEstimator { return overestimates{stats.NewHLL()} }
		indexconf.RunStats(t, f)
	},
	// The histogram reports one row more than it summarises.
	"stats/histogram-total": func(t *testing.T) {
		f := realStats()
		f.BuildHistogram = func(v, fr []int64, b int, heavy func(int64) bool) indexconf.HistogramEstimator {
			return offTotal{stats.BuildEquiDepth(v, fr, b, heavy)}
		}
		indexconf.RunStats(t, f)
	},
	// The MCV list loses its last retained value.
	"stats/mcv-drops-last": func(t *testing.T) {
		f := realStats()
		f.BuildTopK = func(all []stats.MCVEntry[int64], k int) indexconf.MCVLister {
			return dropsLast{stats.BuildTopK(all, k)}
		}
		indexconf.RunStats(t, f)
	},
	// A damaged bundle decodes without error.
	"stats/bundle-accepts-damage": func(t *testing.T) {
		f := realStats()
		f.DecodeBundle = func(src []byte, conv stats.ValueConverter[int64]) (*stats.Stats[int64], error) {
			s, err := stats.DecodeBundle(src, conv)
			if err != nil {
				return nil, nil
			}
			return s, nil
		}
		indexconf.RunStats(t, f)
	},
}

// TestHelperMutant is not a test: it runs the mutant named by
// GOGRAPH_INDEXCONF_MUTANT when TestDetectorsFire re-executes the binary.
func TestHelperMutant(t *testing.T) {
	name := os.Getenv(mutantEnv)
	if name == "" {
		t.Skip("helper process for TestDetectorsFire; runs only in a child process")
	}
	testfw.Begin(t)
	m, ok := mutants[name]
	if !ok {
		t.Fatalf("unknown mutant %q", name)
	}
	m(t)
}

// TestDetectorsFire runs each mutant in a child process and requires the
// child to fail with the detector's message and the reproduce line.
func TestDetectorsFire(t *testing.T) {
	testfw.Begin(t)
	cases := []struct {
		mutant string
		want   []string
		race   bool // detected by the race detector; needs a -race binary
	}{
		{"hash/drops-deletions", []string{"--- FAIL: TestHelperMutant/maintenance", "indexconf: hash/string after commit", "last transactions:"}, false},
		{"hash/wrong-lookup", []string{"Lookup(", "missing ["}, false},
		{"hash/accepts-corruption", []string{"--- FAIL: TestHelperMutant/serializer", "error <nil>, want index: serialized form corrupted"}, false},
		{"hash/lost-build-delta", []string{"--- FAIL: TestHelperMutant/build-log", "after the build-log replay"}, false},
		{"hash/racy-memo", []string{"race detected during execution of test"}, true},
		{"btree/off-by-one-range", []string{"Range(", "missing ["}, false},
		{"btree/accepts-unsorted", []string{"--- FAIL: TestHelperMutant/bulk-load", "BulkLoadSorted of descending values: error <nil>, want btree: values must be in ascending order"}, false},
		{"label/ignores-scope", []string{"--- FAIL: TestHelperMutant/scope", "node-scoped label index after change"}, false},
		{"relprop/drops-self-loops", []string{"SeekType(", "want ["}, false},
		{"bsi/wrong-overflow", []string{"--- FAIL: TestHelperMutant/overflow/high-word", "Sum(all) = {Pos"}, false},
		{"count/lost-delta", []string{"indexconf: Count(", "want"}, false},
		{"countstore/drops-decrements", []string{"count.Store after transaction", "want"}, false},
		{"stats/hll-overestimates", []string{"--- FAIL: TestHelperMutant/hll", "beyond the bound 3·1.04/√4096"}, false},
		{"stats/histogram-total", []string{"--- FAIL: TestHelperMutant/histogram", "the bucket counts must sum to the row count"}, false},
		{"stats/mcv-drops-last", []string{"--- FAIL: TestHelperMutant/mcv", "want the exact top-"}, false},
		{"stats/bundle-accepts-damage", []string{"--- FAIL: TestHelperMutant/bundle", "want stats.ErrBundleCorrupt"}, false},
	}
	if len(cases) != len(mutants) {
		t.Fatalf("%d cases for %d mutants", len(cases), len(mutants))
	}
	for _, tc := range cases {
		t.Run(strings.ReplaceAll(tc.mutant, "/", "-"), func(t *testing.T) {
			testfw.Begin(t)
			if tc.race && !raceEnabled {
				t.Skip("detected only by the race detector; run with -race")
			}
			out, err := runChild(t, tc.mutant)
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() == 0 {
				t.Fatalf("child for mutant %q did not fail (err %v):\n%s", tc.mutant, err, out)
			}
			for _, w := range append(tc.want, "--- FAIL: TestHelperMutant", "REPRODUCE: GOGRAPH_TEST_SEED=") {
				if !strings.Contains(out, w) {
					t.Errorf("child output lacks %q:\n%s", w, out)
				}
			}
		})
	}
}

// runChild re-executes the test binary on TestHelperMutant with the mutant
// selected, and returns its combined output and exit error.
func runChild(t *testing.T, mutant string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHelperMutant$", "-test.count=1", "-test.v") //nolint:gosec // G204: re-executes this test binary with fixed arguments
	cmd.Env = childEnv(mutantEnv + "=" + mutant)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// childEnv is the parent's environment plus extra, with atexit_sleep_ms=0
// appended to GORACE so that a -race child does not sleep at exit.
func childEnv(extra ...string) []string {
	goRace := "atexit_sleep_ms=0"
	var env []string
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if k == "GORACE" {
			if v = strings.TrimSpace(v); v != "" {
				goRace = v + " " + goRace
			}
			continue
		}
		if k == mutantEnv {
			continue
		}
		env = append(env, kv)
	}
	return append(append(env, "GORACE="+goRace), extra...)
}

// conformCounts returns a count.Counts over the COUNTS tree of a fresh
// in-memory paged store closed when t ends.
func conformCounts(t *testing.T) *count.Counts {
	t.Helper()
	ctx := t.Context()
	g, err := paged.OpenInMemory(ctx, paged.Config[int, float64]{Codec: txn.NewIntCodec(), Weightless: true}, &paged.Options{PageCacheBytes: 8 << 20})
	if err != nil {
		t.Fatalf("paged.OpenInMemory: %v", err)
	}
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := g.Close(cctx); err != nil {
			t.Errorf("paged.Graph.Close: %v", err)
		}
	})
	b, err := memtrack.NewBudget(0, 0)
	if err != nil {
		t.Fatalf("memtrack.NewBudget: %v", err)
	}
	acct, err := b.Account("counts-detector")
	if err != nil {
		t.Fatalf("Budget.Account: %v", err)
	}
	comp := g.Components()
	tree, err := comp.Directory.Open(ctx, storebtree.TreeCounts)
	if err != nil {
		t.Fatalf("open COUNTS tree: %v", err)
	}
	c, err := count.NewCounts(count.CountsConfig{Tree: tree, Logger: comp.Logger, WAL: comp.WAL, Clock: &mvcc.Clock{}, Horizon: &mvcc.Horizon{}, Account: acct})
	if err != nil {
		t.Fatalf("count.NewCounts: %v", err)
	}
	return c
}

// dropsDeletions ignores property deletions and label removals.
type dropsDeletions struct{ *hash.Index[string] }

func deletion(c index.Change) bool {
	return c.Op == index.OpDelNodeProperty || c.Op == index.OpRemoveNodeLabel
}

func (d dropsDeletions) Apply(c index.Change) {
	if !deletion(c) {
		d.Index.Apply(c)
	}
}

func (d dropsDeletions) ApplyInState(c index.Change, st index.NodeState) {
	if !deletion(c) {
		d.Index.ApplyInState(c, st)
	}
}

func (d dropsDeletions) ApplyResolved(c index.Change, cur any, ok bool) {
	if !deletion(c) {
		d.Index.ApplyResolved(c, cur, ok)
	}
}

// wrongLookup omits the smallest node of a key holding several.
type wrongLookup struct{ *hash.Index[string] }

func (w wrongLookup) Lookup(v string) *roaring64.Bitmap {
	bm := w.Index.Lookup(v)
	if bm.GetCardinality() > 1 {
		bm.Remove(bm.Minimum())
	}
	return bm
}

// acceptsCorruption reports success for a corrupted payload.
type acceptsCorruption struct{ *hash.Index[string] }

func (a acceptsCorruption) Deserialize(r io.Reader) error {
	if err := a.Index.Deserialize(r); err != nil && !errors.Is(err, index.ErrIndexCorrupted) {
		return err
	}
	return nil
}

// lostBuildDelta applies nothing replayed from a build log.
type lostBuildDelta struct{ *hash.Index[string] }

func (lostBuildDelta) ApplyResolved(index.Change, any, bool) {}

// racyMemo caches the last Lookup without synchronisation, invalidated by
// every applied change.
type racyMemo struct {
	*hash.Index[string]
	res *roaring64.Bitmap
	key string
}

func (m *racyMemo) Lookup(v string) *roaring64.Bitmap {
	if m.res != nil && m.key == v {
		return m.res.Clone()
	}
	res := m.Index.Lookup(v)
	m.key, m.res = v, res.Clone()
	return res
}

func (m *racyMemo) ApplyInState(c index.Change, st index.NodeState) {
	m.res = nil
	m.Index.ApplyInState(c, st)
}

func (m *racyMemo) ApplyResolved(c index.Change, cur any, ok bool) {
	m.res = nil
	m.Index.ApplyResolved(c, cur, ok)
}

// offByOneRange excludes the upper bound's key from Range.
type offByOneRange struct{ *btree.Index[float64] }

func (o offByOneRange) Range(lo, hi float64) *roaring64.Bitmap {
	bm := o.Index.Range(lo, hi)
	bm.AndNot(o.Lookup(hi))
	return bm
}

// acceptsUnsorted sorts the input of BulkLoadSorted instead of refusing it.
type acceptsUnsorted struct{ *btree.Index[float64] }

func (a acceptsUnsorted) BulkLoadSorted(values []float64, nodes []graph.NodeID) error {
	return a.BulkLoad(values, nodes)
}

// ignoresScope turns edge-label changes into node-label changes.
type ignoresScope struct{ *label.Index }

func (s ignoresScope) Apply(c index.Change) {
	switch c.Op {
	case index.OpAddEdgeLabel:
		c.Op = index.OpAddNodeLabel
	case index.OpRemoveEdgeLabel:
		c.Op = index.OpRemoveNodeLabel
	}
	s.Index.Apply(c)
}

// dropsSelfLoops removes self-loop instances from type seeks.
type dropsSelfLoops struct{ *relprop.Index }

func (d dropsSelfLoops) SeekType(t string, dst []relprop.Hit) []relprop.Hit {
	return slices.DeleteFunc(d.Index.SeekType(t, dst), func(h relprop.Hit) bool { return h.Start == h.End })
}

// wrongOverflow truncates the high words of the sum.
type wrongOverflow struct{ indexconf.BSIAdapter }

func (w wrongOverflow) Sum(cand *roaring64.Bitmap) bsi.Sums {
	s := w.BSIAdapter.Sum(cand)
	s.Pos.Hi, s.Neg.Hi = 0, 0
	return s
}

// lostDelta drops every fourth published transaction.
type lostDelta struct {
	*count.Counts
	n atomic.Int64
}

func (l *lostDelta) Apply(stream int, ts uint64, td *count.TxDeltas) {
	if l.n.Add(1)%4 == 0 {
		l.Abandon(td)
		return
	}
	l.Counts.Apply(stream, ts, td)
}

// dropsDecrements ignores negative deltas.
type dropsDecrements struct{ *count.Store }

func (d dropsDecrements) Apply(x count.Delta) {
	if x.Delta > 0 {
		d.Store.Apply(x)
	}
}

// overestimates inflates the HLL estimate by 10%.
type overestimates struct{ *stats.HLL }

func (o overestimates) Estimate() float64 { return o.HLL.Estimate() * 1.1 }

// offTotal reports one row more than the histogram summarises.
type offTotal struct{ *stats.Histogram[int64] }

func (o offTotal) Total() int64 { return o.Histogram.Total() + 1 }

// dropsLast loses the last retained most-common value.
type dropsLast struct{ *stats.MCVList[int64] }

func (d dropsLast) Entries() []stats.MCVEntry[int64] {
	e := d.MCVList.Entries()
	if len(e) > 0 {
		e = e[:len(e)-1]
	}
	return e
}

func (d dropsLast) Len() int { return len(d.Entries()) }
