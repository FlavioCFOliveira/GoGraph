package query_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/query"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

type pred = query.Predicate[int, int64]

// step is one builder call of a pattern: a Vertex with preds, or an Out.
type step struct {
	out   bool
	preds []pred
}

func v(preds ...pred) step { return step{preds: preds} }

var out = step{out: true}

func label(name string) pred { return query.WithLabel[int, int64](name) }

func eq(key string, val lpg.PropertyValue) pred { return query.WithProperty[int, int64](key, val) }

func rng(key string, lo, hi lpg.PropertyValue) pred {
	return query.WithRange[int, int64](key, lo, hi)
}

var (
	i64 = lpg.Int64Value
	f64 = lpg.Float64Value
	str = lpg.StringValue
)

// storeQueries are the patterns both engines answer. They cover label
// seeds, the INTEGER/FLOAT equality and order unification (5 = 5.0, exact
// comparison above 2^53), string, boolean and mixed-kind properties, NaN,
// absent tokens, hops, and multi-call conjunctions — each with and without a
// covering index on the store side.
var storeQueries = []struct {
	name  string
	steps []step
}{
	{"label", []step{v(label("A"))}},
	{"two-labels", []step{v(label("A"), label("B"))}},
	{"int-equal", []step{v(label("A"), eq("n", i64(5)))}},
	{"float-equal-int", []step{v(label("A"), eq("n", f64(5)))}},
	{"float-equal-frac", []step{v(label("A"), eq("n", f64(6.5)))}},
	{"zero-equal", []step{v(label("A"), eq("n", i64(0)))}},            // stale candidates after mutate: 20 (0 → 6), 40 (deleted)
	{"half-equal", []step{v(label("A"), eq("n", f64(0.5)))}},          // stale candidate after mutate: 30 (label A removed)
	{"zero-range", []step{v(label("A"), rng("n", i64(0), f64(0.5)))}}, // both kinds of stale candidate
	{"int-range", []step{v(label("A"), rng("n", i64(3), i64(7)))}},
	{"mixed-range", []step{v(label("A"), rng("n", f64(3.5), i64(6)))}},
	{"range-two-labels", []step{v(label("A"), label("C"), rng("n", i64(0), f64(9.5)))}},
	{"big-int-equal", []step{v(label("A"), eq("n", i64(1<<53+1)))}},
	{"big-int-equal-float", []step{v(label("A"), eq("n", i64(1<<53)))}},
	{"big-range", []step{v(label("A"), rng("n", i64(1<<53), i64(1<<53+1)))}},
	{"string-equal", []step{v(label("A"), eq("s", str("s10")))}},
	{"string-range", []step{v(label("A"), rng("s", str("s10"), str("s40")))}},
	{"mixed-kind-key", []step{v(label("A"), eq("s", i64(6)))}},
	{"bool", []step{v(label("B"), eq("b", lpg.BoolValue(true)))}},
	{"no-label-seed", []step{v(eq("n", i64(5)))}},
	{"nan-equal", []step{v(label("A"), eq("n", f64(math.NaN())))}},
	{"nan-bound", []step{v(label("A"), rng("n", f64(math.NaN()), i64(9)))}},
	{"incomparable-bounds", []step{v(label("A"), rng("n", str("a"), i64(9)))}},
	{"inverted-range", []step{v(label("A"), rng("n", i64(9), i64(1)))}},
	{"missing-label", []step{v(label("Missing"))}},
	{"missing-key", []step{v(label("A"), eq("missing", i64(1)))}},
	{"all-then-label", []step{v(), v(label("A"))}},
	{"two-calls", []step{v(label("A")), v(rng("n", i64(2), i64(8)))}},
	{"hop", []step{v(label("A"), eq("n", i64(5))), out, v(label("B"))}},
	{"two-hops", []step{v(label("C")), out, out}},
	{"hop-missing-label", []step{v(label("A")), out, v(label("Missing"))}},
}

// queryModel builds the same graph in both engines.
type queryModel struct {
	mem   *lpg.Graph[int, int64]
	store *paged.Graph[int, int64]
}

const queryNodes = 160

