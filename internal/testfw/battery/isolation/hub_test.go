package isolation_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// Sizes of TestHubReads. Each seed is one store and one goroutine: the transactions
// overlap in an order the seed alone decides.
const (
	hubSeeds     = 10
	hubSeedsSoak = 120
	hubSteps     = 90
	hubCount     = 3
	hubOpen      = 3  // explicit transactions open at once
	hubLeaves    = 12 // shared leaves; every other leaf belongs to one relationship
)

// hubRel is a relationship of the model, under its property k.
type hubRel struct {
	hub, leaf int64
	typ       string
	out       bool // from the hub
}

func (r hubRel) row(k int64) string { return fmt.Sprintf("%s %d %d", r.typ, r.leaf, k) }

// hubGroup names the relationships of one type at one hub, which move to a tree together.
type hubGroup struct {
	hub int64
	typ string
}

// hubState is what a transaction sees: the relationships, and the groups that have moved.
type hubState struct {
	rels  map[int64]hubRel
	dense map[hubGroup]bool
}

func (s hubState) clone() hubState {
	return hubState{rels: maps.Clone(s.rels), dense: maps.Clone(s.dense)}
}

func (s hubState) count(g hubGroup) int {
	n := 0
	for _, r := range s.rels {
		if r.hub == g.hub && r.typ == g.typ {
			n++
		}
	}
	return n
}

// hubTx is an open transaction and its state of the model.
type hubTx struct {
	tx           *cypher.ExplicitTx
	start, state hubState
	name         string
}

// hubWorld is the state of one seed.
type hubWorld struct {
	t         *testing.T
	ctx       context.Context //nolint:containedctx // the seed's, for every statement of its goroutine
	r         *rand.Rand
	s         *storetest.Store[string, float64]
	eng       *cypher.Engine
	committed hubState
	limit     int // relationships of one type in the record of a hub
	k, leaf   int64
	open      []*hubTx

	reads, commits, refused, spans, moves int
}

// TestHubReads compares every read of the relationships of a hub, inside a transaction, with
// a model of its snapshot and its own writes, while other transactions add and delete
// relationships and move those of a hub out of its record (rmp #4033). The others are
// explicit transactions, autocommit statements and transactions of store/txn. A
// transaction may be refused with a serialization conflict, but not for adding a
// relationship of a type that had moved when it began.
func TestHubReads(t *testing.T) {
	testfw.Begin(t)
	seeds := hubSeeds
	if testfw.Layer() >= testfw.Soak {
		seeds = hubSeedsSoak
	}
	var sum hubWorld
	ran := 0
	for i := range seeds {
		t.Run(fmt.Sprintf("seed%03d", i), func(t *testing.T) {
			ran++
			w := newHubWorld(t)
			for range testfw.AtLeast(w.r, hubSteps) {
				w.step()
				if t.Failed() {
					break
				}
			}
			w.end()
			sum.reads, sum.commits, sum.refused = sum.reads+w.reads, sum.commits+w.commits, sum.refused+w.refused
			sum.spans, sum.moves = sum.spans+w.spans, sum.moves+w.moves
		})
	}
	t.Logf("%d reads compared, %d commits, %d refusals, %d groups moved, %d writes to a group that moved after the snapshot", sum.reads, sum.commits, sum.refused, sum.moves, sum.spans)
	// The short layer has about one such write for each seed: too few to require one.
	if testfw.Layer() >= testfw.Soak && ran == seeds && (sum.moves == 0 || sum.spans == 0 || sum.commits == 0) {
		t.Error("no transaction wrote to a hub that moved after its snapshot: the test shows nothing")
	}
}

