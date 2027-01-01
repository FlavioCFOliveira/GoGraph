package pagedcommit_test

// Operations on a pair of nodes with parallel relationships (rmp #4084), as v0.19.0 did them.

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// rels4084 returns the relationships from src to dst as weight:type:properties, by weight. It
// also checks that the reader of the pair answers with the properties they have.
func (e *env) rels4084(t *testing.T, src, dst string) []string {
	t.Helper()
	ctx := t.Context()
	view, err := e.g.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	v := view.(*paged.ReadView[string, int64])
	s, ok, err := v.NodeIDOf(ctx, src)
	d, ok2, err2 := v.NodeIDOf(ctx, dst)
	if err := errors.Join(err, err2); err != nil {
		t.Fatal(err)
	}
	if !ok || !ok2 {
		return nil
	}
	rels, err := v.RelsBetween(ctx, graph.NodeID(s), graph.NodeID(d))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	union := map[string]map[int64]bool{}
	for _, r := range rels {
		cur := e.g.Kernel().RelCursor()
		if ok, err := cur.Single(ctx, v.Snapshot(), r.Handle); err != nil || !ok {
			t.Fatal(ok, err)
		}
		w, _, err := e.g.WeightCodec().Decode(cur.Weight())
		cur.Close()
		if err != nil {
			t.Fatal(err)
		}
		vals, err := v.RelPropertiesOf(ctx, r.Handle)
		if err != nil {
			t.Fatal(err)
		}
		var ps []string
		for _, k := range slices.Sorted(maps.Keys(vals)) {
			n, _ := vals[k].Int64()
			ps = append(ps, fmt.Sprintf("%s=%d", k, n))
			if union[k] == nil {
				union[k] = map[int64]bool{}
			}
			union[k][n] = true
		}
		out = append(out, fmt.Sprintf("%d:%s:%s", w, r.Type, strings.Join(ps, ",")))
	}
	slices.Sort(out)
	pair, err := e.lg.EdgePropertiesCtx(ctx, src, dst)
	if err != nil || len(pair) != len(union) {
		t.Errorf("the pair %s->%s reads %v, %v; its relationships hold %v", src, dst, pair, err, union)
	}
	for k, p := range pair {
		if n, _ := p.Int64(); !union[k][n] {
			t.Errorf("the pair %s->%s reads %s=%d; its relationships hold %v", src, dst, k, n, union[k])
		}
	}
	return out
}