// nodeProps returns the properties of node i.
func nodeProps(i int) map[string]lpg.PropertyValue {
	p := map[string]lpg.PropertyValue{}
	switch i % 4 {
	case 0:
		p["n"] = i64(int64(i % 10))
	case 1:
		p["n"] = f64(float64(i % 10))
	case 2:
		p["n"] = f64(float64(i%10) + 0.5)
	}
	switch i {
	case 2:
		p["n"] = i64(1<<53 + 1)
	case 4:
		p["n"] = f64(1 << 53)
	case 6:
		p["n"] = f64(math.NaN())
	}
	if i%3 != 0 {
		p["s"] = str(fmt.Sprintf("s%02d", i%50))
	} else {
		p["s"] = i64(int64(i % 10))
	}
	if i%7 != 0 {
		p["b"] = lpg.BoolValue(i%2 == 0)
	}
	return p
}

func nodeLabels(i int) []string {
	var ls []string
	for _, l := range []struct {
		name string
		mod  int
	}{{"A", 2}, {"B", 3}, {"C", 5}} {
		if i%l.mod == 0 {
			ls = append(ls, l.name)
		}
	}
	return ls
}

// indexes are the (label, property) indexes of the indexed store; the first
// is created before the data (maintained by the writers), the others after
// (populated by the build).
var indexes = [][2]string{{"A", "n"}, {"A", "s"}, {"B", "b"}, {"C", "n"}}

