package parser

import (
	"context"
	"math"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/antlr4-go/antlr/v4"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testlayers"
)

// bracketKinds are the brackets and keywords a prediction reads across, each with its end.
var bracketKinds = [][2]string{
	{"(", ")"},
	{"[", "]"},
	{"[1,", "]"},
	{"a[", "]"},
	{"f(", ")"},
	{"{a:", "}"},
	{"[x IN ", "]"},
	{"CASE WHEN ", " THEN 1 END"},
	{"all(x IN a WHERE ", ")"},
	{"reduce(a=", ",x IN a|a)"},
	{"(a)-[:A]->(b {c:", "})"},
	{"(a)-->({a:", "})"},
	{"[(a)-[:A*1..2 {k:", "}]-(b)|1]"},
	{"EXISTS{(a {b:", "})}"},
	{"COUNT{MATCH (a) WHERE ", "}"},
	{"COLLECT{RETURN ", "}"},
}

// nestedText returns depth random kinds around one another. Most are
// expressions; those that are not cost the parser the same.
func nestedText(r *rand.Rand, kinds [][2]string, depth int) string {
	var begin strings.Builder
	end := ""
	for range depth {
		k := kinds[r.IntN(len(kinds))]
		begin.WriteString(k[0])
		end = k[1] + end
	}
	return begin.String() + "a" + end
}

// treeOf returns what a parser with the tables of c makes of text: its tree, or its error.
func treeOf(c *predictions, text string) string {
	stream, _ := lexNormalized(applyNormalizers(text))
	p, reads := c.newParser(context.Background(), stream, antlr.PredictionModeLL)
	reads.most = math.MaxInt
	errs := &errorListener{stop: true}
	p.RemoveErrorListeners()
	p.AddErrorListener(errs)
	tree, err := recoverParseScript(p)
	reads.done()
	if err != nil {
		return err.Error()
	}
	return antlr.TreesStringTree(tree, nil, p)
}

// unlimited returns tables nothing replaces.
func unlimited() *predictions { return newPredictions(1 << 30) }

// TestPredictionTablesStayBelowTheirLimit reads ever new nestings with small tables: they
// are replaced in time, and what is read does not depend on it.
func TestPredictionTablesStayBelowTheirLimit(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	const most = 1000
	c, all := newPredictions(most), unlimited()
	for range testfw.AtLeast(r, 40) {
		text := "RETURN " + nestedText(r, bracketKinds, 1+r.IntN(16))
		if got, want := treeOf(c, text), treeOf(all, text); got != want {
			t.Fatalf("%s:\n got %s\nwant %s", text, got, want)
		}
		if n := c.states(c.current.Load()); n > most+predictionCount {
			t.Fatalf("%d states, over the limit of %d", n, most)
		}
	}
	if c.resets.Load() == 0 {
		t.Error("the tables were never replaced")
	}
}

// TestPredictionTablesChangeDuringAParse reads one statement that alone passes the limit
// many times.
func TestPredictionTablesChangeDuringAParse(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	const most = 1000
	c := newPredictions(most)
	first := c.current.Load()
	var b strings.Builder
	b.WriteString("RETURN [0")
	for range 60 {
		b.WriteString("," + nestedText(r, bracketKinds[:7], 12))
	}
	b.WriteString("]")
	if got, want := treeOf(c, b.String()), treeOf(unlimited(), b.String()); got != want {
		t.Error("the tree depends on the tables")
	}
	if n := c.resets.Load(); n < 2 {
		t.Errorf("the tables were replaced %d times", n)
	}
	if n := c.states(first); n > most+predictionCount {
		t.Errorf("the first tables grew to %d states, over the limit of %d", n, most)
	}
}

// TestPredictionTablesAreShared reads the same texts from many goroutines while the tables
// are replaced under them.
func TestPredictionTablesAreShared(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	const most, goroutines = 800, 8
	texts := make([]string, testfw.AtLeast(r, 40))
	want := make([]string, len(texts))
	all := unlimited()
	for i := range texts {
		texts[i] = "RETURN " + nestedText(r, bracketKinds, 1+r.IntN(14))
		want[i] = treeOf(all, texts[i])
	}
	c := newPredictions(most)
	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range texts {
				at := (i + g*5) % len(texts)
				if got := treeOf(c, texts[at]); got != want[at] {
					t.Errorf("%s:\n got %s\nwant %s", texts[at], got, want[at])
				}
			}
		}()
	}
	wg.Wait()
	if c.resets.Load() == 0 {
		t.Error("the tables were never replaced")
	}
	// The parses that run while new tables are made go on with the old ones.
	if n := c.states(c.current.Load()); n > 2*most+goroutines*predictionCount {
		t.Errorf("%d states at the end, with a limit of %d", n, most)
	}
}

