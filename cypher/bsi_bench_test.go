package cypher_test

// bsi_bench_test.go — the measurement plan of rmp #3200 (design
// docs/design-schema-indexes-376.md §5.4): range and aggregate reads over
// uniform, Zipf, low-cardinality and mixed-type integer data, through the
// btree path, the bit-sliced index path and the scan; and write-maintenance
// cost of SET commits with no index, a btree and a BSI.
//
// The file compiles against the base f5ccd096, which has no BSI: there the
// "bsi" arm cannot create its index and is skipped, so base and new binaries
// can be run interleaved over identical fixtures.
//
// Fixture: 1<<20 nodes, half of them :L. Run with GOGRAPH_FSYNC_LATENCY=off.

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

const bsiBenchNodes = 1 << 20

// bsiBenchDists names the four value distributions; each is one property of
// every :L node.
var bsiBenchDists = []string{"uniform", "zipf", "lowcard", "mixed"}

// bsiBenchFixture holds one graph per index arm plus the sorted values of
// every distribution over the :L nodes.
type bsiBenchFixture struct {
	engines map[string]*cypher.Engine // "btree", "bsi", "scan"; bsi is nil on base
	sorted  map[string][]int64        // integer values of each distribution, sorted
}

var (
	bsiBenchOnce sync.Once
	bsiBenchFix  *bsiBenchFixture
)

// bsiBenchValue returns the deterministic value of node i for dist; ok is false
// for a mixed-type node, which holds a float.
func bsiBenchValues() map[string][]any {
	r := rand.New(rand.NewPCG(3200, 1)) //nolint:gosec // G404: a seeded benchmark fixture
	zipf := rand.NewZipf(r, 1.1, 1, 1<<20)
	out := map[string][]any{}
	for _, d := range bsiBenchDists {
		out[d] = make([]any, bsiBenchNodes)
	}
	for i := 0; i < bsiBenchNodes; i++ {
		out["uniform"][i] = r.Int64N(1<<21) - 1<<20
		out["zipf"][i] = int64(zipf.Uint64())
		out["lowcard"][i] = int64(r.IntN(16))*1000 - 8000
		if r.IntN(100) == 0 {
			out["mixed"][i] = float64(r.Int64N(1<<21)-1<<20) + 0.5
		} else {
			out["mixed"][i] = r.Int64N(1<<21) - 1<<20
		}
	}
	return out
}

// bsiBenchGraph builds one graph of the fixture through the raw lpg API.
func bsiBenchGraph(b *testing.B, vals map[string][]any) *lpg.Graph[string, float64] {
	g := lpg.New[string, float64](adjlist.Config{})
	for i := 0; i < bsiBenchNodes; i++ {
		key := fmt.Sprintf("n%d", i)
		bsiMust(b, g.AddNode(key))
		label := "M"
		if i%2 == 0 {
			label = "L"
		}
		bsiMust(b, g.SetNodeLabel(key, label))
		for _, d := range bsiBenchDists {
			switch v := vals[d][i].(type) {
			case int64:
				bsiMust(b, g.SetNodeProperty(key, d, lpg.Int64Value(v)))
			case float64:
				bsiMust(b, g.SetNodeProperty(key, d, lpg.Float64Value(v)))
			}
		}
	}
	return g
}

func bsiMust(b *testing.B, err error) {
	if err != nil {
		b.Fatal(err)
	}
}

func bsiBenchExec(b *testing.B, eng *cypher.Engine, q string, params map[string]expr.Value) error {
	r, err := eng.Run(context.Background(), q, params)
	if err != nil {
		return err
	}
	for r.Next() {
	}
	rerr := r.Err()
	if cerr := r.Close(); rerr == nil {
		rerr = cerr
	}
	return rerr
}

func bsiBenchDDL(b *testing.B, eng *cypher.Engine, q string) error {
	r, err := eng.RunInTxAny(context.Background(), q, nil)
	if err != nil {
		return err
	}
	for r.Next() {
	}
	rerr := r.Err()
	if cerr := r.Close(); rerr == nil {
		rerr = cerr
	}
	return rerr
}

func bsiBenchFixtureGet(b *testing.B) *bsiBenchFixture {
	bsiBenchOnce.Do(func() {
		start := time.Now()
		vals := bsiBenchValues()
		f := &bsiBenchFixture{engines: map[string]*cypher.Engine{}, sorted: map[string][]int64{}}
		for _, d := range bsiBenchDists {
			var s []int64
			for i := 0; i < bsiBenchNodes; i += 2 {
				if v, ok := vals[d][i].(int64); ok {
					s = append(s, v)
				}
			}
			slices.Sort(s)
			f.sorted[d] = s
		}
		gBT := bsiBenchGraph(b, vals)
		bt := cypher.NewEngine(gBT)
		for _, d := range bsiBenchDists {
			bsiMust(b, bsiBenchDDL(b, bt, fmt.Sprintf("CREATE INDEX FOR (n:L) ON (n.%s) OPTIONS {indexType: 'btree'}", d)))
		}
		f.engines["btree"] = bt
		f.engines["scan"] = cypher.NewEngineWithOptions(gBT, cypher.EngineOptions{DisableRangeIndexSeek: true})
		gBSI := bsiBenchGraph(b, vals)
		bs := cypher.NewEngine(gBSI)
		if err := bsiBenchDDL(b, bs, "CREATE INDEX FOR (n:L) ON (n.uniform) OPTIONS {indexType: 'bsi'}"); err == nil {
			for _, d := range bsiBenchDists[1:] {
				bsiMust(b, bsiBenchDDL(b, bs, fmt.Sprintf("CREATE INDEX FOR (n:L) ON (n.%s) OPTIONS {indexType: 'bsi'}", d)))
			}
			f.engines["bsi"] = bs
		}
		b.Logf("fixture built in %v", time.Since(start))
		bsiBenchFix = f
	})
	return bsiBenchFix
}

