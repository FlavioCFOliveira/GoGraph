package cypher

// merge_search_4232_test.go — the match phase of MERGE reads each candidate once and makes no
// object for one that does not match, and it finds the nodes that the search which asks for
// labels and properties one by one finds (rmp #4232).
//
// Layer: short.

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// plainMutator4232 hides every optional method of a mutator, so that the search asks for the
// labels and the properties of each node.
type plainMutator4232 struct{ exec.GraphMutator }

// mergeSearch4232 returns the search of the pattern (:labels {props}) through m.
func mergeSearch4232(t *testing.T, m exec.GraphMutator, prober exec.MergeIndexProber, labels []string, props map[string]expr.Value) exec.MergeSearchFn {
	t.Helper()
	ml := &ast.MapLiteral{}
	for k := range props {
		ml.Keys, ml.Values = append(ml.Keys, k), append(ml.Values, &ast.Parameter{Name: k})
	}
	fn, err := exec.NewMergeSearchFnWithProbe(labels, ml, props, m, nil, prober)
	if err != nil {
		t.Fatal(err)
	}
	return fn
}

var values4232 = []expr.Value{
	expr.IntegerValue(1), expr.FloatValue(1), expr.IntegerValue(2), expr.FloatValue(2.5), expr.FloatValue(math.NaN()),
	expr.FloatValue(math.Copysign(0, -1)), expr.IntegerValue(0), expr.IntegerValue(1 << 53), expr.IntegerValue(1<<53 + 1), expr.FloatValue(1 << 53),
	expr.StringValue(""), expr.StringValue("1"), expr.StringValue("a"), expr.StringValue(strings.Repeat("long", 600)), expr.StringValue(strings.Repeat("long", 600) + "x"),
	expr.BoolValue(true), expr.BoolValue(false), expr.NewDate(2020, 1, 1), expr.NewDate(2020, 1, 2),
	expr.NewDateTime(2020, 1, 1, 12, 0, 0, 0, time.UTC), expr.NewDateTime(2020, 1, 1, 13, 0, 0, 0, time.FixedZone("", 3600)),
	expr.NewLocalDateTime(2020, 1, 1, 0, 0, 0, 0), expr.NewDuration(0, 1, 0, 0), expr.NewDuration(0, 0, 86400, 0),
	expr.ListValue{expr.IntegerValue(1), expr.IntegerValue(2)}, expr.ListValue{expr.FloatValue(1), expr.IntegerValue(2)}, expr.ListValue{expr.StringValue("a")},
	expr.PointValue{SRID: 7203, X: 1, Y: 2},
}