// TestPredictionStateBytes measures states of a few random mixes of nestings against what
// one counts.
func TestPredictionStateBytes(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for range testfw.AtLeast(r, 3) {
		c := unlimited()
		before := liveHeap()
		kinds := make([][2]string, 2+r.IntN(3))
		for i := range kinds {
			kinds[i] = bracketKinds[r.IntN(len(bracketKinds))]
		}
		for range 100 {
			treeOf(c, "RETURN "+nestedText(r, kinds, 2+r.IntN(12)))
			if c.states(c.current.Load()) > 1500 {
				break
			}
		}
		states := c.states(c.current.Load())
		if each := (liveHeap() - before) / int64(max(states, 1)); each > predictionStateBytes {
			t.Errorf("%q: %d states of %d bytes, counted as %d", kinds, states, each, predictionStateBytes)
		}
	}
}

// TestPredictionTablesAreWarm pins that new tables know what ordinary statements need.
func TestPredictionTablesAreWarm(t *testing.T) {
	testfw.Begin(t)
	for _, text := range warmStatements {
		if _, err := Parse(text); err != nil {
			t.Errorf("%s: %v", text, err)
		}
	}
	added := func(warm bool) int {
		c := newPredictions(maxPredictionStates)
		if warm {
			c.warm(c.current.Load())
		}
		before := c.states(c.current.Load())
		for _, s := range loadCorpus(t) {
			treeOf(c, s.Text)
		}
		return c.states(c.current.Load()) - before
	}
	cold, warm := added(false), added(true)
	t.Logf("the corpus adds %d states to empty tables and %d to warm ones", cold, warm)
	if warm > cold/3 {
		t.Errorf("the corpus adds %d states to empty tables and still %d to warm ones", cold, warm)
	}
}

// TestRuntimeHasTheStateLock fails when a version of the ANTLR runtime has no lock where
// stateLock looks for it. The tables are then replaced by the number of operations, far
// too often: find the lock that guards DFA.Put in the new version.
func TestRuntimeHasTheStateLock(t *testing.T) {
	testfw.Begin(t)
	if stateLock(sharedPredictions().atn) == nil {
		t.Fatal("antlr.ATN has no field stateMu of type antlr.RWMutex")
	}
}

// TestPredictionTablesWithoutTheLock pins that a runtime without the lock still has its
// tables replaced.
func TestPredictionTablesWithoutTheLock(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	c := newPredictions(1000)
	c.lock = nil
	for c.resets.Load() == 0 {
		treeOf(c, "RETURN "+nestedText(r, bracketKinds, 8))
		if c.current.Load().ops.Load() > 1000+100*predictionCount {
			t.Fatal("the tables are never replaced")
		}
	}
}

// predictionGauges keeps the metrics of the tables.
type predictionGauges struct {
	mu     sync.Mutex
	gauges map[string]float64
	resets uint64
}

func (g *predictionGauges) SetGauge(name string, v float64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.gauges[name] = v
}

func (g *predictionGauges) IncCounter(name string, n uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if name == metricPredictionResets {
		g.resets += n
	}
}

func (g *predictionGauges) ObserveLatency(string, time.Duration) {}

// TestPredictionMetrics pins what a host sees of the tables.
func TestPredictionMetrics(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	seen := &predictionGauges{gauges: map[string]float64{}}
	metrics.SetBackend(seen)
	defer metrics.SetBackend(nil)
	c := newPredictions(700)
	for c.resets.Load() < 2 {
		treeOf(c, "RETURN "+nestedText(r, bracketKinds, 10))
	}
	seen.mu.Lock()
	defer seen.mu.Unlock()
	if seen.resets < 2 {
		t.Errorf("%s = %d, want at least 2", metricPredictionResets, seen.resets)
	}
	if got := seen.gauges[metricPredictionCapacity]; got != 700*predictionStateBytes {
		t.Errorf("%s = %v", metricPredictionCapacity, got)
	}
	if got := seen.gauges[metricPredictionBytes]; got <= 0 {
		t.Errorf("%s = %v", metricPredictionBytes, got)
	}
}

// TestParserMemoryIsBounded reads statements with 60 random nestings, which left 2.3 MB
// each in the process, by the public way.
func TestParserMemoryIsBounded(t *testing.T) {
	testlayers.RequireSoak(t)
	env := testfw.Begin(t)
	r := env.Rand()
	_, _ = Parse("RETURN 1")
	before := liveHeap()
	for range 150 {
		_, _ = Parse("RETURN " + nestedText(r, bracketKinds[:7], 60))
	}
	if grown := liveHeap() - before; grown > maxPredictionBytes {
		t.Errorf("the parser keeps %d MiB, over its limit of %d MiB", grown>>20, maxPredictionBytes>>20)
	}
}