// TestPairOperations_4084: every operation on a pair with 0, 1 and 3 parallel relationships
// that exist, or that the same transaction creates, or both; with another operation between
// the creation and it. What txn.Store does, lpg.Graph does.
func TestPairOperations_4084(t *testing.T) {
	testfw.Begin(t)
	v := lpg.Int64Value
	for _, dst := range []string{"b", "a"} { // a pair, and loops
		for _, before := range []int{0, 1, 3} {
			for _, inside := range []int{0, 1, 3} {
				for _, between := range []bool{false, true} {
					t.Run(fmt.Sprintf("a to %s, %d before, %d inside, other operation %v", dst, before, inside, between), func(t *testing.T) {
						testfw.Begin(t)
						e := openEnv(t)
						n := before + inside
						all := func(f string) (out []string) {
							for w := range n {
								out = append(out, fmt.Sprintf(f, w+1))
							}
							return out
						}
						check := func(what string, want []string) {
							t.Helper()
							if got := e.rels4084(t, "a", dst); !slices.Equal(got, want) {
								t.Errorf("%s: %v, want %v", what, got, want)
							}
						}
						commit := func(ops func(tx *txn.Tx[string, int64]) error) error {
							tx := e.s.Begin()
							if err := ops(tx); err != nil {
								t.Fatal(err)
							}
							return tx.Commit()
						}
						must := func(err error) {
							t.Helper()
							if err != nil {
								t.Fatal(err)
							}
						}
						for w := range before {
							must(commit(func(tx *txn.Tx[string, int64]) error { return tx.AddEdge("a", dst, int64(w+1)) }))
						}
						must(commit(func(tx *txn.Tx[string, int64]) error {
							err := tx.AddNode("a")
							for w := range inside {
								err = errors.Join(err, tx.AddEdge("a", dst, int64(before+w+1)))
							}
							if between {
								err = errors.Join(err, tx.AddNode("other"))
							}
							return errors.Join(err, tx.SetEdgeProperty("a", dst, "k", v(1)), tx.SetEdgeProperty("a", dst, "l", v(2)), tx.DelEdgeProperty("a", dst, "l"))
						}))
						check("set and deleted with the creation", all("%d::k=1"))
						must(commit(func(tx *txn.Tx[string, int64]) error {
							return errors.Join(tx.SetEdgeProperty("a", dst, "k", v(3)), tx.SetEdgeProperty("a", dst, "m", v(4)))
						}))
						check("set again", all("%d::k=3,m=4"))
						must(e.lg.SetEdgeProperty("a", dst, "k", v(5)))
						must(e.lg.DelEdgeProperty("a", dst, "m"))
						check("by lpg.Graph", all("%d::k=5"))
						must(commit(func(tx *txn.Tx[string, int64]) error { return tx.DelEdgeProperty("a", dst, "k") }))
						check("deleted", all("%d::"))
						if n > 0 {
							// A type cannot change: both refuse, and nothing changes.
							if err := commit(func(tx *txn.Tx[string, int64]) error {
								return errors.Join(tx.SetEdgeProperty("a", dst, "k", v(9)), tx.AddEdge("a", dst, 9), tx.SetEdgeLabel("a", dst, "T"))
							}); !errors.Is(err, txn.ErrNotSupportedByPagedStore) {
								t.Errorf("a type for committed relationships: %v, want ErrNotSupportedByPagedStore", err)
							}
							if err := e.lg.SetEdgeLabel("a", dst, "T"); !errors.Is(err, lpg.ErrRelTypeImmutable) {
								t.Errorf("a type by lpg.Graph: %v, want ErrRelTypeImmutable", err)
							}
							check("after the refusals", all("%d::"))
						}
						for left := n; left > 0; left-- {
							if left%2 == 0 {
								must(e.lg.RemoveEdge("a", dst))
							} else {
								must(commit(func(tx *txn.Tx[string, int64]) error { return tx.RemoveEdge("a", dst) }))
							}
							if got := e.rels4084(t, "a", dst); len(got) != left-1 {
								t.Errorf("%v after a removal, want %d relationships", got, left-1)
							}
						}
						must(commit(func(tx *txn.Tx[string, int64]) error { return tx.RemoveEdge("a", dst) }))
						check("nothing left", nil)
					})
				}
			}
		}
	}
}

// model4084 is what v0.19.0 held of a pair: the relationships in the order of their creation.
type model4084 struct {
	w         int
	typ       string
	props     map[string]int64
	committed bool
}

func render4084(m []*model4084) []string {
	out := make([]string, 0, len(m))
	for _, r := range m {
		ps := make([]string, 0, len(r.props))
		for _, k := range slices.Sorted(maps.Keys(r.props)) {
			ps = append(ps, fmt.Sprintf("%s=%d", k, r.props[k]))
		}
		out = append(out, fmt.Sprintf("%d:%s:%s", r.w, r.typ, strings.Join(ps, ",")))
	}
	slices.Sort(out)
	return out
}