func newQueryModel(t *testing.T, indexed bool) *queryModel {
	t.Helper()
	ctx := context.Background()
	s, err := paged.OpenInMemory(ctx,
		paged.Config[int, int64]{Codec: txn.NewIntCodec(), WeightCodec: txn.NewInt64WeightCodec()},
		&paged.Options{PageCacheBytes: 4 << 20})
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	createIndex := func(ix [2]string) {
		_, err := s.CreateIndex(ctx, paged.IndexSpec{
			Name: ix[0] + "_" + ix[1], Token: ix[0], PropKey: ix[1], Entity: record.SchemaNodes, Kind: 2,
		})
		if err != nil {
			t.Fatalf("CreateIndex %v: %v", ix, err)
		}
	}
	if indexed {
		createIndex(indexes[0])
	}
	m := &queryModel{mem: lpg.New[int, int64](adjlist.Config{}), store: s}
	r := rand.New(rand.NewPCG(3491, 1)) //nolint:gosec // G404: seeded PCG — both engines must load the same reproducible graph, which a CSPRNG would destroy.
	type arc struct{ src, dst int }
	var arcs []arc
	for i := range queryNodes {
		for range r.IntN(3) {
			arcs = append(arcs, arc{i, r.IntN(queryNodes)})
		}
		if i%11 == 0 {
			arcs = append(arcs, arc{i, i})
		}
	}
	err = s.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		ids := make([]uint64, queryNodes)
		for i := range queryNodes {
			id, _, err := tx.MergeNode(ctx, i)
			if err != nil {
				return err
			}
			ids[i] = id
			for _, l := range nodeLabels(i) {
				if _, err := tx.AddLabel(ctx, id, l); err != nil {
					return err
				}
			}
			for k, pv := range nodeProps(i) {
				if err := tx.SetNodeProperty(ctx, id, k, pv); err != nil {
					return err
				}
			}
		}
		for _, a := range arcs {
			if _, err := tx.CreateRel(ctx, ids[a.src], ids[a.dst], paged.DefaultRelType, 1, nil); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("load store: %v", err)
	}
	for i := range queryNodes {
		must(t, m.mem.AddNode(i))
		for _, l := range nodeLabels(i) {
			must(t, m.mem.SetNodeLabel(i, l))
		}
		for k, pv := range nodeProps(i) {
			must(t, m.mem.SetNodeProperty(i, k, pv))
		}
	}
	for _, a := range arcs {
		must(t, m.mem.AddEdge(a.src, a.dst, 1))
	}
	if indexed {
		for _, ix := range indexes[1:] {
			createIndex(ix)
		}
	}
	return m
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// memAnswer runs steps on the in-memory engine, the oracle. It starts every
// pattern with an unconstrained Vertex, so that the first label predicate is
// evaluated per node: the in-memory engine's label-index seed still returns a
// node after lpg.Graph.RemoveNodeLabel (observed during task 3491 and
// reported; outside the store engine under test), while its per-node filter
// is exact. The answer is the same pattern's by definition.
func (m *queryModel) memAnswer(steps []step) []int {
	e := query.New(m.mem, csr.BuildFromAdjList(m.mem.AdjList()))
	p := e.Match().Vertex()
	for _, s := range steps {
		if s.out {
			p = p.Out()
		} else {
			p = p.Vertex(s.preds...)
		}
	}
	got := p.Collect()
	slices.Sort(got)
	return got
}

// storeAnswer runs steps on an open store pattern and returns its keys, in
// the node-id order Collect documents.
func storeAnswer(t *testing.T, p *query.StorePattern[int, int64], steps []step) []int {
	t.Helper()
	ctx := context.Background()
	for _, s := range steps {
		if s.out {
			p = p.Out(ctx)
		} else {
			p = p.Vertex(ctx, s.preds...)
		}
	}
	got, err := p.Collect(ctx)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	card, err := p.Cardinality()
	if err != nil || card != uint64(len(got)) {
		t.Fatalf("Cardinality = %d, %v; Collect returned %d keys", card, err, len(got))
	}
	ids := slices.Collect(p.NodeIDs())
	if !slices.IsSorted(ids) || len(ids) != len(got) {
		t.Fatalf("NodeIDs = %v: not ascending or not %d ids", ids, len(got))
	}
	return got
}

func (m *queryModel) storeAnswer(t *testing.T, steps []step) []int {
	t.Helper()
	p, err := query.NewStore(m.store).Match(context.Background())
	if err != nil {
		t.Fatalf("Match: %v", err)
	}
	defer p.Close()
	got := storeAnswer(t, p, steps)
	slices.Sort(got)
	return got
}

// compare runs every query on both engines.
func (m *queryModel) compare(t *testing.T) {
	t.Helper()
	nonEmpty := 0
	for _, q := range storeQueries {
		want := m.memAnswer(q.steps)
		got := m.storeAnswer(t, q.steps)
		if !slices.Equal(got, want) {
			t.Errorf("%s: store engine = %v, in-memory engine = %v", q.name, got, want)
		}
		if len(want) > 0 {
			nonEmpty++
		}
	}
	if nonEmpty < len(storeQueries)/2 {
		t.Fatalf("only %d of %d queries match anything: the fixture does not exercise the engines", nonEmpty, len(storeQueries))
	}
}

// mutate applies the same changes to both engines: values moved away from
// indexed values (stale index candidates the seek must recheck), labels
// removed and added to nodes that already carry an indexed value, properties
// removed, nodes detach-deleted, and new nodes created.
func (m *queryModel) mutate(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	type change struct {
		key    int
		setN   *lpg.PropertyValue
		delN   bool
		addA   bool
		dropA  bool
		delete bool
	}
	six, five := i64(6), i64(5)
	changes := []change{
		{key: 10, setN: &six},  // n 0 → 6
		{key: 20, setN: &six},  // n 0 → 6
		{key: 5, setN: &six},   // C, float 5 → int 6
		{key: 25, delN: true},  // C, n removed
		{key: 30, dropA: true}, // A dropped, keeps n
		{key: 15, addA: true},  // gains A with n = 5.0 already set
		{key: 35, addA: true},  // gains A with n = 5.0
		{key: 40, delete: true},
		{key: 45, delete: true},
		{key: 1000, addA: true, setN: &five}, // new node
	}
	err := m.store.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		for _, c := range changes {
			id, _, err := tx.MergeNode(ctx, c.key)
			if err != nil {
				return err
			}
			switch {
			case c.delete:
				err = tx.DetachDeleteNode(ctx, id)
			case c.delN:
				_, err = tx.RemoveNodeProperty(ctx, id, "n")
			case c.dropA:
				_, err = tx.RemoveLabel(ctx, id, "A")
			}
			if err == nil && c.addA {
				_, err = tx.AddLabel(ctx, id, "A")
			}
			if err == nil && c.setN != nil {
				err = tx.SetNodeProperty(ctx, id, "n", *c.setN)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("mutate store: %v", err)
	}
	for _, c := range changes {
		if c.key == 1000 {
			must(t, m.mem.AddNode(c.key))
		}
		switch {
		case c.delete:
			must(t, m.mem.RemoveNode(c.key))
		case c.delN:
			must(t, m.mem.DelNodeProperty(c.key, "n"))
		case c.dropA:
			must(t, m.mem.RemoveNodeLabel(c.key, "A"))
		}
		if c.addA {
			must(t, m.mem.SetNodeLabel(c.key, "A"))
		}
		if c.setN != nil {
			must(t, m.mem.SetNodeProperty(c.key, "n", *c.setN))
		}
	}
}

// TestStoreEngine_MatchesInMemoryEngine proves that StoreEngine answers
// every pattern as the in-memory Engine does — with no index and with
// covering indexes (one maintained by the writers, the others built after
// the data) — before and after updates that leave stale index candidates
// behind, which the per-node recheck must reject.
func TestStoreEngine_MatchesInMemoryEngine(t *testing.T) {
	t.Parallel()
	for _, indexed := range []bool{false, true} {
		t.Run(fmt.Sprintf("indexed=%v", indexed), func(t *testing.T) {
			t.Parallel()
			m := newQueryModel(t, indexed)
			m.compare(t)
			m.mutate(t)
			m.compare(t)
		})
	}
}

// TestStorePattern_Snapshot proves that a pattern reads the snapshot pinned
// by Match: a commit after Match is invisible to every later step of the
// pattern, and a pattern opened after the commit sees it.
func TestStorePattern_Snapshot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newQueryModel(t, true)
	q := []step{v(label("A"), eq("n", i64(5))), out, v(label("B"))}
	seed := []step{v(label("A"), eq("n", i64(5)))}
	before, wantSeed := m.memAnswer(q), m.memAnswer(seed)

	pinned, err := query.NewStore(m.store).Match(ctx)
	if err != nil {
		t.Fatalf("Match: %v", err)
	}
	defer pinned.Close()
	pinnedSeed, err := query.NewStore(m.store).Match(ctx)
	if err != nil {
		t.Fatalf("Match: %v", err)
	}
	defer pinnedSeed.Close()

	m.mutate(t)
	got := storeAnswer(t, pinned, q)
	slices.Sort(got)
	if !slices.Equal(got, before) {
		t.Errorf("pinned pattern = %v, want the pre-commit answer %v", got, before)
	}
	gotSeed := storeAnswer(t, pinnedSeed, seed)
	slices.Sort(gotSeed)
	if !slices.Equal(gotSeed, wantSeed) {
		t.Errorf("pinned seed = %v, want the pre-commit answer %v", gotSeed, wantSeed)
	}
	if after, want := m.storeAnswer(t, seed), m.memAnswer(seed); !slices.Equal(after, want) || slices.Equal(after, wantSeed) {
		t.Errorf("new pattern = %v, want the post-commit answer %v (pre-commit %v)", after, want, wantSeed)
	}
}

// customPred is a Predicate the store engine cannot evaluate.
type customPred struct{}

func (customPred) Match(*lpg.Graph[int, int64], graph.NodeID) bool { return true }

// TestStorePattern_Errors proves the latched errors: an unsupported
// predicate, a step after Close, and that a failed pattern yields nothing.
func TestStorePattern_Errors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newQueryModel(t, false)
	se := query.NewStore(m.store)

	p, err := se.Match(ctx)
	if err != nil {
		t.Fatalf("Match: %v", err)
	}
	p.Vertex(ctx, label("A"), customPred{}).Out(ctx).Vertex(ctx, label("B"))
	if !errors.Is(p.Err(), query.ErrUnsupportedPredicate) {
		t.Errorf("Err = %v, want ErrUnsupportedPredicate", p.Err())
	}
	if _, err := p.Collect(ctx); !errors.Is(err, query.ErrUnsupportedPredicate) {
		t.Errorf("Collect err = %v, want ErrUnsupportedPredicate", err)
	}
	if _, err := p.Cardinality(); !errors.Is(err, query.ErrUnsupportedPredicate) {
		t.Errorf("Cardinality err = %v, want ErrUnsupportedPredicate", err)
	}
	if n := len(slices.Collect(p.NodeIDs())); n != 0 {
		t.Errorf("failed pattern yields %d ids", n)
	}
	p.Close()
	p.Close() // idempotent

	p, err = se.Match(ctx)
	if err != nil {
		t.Fatalf("Match: %v", err)
	}
	p.Vertex(ctx, label("A"))
	p.Close()
	p.Vertex(ctx, label("B"))
	if !errors.Is(p.Err(), query.ErrPatternClosed) {
		t.Errorf("Err after Close = %v, want ErrPatternClosed", p.Err())
	}
	if _, err := p.Collect(ctx); !errors.Is(err, query.ErrPatternClosed) {
		t.Errorf("Collect after Close = %v, want ErrPatternClosed", err)
	}

	// An Out before any Vertex yields the empty set, as in the in-memory
	// engine.
	p, err = se.Match(ctx)
	if err != nil {
		t.Fatalf("Match: %v", err)
	}
	defer p.Close()
	if got := storeAnswer(t, p, []step{out}); len(got) != 0 {
		t.Errorf("Out on an empty pattern = %v, want nothing", got)
	}

}
