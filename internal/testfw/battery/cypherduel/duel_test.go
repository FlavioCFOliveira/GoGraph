package cypherduel_test

import (
	"cmp"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// Workload.
const (
	smallShort = 500 // statements over small graphs
	smallSoak  = 40_000
	wideShort  = 60 // statements over a wide graph
	wideSoak   = 4_000
	bulkShort  = 6 // statements over long strings
	bulkSoak   = 1_000
	perBulk    = 100
	perSmall   = 40 // statements for each graph
	perWide    = 1_000
	smallRound = 1_500 // statements for each set of stores
	// nodesShort and nodesSoak are the nodes of a wide graph; a worker of a parallel scan
	// takes 1,024 at a time.
	nodesShort = 2_500
	nodesSoak  = 12_000
	// maxText bounds the text of a statement: a longer one adds time and no new shape.
	maxText = 1_500
	// maxFindings ends a run that has found so many different differences, maxCampaign one
	// that GOGRAPH_DUEL_TIME asked for.
	maxFindings = 8
	maxCampaign = 100
	// orders are the orders of rows a statement is evaluated in; when their answers differ,
	// the language does not define one. rareOrders are tried when the engine differs.
	orders     = 6
	rareOrders = 2_000
	// minWithRows is the least percentage of statements that return a row.
	minWithRows = 30
	readers     = 6
)

// gates are the defects that are known and open: the task, and what shows that a difference
// is that defect. Remove a line when its fix is merged. GOGRAPH_TEST_AWAITSFIX=1 reports them.
var gates = []struct {
	task string
	is   func(st *statement, got string) bool
}{}

// duel compares engines with the reference.
type duel struct {
	t     *testing.T
	r     *rand.Rand
	bases []*base
	sides []*side
	g     *graph
	wide  bool
	bulk  bool
	end   int    // the number of statements compared after this round
	left  string // the graph that the last statement asked by differs left; empty for none

	*counts
}

// counts is what the rounds of one test have in common.
type counts struct {
	compared, withRows, writes, refused, limited, rare, gated int

	dropped map[string]int
	found   map[string]bool // the forms of the differences reported so far
}

func newDuel(t *testing.T, env *testfw.Env, wide, bulk bool) *duel {
	t.Helper()
	d := &duel{t: t, r: env.Rand(), wide: wide, bulk: bulk}
	d.bases, d.sides = newSides(t, env, bulk)
	if wide && !bulk { // nothing is written
		d.sides = d.sides[:len(d.sides)-1]
	}
	return d
}

// drawGraph draws a graph and gives it to every store.
func (d *duel) drawGraph() {
	r := d.r
	g := &graph{wide: d.wide}
	nodes, rels := r.IntN(8), r.IntN(10)
	if d.wide {
		nodes, rels = nodesShort, 150
		if testfw.Layer() >= testfw.Soak {
			nodes = nodesSoak
		}
	}
	if d.bulk {
		nodes = 2_000
		if testfw.Layer() >= testfw.Soak {
			nodes += r.IntN(3_500)
		}
	}
	if nodes == 0 {
		rels = 0
	}
	maybe := func(v any) any {
		if r.IntN(4) == 0 {
			return nil
		}
		return v
	}
	props := func(i int) map[string]any {
		p := map[string]any{"i": int64(i), "v": maybe(int64(r.IntN(4))), "w": maybe(int64(r.IntN(4))), "s": maybe(testfw.Pick(r, []string{"a", "b", "ab", ""})), "d": maybe(date(r.IntN(4)))}
		if r.IntN(3) == 0 {
			l := make([]any, 0, 2)
			for j := range r.IntN(3) {
				l = append(l, int64(j))
			}
			p["l"] = l
		}
		return p
	}
	for i := range nodes {
		var ls []string
		for _, l := range labels {
			if r.IntN(5) < 2 {
				ls = append(ls, l)
			}
		}
		p := props(i)
		p[uniqueKey] = maybe(int64(i))
		if d.bulk {
			delete(p, uniqueKey) // a statement writes labels to many nodes
			p["s"] = maybe(strings.Repeat(string(rune('a'+r.IntN(26))), testfw.Pick(r, []int{0, 1, 200, 200, 1_000, 3_000, 5_000})) + testfw.Pick(r, []string{"", strconv.Itoa(i)}))
			if r.IntN(200) == 0 {
				p["s"] = strings.Repeat(strconv.Itoa(i%10), 150_000)
			}
		}
		g.addNode(ls, p)
	}
	for i := range rels {
		g.addRel(g.ns[r.IntN(nodes)], testfw.Pick(r, types), g.ns[r.IntN(nodes)], props(1_000_000+i))
	}
	d.g = g
	for _, b := range d.bases {
		if err := b.load(g); err != nil {
			d.t.Fatal(err)
		}
	}
}

func (d *duel) limit() int {
	if d.wide {
		return 3_000_000
	}
	return 200_000
}

// evaluate gives the answer of the reference with the rows in one order, or why it has none.
func (d *duel) evaluate(st *statement, g *graph, mode int) (a answer, why string) {
	defer func() {
		if p := recover(); p != nil {
			u, ok := p.(undecided)
			if !ok {
				panic(fmt.Sprintf("%v\n%s", p, st.s))
			}
			why = u.why
		}
	}()
	t := &run{g: g.clone(), mode: mode, rnd: rand.New(rand.NewPCG(uint64(mode), 0)), limit: d.limit(), params: row{"p": int64(2)}} //nolint:gosec // the order of rows, no secret
	for _, w := range st.run(t) {
		cells := make([]string, len(st.cols))
		for i, c := range st.cols {
			cells[i] = canon(w[c.name])
		}
		a.rows = append(a.rows, strings.Join(cells, " | "))
	}
	if !st.total {
		slices.Sort(a.rows)
	}
	if !st.write {
		return a, ""
	}
	if t.g.violates() {
		return answer{refused: true}, ""
	}
	if t.g.dup {
		return a, "a UNIQUE value is held twice for a moment"
	}
	a.state = t.g.state()
	return a, ""
}

// judge gives the one answer of st over g, or why there is none.
func (d *duel) judge(st *statement, g *graph) (want answer, why string) {
	want, why = d.evaluate(st, g, 0)
	n := 2
	if st.write {
		n = orders
	}
	for mode := 1; mode < n && why == ""; mode++ {
		other, w := d.evaluate(st, g, mode)
		if why = w; why == "" && !want.equal(&other, st.write) {
			why = "it depends on the order of the rows"
		}
	}
	return want, why
}

// Verdicts of [duel.differs].
const (
	agrees     = ""
	wrongRows  = "rows"
	wrongState = "graph"
	wrongError = "error"
)

// differs asks s, and compares what it says with want.
func (d *duel) differs(s *side, st *statement, g *graph, want *answer) (kind, got string) {
	a, err := s.ask(st)
	d.left = a.state
	switch {
	case err != nil && s.limited && ofLimit(err):
		d.limited++
		return agrees, ""
	case err != nil:
		return wrongError, "error " + err.Error()
	case a.equal(want, st.write):
		return agrees, ""
	}
	if st.write {
		until := time.Now().Add(3 * time.Second)
		for mode := orders; mode < rareOrders && time.Now().Before(until); mode++ {
			if other, why := d.evaluate(st, g, mode); why == "" && other.equal(&a, true) {
				d.rare++
				return agrees, ""
			}
		}
	}
	if a.refused == want.refused && slices.Equal(a.rows, want.rows) {
		return wrongState, a.String()
	}
	return wrongRows, a.String()
}

// after puts the store of s back when st was committed there.
func (d *duel) after(s *side, st *statement, want *answer, crash bool) {
	if !st.write || s.how != viaCommit {
		return
	}
	r := d.r
	if !crash {
		r = nil
	}
	state := want.state
	if d.left != "" {
		state = d.left // right in another order of the rows than want
	}
	if want.refused {
		state = d.g.state()
	}
	err := s.restore(r, state)
	if errors.Is(err, errReopened) {
		for _, o := range d.sides {
			if o.b == s.b {
				o.e = o.b.open(&o.opt)
			}
		}
		err = s.b.load(d.g)
	}
	if err != nil {
		d.t.Fatalf("after %s\n%v", st.s, err)
	}
}

// one draws a statement and compares it at every side; false says that there was none.
func (d *duel) one() (*statement, answer, bool) {
	gn := &gen{r: d.r, wide: d.wide, bulk: d.bulk}
	st := gn.statement()
	if len(st.s) > maxText {
		return nil, answer{}, false
	}
	want, why := d.judge(&st, d.g)
	if why != "" {
		d.dropped[why]++
		return nil, answer{}, false
	}
	d.compared++
	if len(want.rows) > 0 {
		d.withRows++
	}
	if st.write {
		d.writes++
	}
	if want.refused {
		d.refused++
	}
	for _, s := range d.sides {
		kind, got := d.differs(s, &st, d.g, &want)
		if kind != agrees {
			// A difference that does not touch the graph the reference left cannot be restored by it.
			if st.write && s.how == viaCommit {
				if err := s.b.load(d.g); err != nil {
					d.t.Fatal(err)
				}
			}
			d.report(s, &st, gn.tape[:gn.pos], kind, got, &want)
			break
		}
		d.after(s, &st, &want, true)
	}
	return &st, want, true
}

var (
	numbers = regexp.MustCompile(`\d+`)
	notWord = regexp.MustCompile(`[^A-Za-z{}<>*=]+`)
)

// report shrinks a difference and reports each form of it once.
func (d *duel) report(s *side, st *statement, tape []int, kind, got string, want *answer) {
	d.t.Helper()
	for _, gate := range gates {
		if !gate.is(st, got) {
			continue
		}
		d.gated++
		if !d.found[gate.task] {
			d.found[gate.task] = true
			d.t.Run("gated", func(t *testing.T) { testfw.AwaitsFix(t, gate.task) })
		}
		if os.Getenv("GOGRAPH_TEST_AWAITSFIX") != "1" {
			return
		}
	}
	small, g, got, wanted := d.shrink(s, st, tape, kind, got, want)
	k := kind + notWord.ReplaceAllString(numbers.ReplaceAllString(small.s, ""), " ")
	if d.found[k] {
		return
	}
	d.found[k] = true
	d.t.Errorf("DEFECT at %q, %s\n  graph     %s\n  STATEMENT %s\n  got       %s\n  want      %s\n  drawn as  %s", s.name, kind, g.text(), small.s, got, wanted, st.s)
}

// shrink reduces the statement, by cutting its tape of choices, and the graph, as long as s
// gives a wrong answer of the same kind.
func (d *duel) shrink(s *side, st *statement, tape []int, kind, got string, want *answer) (*statement, *graph, string, string) {
	best, bestGraph, bestTape, bestGot, bestWant := *st, d.g, slices.Clone(tape), got, want.String()
	until := time.Now().Add(8 * time.Second)
	if d.wide {
		until = until.Add(20 * time.Second)
	}
	held := d.limited
	fails := func(tape []int, g *graph) bool {
		gn := &gen{tape: slices.Clone(tape), wide: d.wide, bulk: d.bulk}
		c := gn.statement()
		if g == bestGraph && c.s == best.s {
			bestTape = gn.tape[:gn.pos] // the same statement from a shorter tape
			return false
		}
		w, why := d.judge(&c, g)
		if why != "" {
			return false
		}
		if s.b.holds != g {
			if err := s.b.load(g); err != nil {
				return false
			}
		}
		k, answered := d.differs(s, &c, g, &w)
		if c.write && s.how == viaCommit {
			s.b.holds = nil
		}
		if k != kind {
			return false
		}
		best, bestGraph, bestTape, bestGot, bestWant = c, g, gn.tape[:gn.pos], answered, w.String()
		return true
	}
	for again := true; again; {
		again = false
		for size := max(1, len(bestTape)/2); size > 0; size /= 2 {
			for i := 0; i+size <= len(bestTape) && time.Now().Before(until); {
				if fails(slices.Delete(slices.Clone(bestTape), i, i+size), bestGraph) {
					again = true
					continue
				}
				zero := slices.Clone(bestTape)
				if i+size > len(zero) {
					break
				}
				clear(zero[i : i+size])
				again = !slices.Equal(zero, bestTape) && fails(zero, bestGraph) || again
				i += size
			}
		}
		for size := max(1, len(bestGraph.ns)/2); size > 0; size /= 2 {
			for i := 0; i < len(bestGraph.ns) && time.Now().Before(until); {
				if fails(bestTape, bestGraph.without(i, size, 0, 0)) {
					again = true
				} else {
					i += size
				}
			}
		}
		for i := 0; i < len(bestGraph.rs) && time.Now().Before(until); {
			if fails(bestTape, bestGraph.without(0, 0, i, 1)) {
				again = true
			} else {
				i++
			}
		}
	}
	d.limited = held
	if err := s.b.load(d.g); err != nil {
		d.t.Fatal(err)
	}
	return &best, bestGraph, bestGot, bestWant
}

// without returns g less n nodes from the place i on, with their relationships, and less m
// relationships from the place j on.
func (g *graph) without(i, n, j, m int) *graph {
	c := g.clone()
	cut := map[*node]bool{}
	for _, x := range c.ns[i:min(i+n, len(c.ns))] {
		cut[x] = true
	}
	c.rs = slices.Delete(c.rs, min(j, len(c.rs)), min(j+m, len(c.rs)))
	c.ns = slices.DeleteFunc(c.ns, func(x *node) bool { return cut[x] })
	c.rs = slices.DeleteFunc(c.rs, func(r *rel) bool { return cut[r.a] || cut[r.b] })
	return c
}

// campaign returns the time that GOGRAPH_DUEL_TIME asks for, or 0.
func campaign(t *testing.T) time.Duration {
	t.Helper()
	v := os.Getenv("GOGRAPH_DUEL_TIME")
	if v == "" {
		return 0
	}
	long, err := time.ParseDuration(v)
	if err != nil {
		t.Fatalf("GOGRAPH_DUEL_TIME: %v", err)
	}
	return long
}

// rounds compares n statements, or as many as fit the time of a campaign, in rounds of
// perRound. Each round is a subtest with new stores and a seed of its own, so that no store
// grows without end and a failure is repeated by its round alone. work compares some
// statements.
func rounds(t *testing.T, n, perRound int, wide, bulk bool, work func(d *duel, env *testfw.Env)) {
	t.Helper()
	long, start := campaign(t), time.Now()
	sum := &counts{dropped: map[string]int{}, found: map[string]bool{}}
	for i := 0; ; i++ {
		most := maxFindings
		left := n - sum.compared
		if long > 0 {
			most = maxCampaign
			left = perRound
			if time.Since(start) > long {
				left = 0
			}
		}
		if len(sum.found) >= most {
			t.Logf("stopped after %d findings", len(sum.found))
			break
		}
		if left <= 0 {
			break
		}
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			env := testfw.Begin(t)
			d := newDuel(t, env, wide, bulk)
			d.counts, d.end = sum, sum.compared+min(left, perRound)
			work(d, env)
		})
	}
	t.Logf("DUEL %s", sum)
	if sum.compared >= 300 && sum.withRows*100 < minWithRows*sum.compared {
		t.Errorf("%d of %d statements return a row, want %d %%", sum.withRows, sum.compared, minWithRows)
	}
}