// TestPairOperations_4084_Random compares random transactions with a model of v0.19.0. The
// store does not know which of the committed relationships is the oldest, so a removal may take
// any of them, but one of its own transaction only when there is no other, and then the first.
func TestPairOperations_4084_Random(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	e := openEnv(t)
	refused, typed, removed := 0, 0, 0
	for round := range 150 {
		src, dst := fmt.Sprint("s", round), fmt.Sprint("d", round)
		if r.IntN(4) == 0 {
			dst = src
		}
		var m []*model4084
		w, handle := 0, uint64(1)<<50
		for range 1 + r.IntN(8) {
			next := make([]*model4084, 0, len(m)+4)
			for _, x := range m {
				y := *x
				y.props = maps.Clone(x.props)
				next = append(next, &y)
			}
			var ops []pOp
			open, bad, any := 0, false, 0 // relationships of the transaction, a refused type, committed ones removed
			for range 1 + r.IntN(7) {
				key, val := testfw.Pick(r, []string{"k", "l"}), int64(w)*100+r.Int64N(100)
				switch r.IntN(9) {
				case 0, 1:
					w++
					handle++
					ops = append(ops, opEdgeH(src, dst, int64(w), handle))
					next = append(next, &model4084{w: w, props: map[string]int64{}})
					open++
				case 2:
					ops = append(ops, opAddNode("other"))
				case 3, 4:
					ops = append(ops, opEdgeProp(src, dst, key, val))
					for _, x := range next {
						x.props[key] = val
					}
				case 5:
					ops = append(ops, opDelEdgeProp(src, dst, key))
					for _, x := range next {
						delete(x.props, key)
					}
				case 6, 7:
					typ := testfw.Pick(r, []string{"T", "U"})
					ops = append(ops, opEdgeLabel(src, dst, typ))
					free, has := 0, len(next) == 0
					for _, x := range next {
						has = has || x.typ == typ
						if x.typ == "" {
							free++
							bad = bad || x.committed // its type is fixed
							x.typ = typ
						}
					}
					if free == 0 && !has {
						bad = true // a second type
					} else if free > 0 {
						typed++
					}
				default:
					if any > 0 || len(next) == 0 {
						continue // the model could not follow another one
					}
					ops = append(ops, opRemoveEdge(src, dst))
					removed++
					if next[0].committed {
						any = 1
						continue
					}
					next = next[1:]
				}
			}
			if any > 0 && slices.ContainsFunc(ops, func(o pOp) bool { return o.Kind == txn.OpSetEdgeLabel }) {
				continue // the removed one decides what a type does
			}
			if len(ops) == 0 {
				continue
			}
			err := e.b.CommitOps(t.Context(), ops)
			if bad {
				refused++
				if !errors.Is(err, txn.ErrNotSupportedByPagedStore) {
					t.Fatalf("%+v: %v, want ErrNotSupportedByPagedStore", ops, err)
				}
				if got := e.rels4084(t, src, dst); !slices.Equal(got, render4084(m)) {
					t.Fatalf("after a refusal: %v, want %v", got, render4084(m))
				}
				continue
			}
			if err != nil {
				t.Fatalf("%+v: %v", ops, err)
			}
			got := e.rels4084(t, src, dst)
			if any > 0 { // find out which one it took
				i := slices.IndexFunc(next, func(x *model4084) bool {
					return x.committed && !slices.ContainsFunc(got, func(s string) bool { return strings.HasPrefix(s, fmt.Sprint(x.w, ":")) })
				})
				if i < 0 {
					t.Fatalf("%+v: no committed relationship is gone: %v", ops, got)
				}
				next = slices.Delete(next, i, i+1)
			}
			if !slices.Equal(got, render4084(next)) {
				t.Fatalf("%+v\n got %v\nwant %v", ops, got, render4084(next))
			}
			for _, x := range next {
				x.committed = true
			}
			m = next
		}
	}
	if refused < 20 || typed < 20 || removed < 20 {
		t.Errorf("%d refusals, %d types, %d removals: too few", refused, typed, removed)
	}
}

// TestPairOperations_4084_Linear: an operation on a pair, and the removal of all its
// relationships one by one, cost in proportion to their number.
func TestPairOperations_4084_Linear(t *testing.T) {
	testfw.Begin(t)
	cost := func(n int, ops func() []pOp) uint64 {
		e := openEnv(t)
		add := make([]pOp, 0, n)
		for i := range n {
			add = append(add, opEdgeH("a", "b", int64(i), uint64(1<<50+i)))
		}
		e.commitOps(t, add...)
		before := e.g.Components().Pager.Stats().Hits
		e.commitOps(t, ops()...)
		return e.g.Components().Pager.Stats().Hits - before
	}
	const n = 400
	for name, ops := range map[string]func(n int) []pOp{
		"property": func(int) []pOp { return []pOp{opEdgeProp("a", "b", "k", 1)} },
		"removals": func(n int) []pOp { return slices.Repeat([]pOp{opRemoveEdge("a", "b")}, n) },
	} {
		small, large := cost(n, func() []pOp { return ops(n) }), cost(3*n, func() []pOp { return ops(3 * n) })
		if large > 5*small {
			t.Errorf("%s: %d page reads for %d relationships, %d for %d", name, small, n, large, 3*n)
		}
		t.Logf("%s: %d page reads for %d relationships, %d for %d", name, small, n, large, 3*n)
	}
}
