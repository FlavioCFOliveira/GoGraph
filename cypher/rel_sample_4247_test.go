package cypher

// rel_sample_4247_test.go — the sample of a relationship type that a planning takes for itself
// (rmp #4247).
//
// Layer: short.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestRelSample_Layouts: whatever ids the relationships of a type have, a sample tells the share of
// each label among them, of those created first and of those created last, and reads few.
func TestRelSample_Layouts(t *testing.T) {
	testfw.Begin(t)
	// Of the type T, the first half starts at an :Old node and the second at a :Late one.
	old := func(n int) string {
		return fmt.Sprintf("UNWIND range(1, %d) AS i CREATE (:Old)-[:T]->(:End)", n)
	}
	late := func(n int) string {
		return fmt.Sprintf("UNWIND range(1, %d) AS i CREATE (:Late)-[:T]->(:End)", n)
	}
	other := func(n int) string {
		return fmt.Sprintf("UNWIND range(1, %d) AS i CREATE (:O)-[:X]->(:O)", n)
	}
	mixed := func(label string, n int) string { // one in 21 is a T
		return fmt.Sprintf("UNWIND range(1, %d) AS i CREATE (:%s)-[:T]->(:End)", n, label) + strings.Repeat(", (:O)-[:X]->(:O)", 20)
	}
	for _, c := range []struct {
		name      string
		seed      []string
		old, late int
		exact     bool
	}{
		{"few", []string{other(500), old(40), other(500), late(60)}, 40, 60, true},
		{"alone", []string{old(1500), late(1500)}, 1500, 1500, false},
		{"together, and one far off", []string{other(6000), old(300), late(300), other(12000), late(1)}, 300, 301, false},
		{"in two places", []string{old(400), other(16000), late(400)}, 400, 400, false},
		{"among others", []string{mixed("Old", 250), mixed("Late", 250)}, 250, 250, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			testfw.Begin(t)
			e := NewEngine(lpgtest.StringFloat64(t))
			for _, q := range c.seed {
				runWrite(t, e, q)
			}
			src := resolver4247(t, e)
			for _, d := range []struct {
				label string
				dir   count.Direction
				want  int
			}{{"Old", count.Out, c.old}, {"Late", count.Out, c.late}, {"End", count.In, c.old + c.late}, {"End", count.Out, 0}, {"Old", count.In, 0}} {
				got := degreeCardinalityEstimate(src, d.label, "T", d.dir)
				if got.source != estSample || !near4247(got, d.want) || c.exact != (got.low == got.high) {
					t.Errorf("D(%s, T, %v) = %+v, want about %d of a sample, exact %v", d.label, d.dir, got, d.want, c.exact)
				}
			}
			x := e.relSamples.get(relType4247(t, e, "T"))
			if n := e.relSamples.drawn.Load(); n != 1 || x == nil {
				t.Fatalf("%d samples for one type, want one", n)
			}
			if x.share.sampled > relSampleMost || !c.exact && x.share.effective < 2*relShareMin {
				t.Errorf("%+v: a sample of the wrong size", x.share)
			}
		})
	}
}