// runs draws graphs and statements until the round has compared enough of them.
func (d *duel) runs(perGraph int, each func(st *statement, want answer)) {
	d.t.Helper()
	for i := 0; d.compared < d.end && len(d.found) < maxCampaign; i++ {
		if i%perGraph == 0 {
			d.checkStores()
			d.drawGraph()
		}
		if st, want, ok := d.one(); ok && each != nil {
			each(st, want)
		}
	}
	d.checkStores()
}

// checkStores requires that the transactions rolled back left nothing.
func (d *duel) checkStores() {
	if d.wide && !d.bulk || d.g == nil {
		return
	}
	for _, b := range d.bases {
		if err := b.unchanged(); err != nil {
			d.t.Fatalf("after the statements were rolled back: %v", err)
		}
	}
}

// String is the summary of a test.
func (c *counts) String() string {
	return fmt.Sprintf("%d statements: %d with rows, %d write, %d refused by the constraint, %d answers refused by a limit, %d right in a rare order of rows, %d of a known defect, %d findings; dropped %v",
		c.compared, c.withRows, c.writes, c.refused, c.limited, c.rare, c.gated, len(c.found), c.dropped)
}

func layered(short, soak int) int {
	if testfw.Layer() >= testfw.Soak {
		return soak
	}
	return short
}