// bsiBenchBounds returns [lo, hi) bounds over sorted selecting about frac of it.
func bsiBenchBounds(sorted []int64, frac float64) (lo, hi int64) {
	n := len(sorted)
	w := int(float64(n) * frac)
	start := (n - w) / 2
	lo = sorted[start]
	end := start + w
	if end >= n {
		return lo, sorted[n-1] + 1
	}
	return lo, sorted[end]
}

// BenchmarkBSIRead runs the read operations of §5.4 over every distribution
// and arm.
func BenchmarkBSIRead(b *testing.B) {
	f := bsiBenchFixtureGet(b)
	for _, d := range bsiBenchDists {
		type op struct {
			name   string
			q      string
			params map[string]expr.Value
		}
		ops := make([]op, 0, 6)
		for _, frac := range []float64{0.001, 0.01, 0.10, 0.50} {
			lo, hi := bsiBenchBounds(f.sorted[d], frac)
			ops = append(ops, op{
				name:   fmt.Sprintf("range=%g", frac*100),
				q:      fmt.Sprintf("MATCH (n:L) WHERE n.%s >= $lo AND n.%s < $hi RETURN count(n) AS c", d, d),
				params: map[string]expr.Value{"lo": expr.IntegerValue(lo), "hi": expr.IntegerValue(hi)},
			})
		}
		ops = append(ops, op{
			name: "agg=all",
			q:    fmt.Sprintf("MATCH (n:L) RETURN sum(n.%s), min(n.%s), max(n.%s), avg(n.%s), count(n.%s)", d, d, d, d, d),
		})
		lo, hi := bsiBenchBounds(f.sorted[d], 0.10)
		ops = append(ops, op{
			name:   "agg=range10",
			q:      fmt.Sprintf("MATCH (n:L) WHERE n.%s >= $lo AND n.%s < $hi RETURN sum(n.%s), min(n.%s), max(n.%s), avg(n.%s), count(n.%s)", d, d, d, d, d, d, d),
			params: map[string]expr.Value{"lo": expr.IntegerValue(lo), "hi": expr.IntegerValue(hi)},
		})
		for _, o := range ops {
			for _, arm := range []string{"scan", "btree", "bsi"} {
				b.Run(fmt.Sprintf("dist=%s/op=%s/arm=%s", d, o.name, arm), func(b *testing.B) {
					eng := f.engines[arm]
					if eng == nil {
						b.Skip("no BSI in this build")
					}
					b.ReportAllocs()
					for b.Loop() {
						if err := bsiBenchExec(b, eng, o.q, o.params); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		}
	}
}

// BenchmarkBSIWrite measures SET commits of batch nodes on a 1<<16-node label
// with no index on the written property, a btree, or a BSI. Every arm holds the
// same hash index on k, which the batch's MATCH uses. It reports the p50 and p99
// statement latency besides ns/op.
func BenchmarkBSIWrite(b *testing.B) {
	const nodes = 1 << 16
	for _, arm := range []string{"none", "btree", "bsi"} {
		g := lpg.New[string, float64](adjlist.Config{})
		eng := cypher.NewEngine(g)
		bsiMust(b, bsiBenchDDL(b, eng, fmt.Sprintf("UNWIND range(0, %d) AS i CREATE (:W {k: i, p: i})", nodes-1)))
		bsiMust(b, bsiBenchDDL(b, eng, "CREATE INDEX FOR (n:W) ON (n.k)"))
		skip := false
		switch arm {
		case "btree":
			bsiMust(b, bsiBenchDDL(b, eng, "CREATE INDEX FOR (n:W) ON (n.p) OPTIONS {indexType: 'btree'}"))
		case "bsi":
			skip = bsiBenchDDL(b, eng, "CREATE INDEX FOR (n:W) ON (n.p) OPTIONS {indexType: 'bsi'}") != nil
		}
		for _, batch := range []int{1, 64, 4096} {
			b.Run(fmt.Sprintf("arm=%s/batch=%d", arm, batch), func(b *testing.B) {
				if skip {
					b.Skip("no BSI in this build")
				}
				r := rand.New(rand.NewPCG(uint64(batch), 7)) //nolint:gosec // G404: a seeded benchmark workload
				ids := make(expr.ListValue, batch)
				var lat []time.Duration
				b.ReportAllocs()
				for b.Loop() {
					for i := range ids {
						ids[i] = expr.IntegerValue(r.IntN(nodes))
					}
					t0 := time.Now()
					res, err := eng.RunInTx(context.Background(),
						"UNWIND $ids AS i MATCH (n:W {k: i}) SET n.p = n.p + 1",
						map[string]expr.Value{"ids": ids})
					if err != nil {
						b.Fatal(err)
					}
					for res.Next() {
					}
					if err := res.Err(); err != nil {
						b.Fatal(err)
					}
					_ = res.Close()
					lat = append(lat, time.Since(t0))
				}
				sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
				b.ReportMetric(float64(lat[len(lat)/2].Nanoseconds()), "p50-ns")
				b.ReportMetric(float64(lat[len(lat)*99/100].Nanoseconds()), "p99-ns")
			})
		}
	}
}