// TestRelSample_OnlyForAChoice: a statement without a pattern that can be walked from either end takes
// no sample. One with such a pattern takes one, and the statements after it the same one, until the
// counts drift.
func TestRelSample_OnlyForAChoice(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(seedHubGraph(t))
	runWrite(t, e, "CREATE INDEX FOR (l:Leaf) ON (l.i)")
	for _, q := range []string{
		"MATCH (l:Leaf {i: 7}) RETURN l.i AS i",
		"MATCH (l:Leaf {i: 1})-[:R]->(x) RETURN count(x) AS n",
		"MATCH (l:Leaf) RETURN count(l) AS n",
		"MATCH ()-[r:R]->() RETURN count(r) AS n",
	} {
		drainRows(t, e, q)
	}
	runWrite(t, e, "MATCH (l:Leaf {i: 2}) SET l.k = 1")
	runWrite(t, e, "CREATE (:Leaf {i: 51})")
	if n := e.relSamples.drawn.Load(); n != 0 {
		t.Fatalf("%d samples, and no statement had a choice", n)
	}
	const q = "MATCH (a:Hub)<-[:R]-(b:Leaf) RETURN b.i AS i"
	swaps := func(times int) (n int) {
		for range times {
			before := anchorSwapBuildCount.Load()
			if rows := drainRows(t, e, q); len(rows) != 1 {
				t.Fatalf("%v, want one row", rows)
			}
			if anchorSwapBuildCount.Load() > before {
				n++
			}
		}
		return n
	}
	if n := swaps(5); n != 5 {
		t.Errorf("the pattern was turned round %d times of 5", n)
	}
	runWrite(t, e, "MATCH (h:Hub) UNWIND range(1, 50) AS i CREATE (:Other)-[:R]->(h)") // 3 in 100
	if n := swaps(5); n != 5 {
		t.Errorf("after a small change the pattern was turned round %d times of 5", n)
	}
	if n := e.relSamples.drawn.Load(); n != 1 {
		t.Errorf("%d samples while the counts did not drift, want one", n)
	}
	runWrite(t, e, "MATCH (h:Hub) UNWIND range(1, 400) AS i CREATE (:Other)-[:R]->(h)")
	if n := swaps(5); n != 5 {
		t.Errorf("after a large change the pattern was turned round %d times of 5", n)
	}
	if n := e.relSamples.drawn.Load(); n != 2 {
		t.Errorf("%d samples after the counts drifted once, want two", n)
	}
	if err := e.RefreshStatistics(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := degreeCardinalityEstimate(resolver4247(t, e), "Hub", "R", count.In); got.source != estStats {
		t.Errorf("%+v after a refresh, want its statistics", got)
	}
}

// TestRelSample_OldSnapshot: statements at an old snapshot and at the newest one take turns, and only
// the newest state asks for samples: they do not replace each other's.
func TestRelSample_OldSnapshot(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	runWrite(t, e, "UNWIND range(1, 200) AS i CREATE (:A)-[:T]->(:B)")
	old := resolver4247(t, e)
	if got := degreeCardinalityEstimate(old, "A", "T", count.Out); got.source != estSample {
		t.Fatalf("%+v, want a sample", got)
	}
	runWrite(t, e, "UNWIND range(1, 200) AS i CREATE (:A)-[:T]->(:B)")
	now := resolver4247(t, e)
	for range 4 {
		if got := degreeCardinalityEstimate(now, "A", "T", count.Out); got.source != estSample || !near4247(got, 400) {
			t.Errorf("now %+v, want about 400", got)
		}
		if got := degreeCardinalityEstimate(old, "A", "T", count.Out); got.source != estFallback {
			t.Errorf("before %+v, want none: the sample is of twice as many", got)
		}
	}
	if n := e.relSamples.drawn.Load(); n != 2 {
		t.Errorf("%d samples, want two", n)
	}
}

// heldCtx is a context whose Err waits, once a draw of r is registered, for release and then gives end.
type heldCtx struct {
	context.Context //nolint:containedctx // the type is a context: it wraps its parent to override Err
	r               *relSampler
	once            sync.Once
	entered         chan struct{}
	release         chan struct{}
	end             error
}

func (c *heldCtx) Err() error {
	c.r.mu.Lock()
	drawing := len(c.r.taking) > 0
	c.r.mu.Unlock()
	if !drawing {
		return nil
	}
	c.once.Do(func() { close(c.entered) })
	<-c.release
	return c.end
}

// waitingCtx is a context that tells when somebody waits for its end.
type waitingCtx struct {
	context.Context //nolint:containedctx // the type is a context: it wraps its parent to override Done
	once            sync.Once
	waits           *sync.WaitGroup
}

func (c *waitingCtx) Done() <-chan struct{} {
	c.once.Do(c.waits.Done)
	return c.Context.Done()
}

// TestRelSample_Concurrent: plannings that need a sample of one type at one time take one. When the one
// that draws is cancelled, it leaves nothing and the others get theirs; one that waits can be cancelled.
func TestRelSample_Concurrent(t *testing.T) {
	testfw.Begin(t)
	for _, end := range []error{nil, context.Canceled} {
		t.Run(fmt.Sprintf("end=%v", end), func(t *testing.T) {
			testfw.Begin(t)
			g := lpgtest.StringFloat64(t)
			e := NewEngine(g)
			runWrite(t, e, "UNWIND range(1, 1000) AS i CREATE (:A)-[:T]->(:B)")
			pg := pagedGraphOf(g)
			label, ok, err := pg.Tokens().Lookup(t.Context(), record.TokenLabel, "A")
			if err != nil || !ok {
				t.Fatalf("label A: %v, %v", ok, err)
			}
			k := relEndKey{label: label, relType: relType4247(t, e, "T"), dir: count.Out}
			type answer struct {
				est relEstimate
				ok  bool
				err error
			}
			ask := func(ctx context.Context) (a answer) {
				x, err := e.relSamples.take(ctx, pg, k.relType, 1000, []labelNodes{{k.label, 1000}}, roughly)
				if a.err = err; x != nil {
					a.est, a.ok = x.estimate(k, 1000)
				}
				return a
			}
			held := &heldCtx{Context: t.Context(), r: &e.relSamples, entered: make(chan struct{}), release: make(chan struct{}), end: end}
			first := make(chan answer, 1)
			go func() { first <- ask(held) }()
			<-held.entered

			ended, cancel := context.WithCancel(t.Context())
			cancel()
			if a := ask(ended); !errors.Is(a.err, context.Canceled) {
				t.Errorf("a cancelled planning waited and got %+v", a)
			}
			const others = 6
			var waits, done sync.WaitGroup
			waits.Add(others)
			answers := make([]answer, others)
			for i := range answers {
				done.Go(func() { answers[i] = ask(&waitingCtx{Context: t.Context(), waits: &waits}) })
			}
			waits.Wait()
			if n := e.relSamples.drawn.Load(); n != 0 || e.relSamples.get(k.relType) != nil {
				t.Errorf("%d samples while the first is held", n)
			}
			close(held.release)
			done.Wait()
			a := <-first
			if !errors.Is(a.err, end) || a.ok != (end == nil) {
				t.Errorf("the first got %+v, want the error %v", a, end)
			}
			for _, a := range answers {
				if a.err != nil || !a.ok || !near4247(a.est, 1000) {
					t.Errorf("one that waited got %+v, want about 1000", a)
				}
			}
			switch n := e.relSamples.drawn.Load(); {
			case end == nil && (n != 1 || slices.ContainsFunc(answers, func(b answer) bool { return b.est != a.est })):
				t.Errorf("%d samples for plannings at one time, want one and one answer: %+v", n, answers)
			case n == 0 || n > others:
				t.Errorf("%d samples after a cancelled one", n)
			}
			e.relSamples.mu.Lock()
			defer e.relSamples.mu.Unlock()
			if len(e.relSamples.taking) != 0 {
				t.Error("a draw is still registered")
			}
		})
	}
}

// TestRelSample_ManyLabels: nodes with more labels than a sample may hold give no estimate, and the
// type is not drawn again for each statement.
func TestRelSample_ManyLabels(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	var many strings.Builder
	for i := range relSampleLabels / 8 {
		fmt.Fprintf(&many, ":L%04d", i)
	}
	for i := range 12 { // twelve sets, each with one label of its own
		runWrite(t, e, fmt.Sprintf("CREATE (%s:Own%d)-[:T]->(:B)", many.String(), i))
	}
	for range 3 {
		if got := degreeCardinalityEstimate(resolver4247(t, e), "L0000", "T", count.Out); got.source != estFallback {
			t.Errorf("%+v, want estFallback", got)
		}
	}
	if n := e.relSamples.drawn.Load(); n != 1 {
		t.Errorf("%d samples, want one", n)
	}
}

// BenchmarkRelSample draws a sample of a type with every page in the cache.
func BenchmarkRelSample(b *testing.B) {
	for _, c := range []struct{ name, seed string }{
		{"dense", "UNWIND range(1, 50000) AS i CREATE (:A)-[:T]->(:B)"},
		{"sparse", "UNWIND range(1, 2500) AS i CREATE (:A)-[:T]->(:B)" + strings.Repeat(", (:O)-[:X]->(:O)", 20)},
	} {
		b.Run(c.name, func(b *testing.B) {
			g := benchAnchorGraph(b, c.seed)
			pg := pagedGraphOf(g)
			relType, ok, err := pg.Tokens().Lookup(b.Context(), record.TokenRelType, "T")
			if err != nil || !ok {
				b.Fatal(ok, err)
			}
			snap := g.BeginRead()
			defer g.EndRead(snap)
			b.ReportAllocs()
			for b.Loop() {
				if x, err := drawRelSample(b.Context(), pg, relType, mvcc.Snapshot{StartTS: snap.StartTS()}, relSampleFirst, nil); err != nil || !x.known {
					b.Fatal(x, err)
				}
			}
		})
	}
}

// degreeCardinalityEstimate returns D(label, relType, dir) at the snapshot src reads
// ([relTypeCount.at]), from a full sample when it comes from one.
func degreeCardinalityEstimate(src any, label, relType string, dir count.Direction) relEstimate {
	t := countRelType(src, relType)
	return t.at(relEnd{label: label, dir: dir}, func(*relSample) bool { return false })
}

// TestRelSample_AsLargeAsNeeded: a decision draws no more relationships than answer it, none where the counts do, and
// one that the kept sample leaves open draws a larger sample, until it is full.
func TestRelSample_AsLargeAsNeeded(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	// Of 4000 relationships, one in four starts at a :Quarter, all at an :All.
	runWrite(t, e, "UNWIND range(1, 1000) AS i CREATE (:All:Quarter)-[:T]->(:End), (:All)-[:T]->(:End), (:All)-[:T]->(:End), (:All)-[:T]->(:End)")
	src := resolver4247(t, e)
	rels := countRelType(src, "T")
	exact := func(label string) relEnd {
		n := labelCardinalityEstimate(src, label)
		return relEnd{label: label, nodes: &n, dir: count.Out}
	}
	// more reports whether a has more than factor times the relationships of b.
	more := func(factor float64) func(a, b float64) bool {
		return func(a, b float64) bool { return a > factor*b }
	}
	size := func() float64 {
		if x := e.relSamples.get(rels.relType); x != nil {
			return float64(x.share.sampled)
		}
		return 0
	}
	if rels.decide(exact("All"), exact("Quarter"), func(a, _ float64) bool { return a > 1e6 }) || size() != 0 {
		t.Errorf("a question that the counts answer took a sample of %v", size())
	}
	if rels.decide(exact("Quarter"), exact("All"), more(1)) || size() < relSampleFirst || size() > 2*relSampleFirst {
		t.Errorf("a clear question took a sample of %v, want about %d", size(), relSampleFirst)
	}
	first := size()
	if got := rels.decide(exact("All"), exact("Quarter"), more(2)); !got || size() <= first {
		t.Errorf("a closer question: %v from a sample of %v, the first one had %v", got, size(), first)
	}
	rels.decide(exact("All"), exact("Quarter"), more(4))
	if size() < relSampleSize {
		t.Errorf("a question that no sample answers was asked of %v", size())
	}
	n := e.relSamples.drawn.Load()
	for range 5 {
		rels.decide(exact("All"), exact("Quarter"), more(4))
		rels.decide(exact("Quarter"), exact("All"), more(1))
	}
	if again := e.relSamples.drawn.Load(); again != n || n > 5 {
		t.Errorf("%d samples, and %d after the same questions", n, again)
	}
}

// TestRelTypeInSlot: the type that a draw reads from the slot alone is that of the relationship at every snapshot
// that sees it, while relationships are deleted and their ids are given to others.
func TestRelTypeInSlot(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	g := lpgtest.StringFloat64(t)
	e := NewEngine(g)
	pg := pagedGraphOf(g)
	k := pg.Kernel()
	rc := k.RelCursor()
	defer rc.Close()
	seen, unseen := 0, 0
	check := func(when string, s mvcc.Snapshot) {
		t.Helper()
		for id := uint64(1); id < pg.Components().RelIDs.HighWater(); id++ {
			found, err := rc.Single(t.Context(), s, id)
			if err != nil {
				t.Fatal(err)
			}
			got, err := k.RelTypeInSlot(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			if !found {
				unseen++
				continue
			}
			seen++
			if got != rc.Type() {
				t.Fatalf("%s: relationship %d has the type %d, its slot %d", when, id, rc.Type(), got)
			}
		}
	}
	for i := range 12 {
		runWrite(t, e, fmt.Sprintf("UNWIND range(1, 40) AS i CREATE (:A)-[:T%d {p: i}]->(:B)", r.IntN(3)))
		snap := g.BeginRead()
		old := mvcc.Snapshot{StartTS: snap.StartTS()}
		runWrite(t, e, fmt.Sprintf("MATCH ()-[r:T%d]->() WITH r LIMIT 30 DELETE r", r.IntN(3)))
		check(fmt.Sprintf("round %d, before the delete", i), old)
		g.EndRead(snap)
		snap = g.BeginRead()
		check(fmt.Sprintf("round %d", i), mvcc.Snapshot{StartTS: snap.StartTS()})
		g.EndRead(snap)
	}
	if seen == 0 || unseen == 0 {
		t.Errorf("%d relationships seen and %d not: the comparison proves nothing", seen, unseen)
	}
}