// TestDuel compares statements that read and write over small graphs.
func TestDuel(t *testing.T) {
	rounds(t, layered(smallShort, smallSoak), smallRound, false, false, func(d *duel, _ *testfw.Env) { d.runs(perSmall, nil) })
}

// TestDuel_Wide compares statements that read over a graph large enough for several workers.
func TestDuel_Wide(t *testing.T) {
	rounds(t, layered(wideShort, wideSoak), perWide, true, false, func(d *duel, _ *testfw.Env) { d.runs(perWide, nil) })
}

// TestDuel_Bulk compares statements that read and write long strings of some thousand nodes under
// small limits of the memory, where a batch of rows ends before it is full and a parallel scan
// goes on without its workers: no row may be lost or come twice.
func TestDuel_Bulk(t *testing.T) {
	rounds(t, layered(bulkShort, bulkSoak), perBulk, true, true, func(d *duel, _ *testfw.Env) { d.runs(perBulk, nil) })
}

// TestDuel_Concurrent asks many statements at once, beside transactions that write to the
// same nodes and are rolled back: every answer must be the one the statement has alone.
func TestDuel_Concurrent(t *testing.T) {
	asked := 0
	rounds(t, layered(250, 10_000), smallRound, false, false, func(d *duel, env *testfw.Env) { asked += d.together(env) })
	t.Logf("DUEL %d answers beside other statements", asked)
	if asked == 0 {
		t.Error("no statement was asked beside others")
	}
}

