package index_test

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/stats"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// identityConv is the stats.ValueConverter of a property-valued statistics
// store: bundles decode to the stored values themselves.
type identityConv struct{}

func (identityConv) ToProperty(v lpg.PropertyValue) (lpg.PropertyValue, bool) { return v, true }
func (identityConv) FromProperty(pv lpg.PropertyValue) lpg.PropertyValue      { return pv }

// TestStatisticsBundles: Engine.RefreshStatistics persists one bundle per
// (label, property) pair; read back through a fresh stats.Store they decode,
// with the exact label counts of an unsampled store. A bundle truncated by
// one byte is refused with stats.ErrBundleCorrupt; the store stays usable: a
// new engine, whose first plan loads the corrupt set, answers queries, a write
// commits, and the next refresh persists a set that decodes again.
func TestStatisticsBundles(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	s := storetest.Open[string, float64](t, env)
	eng := newEngine(t, env, s)
	mustTx(ctx, t, eng, "UNWIND range(1, 300) AS i CREATE (:A {x: i % 7, s: 'v' + toString(i % 5)})")
	mustTx(ctx, t, eng, "UNWIND range(1, 50) AS i CREATE (:B {y: toFloat(i)})")
	if err := eng.RefreshStatistics(ctx); err != nil {
		t.Fatalf("RefreshStatistics: %v", err)
	}
	g := s.Graph()
	want := map[string]int64{"A.x": 300, "A.s": 300, "B.y": 50}
	requireBundles(ctx, t, g, want)

	persisted := g.Components().Stats
	var good []record.StatsBundle
	if err := persisted.Read(ctx, 1<<20, func(b record.StatsBundle) error {
		good = append(good, record.StatsBundle{Label: b.Label, Prop: b.Prop, Data: slices.Clone(b.Data)})
		return nil
	}); err != nil {
		t.Fatalf("read persisted bundles: %v", err)
	}
	if len(good) != len(want) {
		t.Fatalf("%d persisted bundles, want %d", len(good), len(want))
	}
	if err := persisted.Replace(ctx, bundlesOf(good, true)); err != nil {
		t.Fatalf("persist truncated bundles: %v", err)
	}
	if _, err := loadStats(ctx, t, g); !errors.Is(err, stats.ErrBundleCorrupt) {
		t.Fatalf("Load of truncated bundles: error %v, want stats.ErrBundleCorrupt", err)
	}

	eng2 := newEngine(t, env, s)
	got, err := rows(ctx, eng2, "MATCH (n:A) WHERE n.x = 3 RETURN count(n)")
	if err != nil {
		t.Fatalf("query over corrupt statistics: %v", err)
	}
	if strings.Join(got, "") != "43" {
		t.Fatalf("count of x = 3: %v, want 43", got)
	}
	mustTx(ctx, t, eng2, "CREATE (:A {x: 3, s: 'w'})")
	if err := eng.RefreshStatistics(ctx); err != nil {
		t.Fatalf("RefreshStatistics after corruption: %v", err)
	}
	want["A.x"], want["A.s"] = 301, 301
	requireBundles(ctx, t, g, want)
	closeAll(ctx, t, s, eng2, eng)
}

// bundlesOf yields bs, each truncated by one byte when truncate is set.
func bundlesOf(bs []record.StatsBundle, truncate bool) iter.Seq2[record.StatsBundle, error] {
	return func(yield func(record.StatsBundle, error) bool) {
		for _, b := range bs {
			if truncate {
				b.Data = b.Data[:len(b.Data)-1]
			}
			if !yield(b, nil) {
				return
			}
		}
	}
}

// loadStats reads the persisted statistics of g through a fresh stats.Store
// charged to a tracking-only budget.
func loadStats(ctx context.Context, t testing.TB, g *paged.Graph[string, float64]) (map[stats.Key]*stats.Stats[lpg.PropertyValue], error) {
	t.Helper()
	b, err := memtrack.NewBudget(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	acct, err := b.Account("battery-index-stats")
	if err != nil {
		t.Fatal(err)
	}
	st, err := stats.NewStore(stats.StoreConfig[lpg.PropertyValue]{Persisted: g.Components().Stats, Converter: identityConv{}, Account: acct})
	if err != nil {
		t.Fatal(err)
	}
	return st.Load(ctx)
}

// requireBundles fails t unless the persisted statistics of g decode to
// exactly the pairs of want ("Label.prop"), each with the label count want
// holds.
func requireBundles(ctx context.Context, t testing.TB, g *paged.Graph[string, float64], want map[string]int64) {
	t.Helper()
	set, err := loadStats(ctx, t, g)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	got := map[string]int64{}
	for k, st := range set {
		label, ok, err := g.Tokens().Resolve(ctx, record.TokenLabel, k.Label)
		if err != nil || !ok {
			t.Fatalf("label token %d: %v", k.Label, err)
		}
		prop, ok, err := g.Tokens().Resolve(ctx, record.TokenPropKey, k.Prop)
		if err != nil || !ok {
			t.Fatalf("property token %d: %v", k.Prop, err)
		}
		if st.Sampled() {
			t.Errorf("bundle %s.%s is sampled on a store of a few pages", label, prop)
		}
		got[label+"."+prop] = st.LabelCount()
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("decoded bundles (pair: label count) %v, want %v", got, want)
	}
}