// TestMergeFindsTheSameNodes_4232 compares the two searches in a transaction that has written,
// beside another that has written too and is still open. Half of the patterns have an index.
func TestMergeFindsTheSameNodes_4232(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	e := NewEngine(lpgtest.StringFloat64(t))
	if err := f1Exec(e, "CREATE INDEX FOR (n:A) ON (n.p)"); err != nil {
		t.Fatal(err)
	}
	many := make([]string, 80) // more than a record holds in place
	for i := range many {
		many[i] = fmt.Sprintf("M%02d", i)
	}
	node := func(r *rand.Rand) (labels []string, props []exec.PropEntry) {
		for _, l := range []string{"A", "B", "C"} {
			if r.IntN(2) == 0 {
				labels = append(labels, l)
			}
		}
		if r.IntN(10) == 0 {
			labels = append(labels, many...)
		}
		for _, k := range []string{"p", "q", "z"} {
			if r.IntN(3) > 0 {
				v, ok := exprValueToLPGProp(values4232[r.IntN(len(values4232))])
				if !ok {
					t.Fatal("not a property value")
				}
				props = append(props, exec.PropEntry{Key: k, Value: v})
			}
		}
		return labels, props
	}
	const nodes = 400
	write := func(a *pagedMutatorAdapter, name string, n int) []string {
		t.Helper()
		keys := make([]string, n)
		for i := range keys {
			keys[i] = fmt.Sprintf("%s-%d", name, i)
			labels, props := node(r)
			if _, err := a.AddNodeWith(keys[i], labels, props); err != nil {
				t.Fatal(err)
			}
		}
		return keys
	}
	old, tx := openMutator3599(t, e)
	keys := write(old, "old", nodes)
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}

	mine, _ := openMutator3599(t, e)
	other, _ := openMutator3599(t, e)
	// Each transaction changes nodes of its own half; what it does not see must not be found.
	change := func(a *pagedMutatorAdapter, keys []string) {
		t.Helper()
		for _, k := range keys {
			var err error
			switch r.IntN(6) {
			case 0:
				a.RemoveNode(k)
			case 1:
				err = a.SetNodeLabel(k, "A")
			case 2:
				err = a.RemoveNodeLabel(k, "A")
			case 3:
				v, _ := exprValueToLPGProp(values4232[r.IntN(len(values4232))])
				err = a.SetNodeProperty(k, "p", v)
			case 4:
				err = a.DelNodeProperty(k, "p")
			}
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	change(mine, keys[:nodes/2])
	change(other, keys[nodes/2:])
	write(mine, "mine", 40)
	write(other, "other", 40)

	found := 0
	for i := range testfw.AtLeast(r, 200) {
		var labels []string
		for _, l := range []string{"A", "B", "C", "A", many[79], "None"} {
			if r.IntN(4) == 0 {
				labels = append(labels, l)
			}
		}
		props := map[string]expr.Value{}
		for _, k := range []string{"p", "q", "z", "none"} {
			if n := r.IntN(6); n < 2 && k != "none" || n == 0 {
				props[k] = values4232[r.IntN(len(values4232))]
			}
		}
		want, err := mergeSearch4232(t, plainMutator4232{mine}, nil, labels, props)(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for name, prober := range map[string]exec.MergeIndexProber{"scan": nil, "seek": pagedMergeProber{ps: &mine.src}} {
			got, err := mergeSearch4232(t, mine, prober, labels, props)(t.Context())
			if err != nil || !slices.EqualFunc(got, want, func(a, b exec.Row) bool { return slices.Equal(a, b) }) {
				t.Fatalf("%d, %s, %v %v: %v (%v), want %v", i, name, labels, props, got, err, want)
			}
		}
		found += len(want)
		// A write between two searches must be seen by the second.
		if r.IntN(10) == 0 {
			write(mine, fmt.Sprintf("mine-%d", i), 1)
		}
	}
	if found < 100 {
		t.Errorf("%d nodes found: the test shows little", found)
	}
	if err := mine.statementErr(nil); err != nil {
		t.Error(err)
	}
}

// TestMergeReadsACandidateOnce_4232 measures the search over n and over 2n nodes that do not
// match. The difference is the work for n candidates: no object, and the page lookups of one read
// for each, which a scan that hands on whole nodes needs too.
func TestMergeReadsACandidateOnce_4232(t *testing.T) {
	testfw.Begin(t)
	const n = 1000
	e := NewEngine(lpgtest.StringFloat64(t))
	for i, q := range []string{
		"CREATE INDEX FOR (n:Seek) ON (n.k)",
		fmt.Sprintf("UNWIND range(1, %d) AS i CREATE (:One:L1 {a: 1, b: 'text', c: 2.5, k: 7})", n),
		fmt.Sprintf("UNWIND range(1, %d) AS i CREATE (:Two:L2 {a: 1, b: 'text', c: 2.5, k: 7})", 2*n),
		fmt.Sprintf("UNWIND range(1, %d) AS i CREATE (:Seek {a: 1, b: 'text', c: 2.5, k: 7})", n),
		fmt.Sprintf("UNWIND range(1, %d) AS i CREATE (:Seek {a: 1, b: 'text', c: 2.5, k: 8})", 2*n),
	} {
		if err := f1Exec(e, q); err != nil {
			t.Fatalf("%d: %v", i, err)
		}
	}
	a, _ := openMutator3599(t, e)
	pager := a.pg.Components().Pager
	lookups := func(f func()) uint64 {
		least := uint64(math.MaxUint64) // other goroutines of the store may read too
		for range 5 {
			before := pager.Stats()
			f()
			after := pager.Stats()
			least = min(least, after.Hits+after.Faults-before.Hits-before.Faults)
		}
		return least
	}
	for _, tc := range []struct {
		name        string
		small, big  []string
		props       map[string]expr.Value // one that differs, last by its key
		smallK      expr.Value            // for the seek
		bigK        expr.Value
		withIndexes bool
	}{
		{name: "one label, one property", small: []string{"One"}, big: []string{"Two"}, props: map[string]expr.Value{"a": expr.IntegerValue(3)}},
		{name: "two labels, three properties", small: []string{"One", "L1"}, big: []string{"Two", "L2"},
			props: map[string]expr.Value{"a": expr.FloatValue(1), "b": expr.StringValue("text"), "c": expr.FloatValue(2)}},
		{name: "an index", small: []string{"Seek"}, big: []string{"Seek"}, withIndexes: true,
			props: map[string]expr.Value{"b": expr.StringValue("other")}, smallK: expr.IntegerValue(7), bigK: expr.IntegerValue(8)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var prober exec.MergeIndexProber
			if tc.withIndexes {
				prober = pagedMergeProber{ps: &a.src}
			}
			run := func(labels []string, k expr.Value) func() {
				props := map[string]expr.Value{}
				for key, v := range tc.props {
					props[key] = v
				}
				if k != nil {
					props["k"] = k
				}
				fn := mergeSearch4232(t, a, prober, labels, props)
				return func() {
					if rows, err := fn(context.Background()); err != nil || len(rows) != 0 {
						t.Fatalf("%d rows (%v), want none", len(rows), err)
					}
				}
			}
			small, big := run(tc.small, tc.smallK), run(tc.big, tc.bigK)
			if few, many := testing.AllocsPerRun(5, small), testing.AllocsPerRun(5, big); many > few+n/100 {
				t.Errorf("%v objects for %d candidates and %v for %d: an object for each", few, n, many, 2*n)
			}
			few, many := lookups(small), lookups(big)
			if got := float64(many-few) / n; got > 1.5 {
				t.Errorf("%.2f page lookups for each candidate, want one read", got)
			}
			if many < few+n/2 {
				t.Errorf("%d and %d page lookups: the candidates were not read", few, many)
			}
		})
	}
}