// question is a statement and its answer.
type question struct {
	st   *statement
	want answer
}

// together compares each statement alone, and then those of a graph at once.
func (d *duel) together(env *testfw.Env) (asked int) {
	var reads, writes []question
	// ask puts the statements of the graph to the sides at once.
	ask := func() {
		var wg sync.WaitGroup
		var mu sync.Mutex
		done := make(chan struct{})
		for range 2 {
			r := env.Fork()
			wg.Go(func() {
				for i := 0; ; i++ {
					select {
					case <-done:
						return
					default:
					}
					if len(writes) == 0 {
						return
					}
					q := testfw.Pick(r, writes)
					s := d.sides[r.IntN(len(d.sides)-1)] // the last one commits
					_, _ = s.ask(q.st)                   // it may meet the other writer: only the readers are judged
				}
			})
		}
		var rd sync.WaitGroup
		for range readers {
			r := env.Fork()
			rd.Go(func() {
				for _, i := range r.Perm(len(reads)) {
					q, s := reads[i], d.sides[r.IntN(len(d.sides))]
					a, err := s.ask(q.st)
					mu.Lock()
					asked++
					excused := s.limited && ofLimit(err)
					if !excused && (err != nil || !a.equal(&q.want, false)) {
						if k := numbers.ReplaceAllString(q.st.s, ""); !d.found[k] && len(d.found) < maxFindings {
							d.found[k] = true
							d.t.Errorf("DEFECT beside other statements at %q\n  graph     %s\n  STATEMENT %s\n  got       %s, error %v\n  want      %s", s.name, d.g.text(), q.st.s, &a, err, &q.want)
						}
					}
					mu.Unlock()
				}
			})
		}
		rd.Wait()
		close(done)
		wg.Wait()
		reads, writes = nil, nil
	}
	n, over := 0, d.g
	d.runs(perSmall, func(st *statement, want answer) {
		if over != d.g {
			reads, writes, over = nil, nil, d.g
		}
		if st.write {
			writes = append(writes, question{st, want})
		} else if len(want.rows) > 0 {
			reads = append(reads, question{st, want})
		}
		n++
		if n%15 == 0 {
			ask()
		}
	})
	return asked
}