func newHubWorld(t *testing.T) *hubWorld {
	env := testfw.Begin(t)
	s := storetest.Open[string, float64](t, env)
	t.Cleanup(func() { // after the engine, before the epilogue of the store
		if err := s.Close(context.Background()); err != nil {
			t.Errorf("store close: %v", err)
		}
	})
	eng := cypher.NewEngineWithOptions(s.Opened().Graph(), cypher.EngineOptions{})
	t.Cleanup(func() {
		if err := eng.Close(); err != nil {
			t.Errorf("engine close: %v", err)
		}
	})
	const groupHeader = 8 // docs/storage-format-v1.md §8.5
	w := &hubWorld{
		t: t, ctx: ctxFor(t), r: env.Rand(), s: s, eng: eng,
		committed: hubState{rels: map[int64]hubRel{}, dense: map[hubGroup]bool{}},
		limit:     (pagefile.InlineAdjBudgetBytes - groupHeader) / s.Graph().Components().Nodes.EntryBytes(),
		leaf:      hubLeaves,
	}
	err := s.Graph().Update(w.ctx, func(tx *paged.Tx[string, float64]) error {
		for h := range int64(hubCount) {
			if _, _, err := tx.CreateKeyedNode(w.ctx, fmt.Sprint("h", h), []string{"H"}, hubProp("h", h)); err != nil {
				return err
			}
		}
		for l := range int64(hubLeaves) {
			if _, _, err := tx.CreateKeyedNode(w.ctx, fmt.Sprint("l", l), []string{"L"}, hubProp("i", l)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// Each group begins next to the limit, below it or, sometimes, above.
	for h := range int64(hubCount) {
		for _, typ := range []string{"T", "U"} {
			w.auto(func(st hubState) (string, map[string]any) {
				return w.add(st, hubGroup{h, typ}, w.limit-12+w.r.IntN(15), true)
			})
		}
	}
	return w
}

func hubProp(key string, n int64) []paged.Property {
	return []paged.Property{{Key: key, Value: value.Int64Value(n)}}
}

// rows runs one statement to its end and returns its rows as text, sorted.
func hubRows(res *cypher.Result, err error) ([]string, error) {
	if err != nil {
		return nil, err
	}
	var out []string
	for res.Next() {
		row := ""
		for i := range res.Columns() {
			if i > 0 {
				row += " "
			}
			switch v := res.ValueAt(i).(type) {
			case expr.StringValue:
				row += string(v)
			default:
				row += v.String()
			}
		}
		out = append(out, row)
	}
	slices.Sort(out)
	return out, errors.Join(res.Err(), res.Close())
}

// put adds a relationship to st, and marks its group as moved when it passes the limit.
func (w *hubWorld) put(st hubState, k int64, r hubRel) {
	st.rels[k] = r
	if g := (hubGroup{r.hub, r.typ}); !st.dense[g] && st.count(g) > w.limit {
		st.dense[g] = true
	}
}

// add returns a statement that adds n relationships to g, each to a new leaf or, unless
// fresh, to a shared one, and applies it to st.
func (w *hubWorld) add(st hubState, g hubGroup, n int, fresh bool) (string, map[string]any) {
	out := w.r.IntN(2) == 0
	rows := make([]any, n)
	for i := range rows {
		w.k++
		leaf := w.leaf
		if fresh {
			w.leaf++
		} else {
			leaf = w.r.Int64N(hubLeaves)
		}
		rows[i] = map[string]any{"k": w.k, "l": leaf}
		w.put(st, w.k, hubRel{hub: g.hub, leaf: leaf, typ: g.typ, out: out})
	}
	rel := "CREATE (h)-[:" + g.typ + " {k: r.k}]->"
	if !out {
		rel = "CREATE (h)<-[:" + g.typ + " {k: r.k}]-"
	}
	p := map[string]any{"h": g.hub, "rows": rows}
	if fresh {
		return "MATCH (h:H {h: $h}) UNWIND $rows AS r " + rel + "(:L {i: r.l})", p
	}
	return "MATCH (h:H {h: $h}) UNWIND $rows AS r MATCH (l:L {i: r.l}) " + rel + "(l)", p
}

func (w *hubWorld) group() hubGroup {
	return hubGroup{w.r.Int64N(hubCount), testfw.Pick(w.r, []string{"T", "U"})}
}

// write returns a random statement that writes, applies it to st, and names the group it
// writes to; adds reports that it only adds relationships to new leaves.
func (w *hubWorld) write(st hubState) (q string, p map[string]any, g hubGroup, adds bool) {
	g = w.group()
	switch w.r.IntN(8) {
	case 0, 1, 2:
		q, p = w.add(st, g, 1+w.r.IntN(12), true)
		return q, p, g, true
	case 3:
		q, p = w.add(st, g, 1+w.r.IntN(4), false)
	case 4, 5: // some relationships of the group, found from the leaves
		var ks []int64
		for k, r := range st.rels {
			if (hubGroup{r.hub, r.typ}) == g {
				ks = append(ks, k)
			}
		}
		slices.Sort(ks)
		w.r.Shuffle(len(ks), func(i, j int) { ks[i], ks[j] = ks[j], ks[i] })
		ks = ks[:min(len(ks), 1+w.r.IntN(6))]
		list := make([]any, len(ks))
		for i, k := range ks {
			list[i] = k
			delete(st.rels, k)
		}
		q, p = "MATCH (l:L)-[r:"+g.typ+"]-(:H {h: $h}) WHERE r.k IN $ks DELETE r", map[string]any{"h": g.hub, "ks": list}
	case 6: // from the hub, to one shared leaf
		leaf := w.r.Int64N(hubLeaves)
		maps.DeleteFunc(st.rels, func(_ int64, r hubRel) bool { return (hubGroup{r.hub, r.typ}) == g && r.leaf == leaf })
		q, p = "MATCH (h:H {h: $h})-[r:"+g.typ+"]-(l:L {i: $l}) DELETE r", map[string]any{"h": g.hub, "l": leaf}
	default:
		leaf := w.r.Int64N(hubLeaves)
		w.k++
		found := false
		for _, r := range st.rels {
			found = found || (r == hubRel{hub: g.hub, leaf: leaf, typ: g.typ, out: true})
		}
		if !found {
			w.put(st, w.k, hubRel{hub: g.hub, leaf: leaf, typ: g.typ, out: true})
		}
		q = "MATCH (h:H {h: $h}), (l:L {i: $l}) MERGE (h)-[r:" + g.typ + "]->(l) ON CREATE SET r.k = $k"
		p = map[string]any{"h": g.hub, "l": leaf, "k": w.k}
	}
	return q, p, g, false
}

// read runs one random read of a hub and compares it with st.
func (w *hubWorld) read(run func(string, map[string]any) (*cypher.Result, error), st hubState, where string) {
	w.t.Helper()
	g, leaf := w.group(), w.r.Int64N(hubLeaves)
	pick := func(f func(r hubRel) bool) []string {
		var out []string
		for k, r := range st.rels {
			if r.hub == g.hub && f(r) {
				out = append(out, r.row(k))
			}
		}
		slices.Sort(out)
		return out
	}
	const ret = " RETURN type(r), l.i, r.k"
	var q string
	var want []string
	switch w.r.IntN(8) {
	case 0:
		q, want = "MATCH (:H {h: $h})-[r]->(l)"+ret, pick(func(r hubRel) bool { return r.out })
	case 1:
		q, want = "MATCH (:H {h: $h})<-[r]-(l)"+ret, pick(func(r hubRel) bool { return !r.out })
	case 2:
		q, want = "MATCH (:H {h: $h})-[r:"+g.typ+"]-(l)"+ret, pick(func(r hubRel) bool { return r.typ == g.typ })
	case 3:
		q, want = "MATCH (l:L)-[r]->(:H {h: $h})"+ret, pick(func(r hubRel) bool { return !r.out })
	case 4:
		q, want = "MATCH (h:H {h: $h}), (l:L {i: $l}) MATCH (h)-[r]-(l)"+ret, pick(func(r hubRel) bool { return r.leaf == leaf })
	case 5:
		q, want = "MATCH (:H {h: $h})-[r:"+g.typ+"]->() RETURN count(r)", []string{fmt.Sprint(len(pick(func(r hubRel) bool { return r.out && r.typ == g.typ })))}
	case 6:
		q, want = "MATCH (h:H {h: $h}) RETURN COUNT { (h)--() }", []string{fmt.Sprint(len(pick(func(hubRel) bool { return true })))}
	default:
		q, want = "MATCH (:H {h: $h})-[l:"+g.typ+"*1..1]-(x) UNWIND l AS r RETURN type(r), x.i, r.k", pick(func(r hubRel) bool { return r.typ == g.typ })
	}
	got, err := hubRows(run(q, map[string]any{"h": g.hub, "l": leaf}))
	if err != nil {
		w.t.Errorf("%s: %s: %v", where, q, err)
		return
	}
	w.reads++
	if !slices.Equal(got, want) {
		w.t.Errorf("%s: %s, hub %d, leaf %d: %d rows, want %d\n extra %v\n missing %v", where, q, g.hub, leaf, len(got), len(want), hubMinus(got, want), hubMinus(want, got))
	}
}

// hubMinus returns up to 8 of the rows of a that b lacks.
func hubMinus(a, b []string) []string {
	out := slices.DeleteFunc(slices.Clone(a), func(s string) bool { _, ok := slices.BinarySearch(b, s); return ok })
	return out[:min(len(out), 8)]
}

// commit makes st, which a transaction that saw base has committed, the newest state.
func (w *hubWorld) commit(base, st hubState) {
	w.commits++
	for k := range base.rels {
		if _, kept := st.rels[k]; !kept {
			delete(w.committed.rels, k)
		}
	}
	for k, r := range st.rels {
		if _, had := base.rels[k]; !had {
			w.committed.rels[k] = r
		}
	}
	for g := range st.dense {
		if !w.committed.dense[g] {
			w.committed.dense[g] = true
			w.moves++
		}
	}
}

// auto runs one autocommit statement. An open transaction may hold what it writes.
func (w *hubWorld) auto(f func(hubState) (string, map[string]any)) {
	w.t.Helper()
	base, st := w.committed.clone(), w.committed.clone()
	q, p := f(st)
	_, err := hubRows(w.eng.RunInTxAny(w.ctx, q, p))
	switch {
	case err == nil:
		w.commit(base, st)
	case retryable(err):
		w.refused++
	default:
		w.t.Errorf("autocommit: %s: %v", q, err)
	}
}

// viaStore adds n relationships to new leaves through a transaction of store/txn, whose
// operations each have a snapshot of their own.
func (w *hubWorld) viaStore() {
	base, st := w.committed.clone(), w.committed.clone()
	g := w.group()
	tx, err := w.s.Opened().Store().BeginCtx(w.ctx)
	if err != nil {
		w.t.Fatal(err)
	}
	hub := fmt.Sprint("h", g.hub)
	for range 1 + w.r.IntN(15) {
		w.k++
		leaf := fmt.Sprint("l", w.leaf)
		err = errors.Join(err, tx.AddNode(leaf), tx.SetNodeLabel(leaf, "L"), tx.SetNodeProperty(leaf, "i", value.Int64Value(w.leaf)),
			tx.AddEdge(hub, leaf, 1), tx.SetEdgeLabel(hub, leaf, g.typ), tx.SetEdgeProperty(hub, leaf, "k", value.Int64Value(w.k)))
		w.put(st, w.k, hubRel{hub: g.hub, leaf: w.leaf, typ: g.typ, out: true})
		w.leaf++
	}
	if err != nil {
		w.t.Fatal(errors.Join(err, tx.Rollback()))
	}
	switch err := tx.CommitCtx(w.ctx); {
	case err == nil:
		w.commit(base, st)
	case retryable(err):
		w.refused++
	default:
		w.t.Errorf("store transaction: %v", err)
	}
}

func (w *hubWorld) step() {
	n := w.r.IntN(12)
	switch {
	case len(w.open) == 0 || n == 0 && len(w.open) < hubOpen:
		tx, err := w.eng.BeginTx(w.ctx)
		if err != nil {
			w.t.Fatal(err)
		}
		x := &hubTx{tx: tx, start: w.committed.clone(), state: w.committed.clone(), name: fmt.Sprintf("transaction of commit %d", w.commits)}
		w.open = append(w.open, x)
		w.read(x.tx.ExecAny, x.state, x.name)
	case n == 1:
		w.auto(func(st hubState) (string, map[string]any) { q, p, _, _ := w.write(st); return q, p })
	case n == 2:
		w.viaStore()
	case n == 3:
		w.read(func(q string, p map[string]any) (*cypher.Result, error) { return w.eng.RunAny(w.ctx, q, p) }, w.committed, "autocommit")
	case n == 4:
		i := w.r.IntN(len(w.open))
		w.finish(i, w.r.IntN(4) > 0)
	default:
		w.inside(w.r.IntN(len(w.open)))
	}
}

// inside runs a write of open transaction i and then reads in it.
func (w *hubWorld) inside(i int) {
	x := w.open[i]
	next := x.state.clone()
	q, p, g, adds := w.write(next)
	moved := w.committed.dense[g] && !x.state.dense[g]
	_, err := hubRows(x.tx.ExecAny(q, p))
	if errors.Is(err, mvcc.ErrSerializationConflict) {
		if adds && x.start.dense[g] {
			w.t.Errorf("%s: refused, although the relationships %v of the hub had moved when it began: %s: %v", x.name, g, q, err)
		}
		w.refused++
		if moved {
			w.spans++
		}
		w.drop(i)
		return
	}
	if err != nil {
		w.t.Errorf("%s: %s: %v", x.name, q, err)
		return
	}
	if moved {
		w.spans++
	}
	x.state = next
	for range 1 + w.r.IntN(3) {
		w.read(x.tx.ExecAny, x.state, x.name)
	}
}

// drop rolls open transaction i back.
func (w *hubWorld) drop(i int) {
	if err := w.open[i].tx.Rollback(); err != nil {
		w.t.Errorf("rollback: %v", err)
	}
	w.open = slices.Delete(w.open, i, i+1)
}

// finish commits open transaction i, or rolls it back.
func (w *hubWorld) finish(i int, commit bool) {
	x := w.open[i]
	if !commit {
		w.drop(i)
		return
	}
	w.open = slices.Delete(w.open, i, i+1)
	switch err := x.tx.Commit(); {
	case err == nil:
		w.commit(x.start, x.state)
	case retryable(err):
		w.refused++
	default:
		w.t.Errorf("commit: %v", err)
	}
}

// end ends what is open and compares the committed hubs with the model.
func (w *hubWorld) end() {
	for len(w.open) > 0 {
		w.drop(0)
	}
	for range 12 {
		w.read(func(q string, p map[string]any) (*cypher.Result, error) { return w.eng.RunAny(w.ctx, q, p) }, w.committed, "at the end")
	}
}