// TestDuel_Detects requires the comparison to notice an answer that lost a row, holds
// another value, or left another graph.
func TestDuel_Detects(t *testing.T) {
	seen := 0
	each := func(st *statement, want answer) {
		if len(want.rows) == 0 {
			return
		}
		seen++
		lost := answer{rows: want.rows[1:], state: want.state}
		other := answer{rows: append(slices.Clone(want.rows[1:]), want.rows[0]+"0"), state: want.state}
		left := answer{rows: want.rows, state: want.state + "N[]{}"}
		if want.equal(&lost, st.write) || want.equal(&other, st.write) || st.write && want.equal(&left, true) {
			t.Errorf("%s: a wrong answer is not noticed", st.s)
		}
	}
	rounds(t, 60, 60, false, false, func(d *duel, _ *testfw.Env) { d.runs(perSmall, each) })
	if seen == 0 {
		t.Error("no statement returned a row")
	}
}

// TestShrink requires that a shorter tape gives a shorter statement, down to the simplest.
func TestShrink(t *testing.T) {
	env := testfw.Begin(t)
	for range 200 {
		g := &gen{r: env.Rand()}
		st := g.statement()
		again := &gen{tape: slices.Clone(g.tape)}
		if s := again.statement(); s.s != st.s {
			t.Fatalf("a tape gives two statements:\n%s\n%s", st.s, s.s)
		}
		half := &gen{tape: slices.Clone(g.tape[:len(g.tape)/2])}
		if s := half.statement(); cmp.Compare(len(s.s), len(st.s)) > 0 && len(s.s) > maxText {
			t.Errorf("half of a tape gives a longer statement:\n%s\n%s", st.s, s.s)
		}
	}
	if s := (&gen{}).statement(); s.s != "MATCH (n1) RETURN 0 AS a" && s.s != "MATCH () RETURN 0 AS a" {
		t.Errorf("the simplest statement is %s", s.s)
	}
}
