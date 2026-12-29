package migrate_test

// Operations of the old log that name relationships by their endpoints (rmp #4084).

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/migrate"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// rel4084 is a relationship as both engines show it: its weight names it.
type rel4084 struct {
	w     int
	types []string
	props map[string]int64
}

func (r rel4084) String() string {
	ps := make([]string, 0, len(r.props))
	for _, k := range slices.Sorted(maps.Keys(r.props)) {
		ps = append(ps, fmt.Sprintf("%s=%d", k, r.props[k]))
	}
	slices.Sort(r.types)
	return fmt.Sprintf("%d:%s:{%s}", r.w, strings.Join(r.types, "+"), strings.Join(ps, ","))
}

// rels4084 returns the relationships from src to dst in the order of their weights. A
// relationship of several types is one for each type in the new store: they are put together.
func rels4084[W int64 | float64](ctx context.Context, t *testing.T, g *paged.Graph[string, W], src, dst string) (out []rel4084) {
	t.Helper()
	view, err := g.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	v := view.(*paged.ReadView[string, W])
	s, ok, err := v.NodeIDOf(ctx, src)
	d, ok2, err2 := v.NodeIDOf(ctx, dst)
	if err != nil || err2 != nil {
		t.Fatal(err, err2)
	}
	if !ok || !ok2 {
		return nil
	}
	rels, err := v.RelsBetween(ctx, graph.NodeID(s), graph.NodeID(d))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rels {
		cur := g.Kernel().RelCursor()
		if ok, err := cur.Single(ctx, v.Snapshot(), r.Handle); err != nil || !ok {
			t.Fatal(ok, err)
		}
		w, _, err := g.WeightCodec().Decode(cur.Weight())
		cur.Close()
		if err != nil {
			t.Fatal(err)
		}
		vals, err := v.RelPropertiesOf(ctx, r.Handle)
		if err != nil {
			t.Fatal(err)
		}
		x := rel4084{w: int(w), props: map[string]int64{}}
		for k, p := range vals {
			x.props[k], _ = p.Int64()
		}
		if r.Type != "" {
			x.types = []string{r.Type}
		}
		if i := slices.IndexFunc(out, func(y rel4084) bool { return y.w == x.w && maps.Equal(x.props, y.props) }); i >= 0 {
			out[i].types = append(out[i].types, x.types...)
			continue
		}
		out = append(out, x)
	}
	slices.SortFunc(out, func(a, b rel4084) int { return a.w - b.w })
	return out
}

// TestPairOperationsOfTheOldLog_4084: v0.19.0 wrote the stores in testdata/pairs, each with many
// random histories on pairs with parallel relationships, and the text beside them says what it
// held at the end. The migration gives the same. The letters of a history: A and H add a
// relationship, with the next number as its weight, L sets the type of the pair, S and D set
// and delete a property of it, R removes one; SH, DH, LH and RH do so by handle; ' turns the pair
// around, * makes it a loop; | commits, and ^ is the checkpoint before the rest.
func TestPairOperationsOfTheOldLog_4084(t *testing.T) {
	testfw.Begin(t)
	for _, name := range []string{"log", "snapshot"} {
		t.Run(name, func(t *testing.T) {
			testfw.Begin(t)
			text, err := os.ReadFile(filepath.Join("testdata", "pairs", name+".txt")) //nolint:gosec // G304: a fixed name under testdata
			if err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(t.TempDir(), "store")
			copyTree(t, filepath.Join("testdata", "pairs", name), dir)
			if _, err := migrate.Migrate(t.Context(), migrate.Config[string, int64]{Dir: dir, Codec: codec.String(), WeightCodec: codec.Int64Weight(), MemoryBytes: migrate.MinMemoryBytes}); err != nil {
				t.Fatal(err)
			}
			o, err := store.OpenPagedCtx(t.Context(), dir, store.Options[string, int64]{Codec: codec.String(), WeightCodec: codec.Int64Weight()}, pagedOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = o.CloseCtx(context.Background()) }() // it only read
			lines := strings.Split(strings.TrimSpace(string(text)), "\n")
			if len(lines) < 30 {
				t.Fatalf("%d lines: too few histories", len(lines))
			}
			for i := 0; i < len(lines); i += 2 {
				a, b := fmt.Sprint("a", i/2+1), fmt.Sprint("b", i/2+1)
				var got []string
				for _, p := range [][2]string{{a, b}, {b, a}, {a, a}} {
					if rels := rels4084(t.Context(), t, o.Paged(), p[0], p[1]); len(rels) > 0 {
						got = append(got, fmt.Sprintf("%c->%c %v pair {} types []", p[0][0], p[1][0], rels))
					}
				}
				if g, want := strings.Join(got, "; "), strings.TrimSpace(lines[i+1]); g != want {
					t.Errorf("%s\n got %s\nwant %s", lines[i], g, want)
				}
			}
		})
	}
}

// pair4084 is the old engine's state of one pair: the relationships in the order of their
// creation, with the type that an operation on the pair gave to each.
type pair4084 struct{ rels []*rel4084 }

// free returns the first relationship without a type.
func (p *pair4084) free() *rel4084 {
	for _, r := range p.rels {
		if len(r.types) == 0 {
			return r
		}
	}
	return nil
}

func (p *pair4084) has(typ string) bool {
	return slices.ContainsFunc(p.rels, func(r *rel4084) bool { return len(r.types) == 1 && r.types[0] == typ })
}

// remove removes relationship i and gives the types back as the old engine did; it reports
// false, and changes nothing, when one of them would become a second type.
func (p *pair4084) remove(i int) bool {
	var types []string
	for _, r := range p.rels {
		if len(r.types) == 1 && !slices.Contains(types, r.types[0]) {
			types = append(types, r.types[0])
		}
	}
	rest := &pair4084{rels: slices.Delete(slices.Clone(p.rels), i, i+1)}
	given := map[*rel4084]string{}
	for _, typ := range types {
		if len(rest.rels) == 0 {
			break
		}
		if f := slices.IndexFunc(rest.rels, func(r *rel4084) bool { return len(r.types) == 0 && given[r] == "" }); f >= 0 {
			given[rest.rels[f]] = typ
		} else if !rest.has(typ) && !slices.Contains(slices.Collect(maps.Values(given)), typ) {
			return false
		}
	}
	for r, typ := range given {
		r.types = []string{typ}
	}
	p.rels = rest.rels
	return true
}

// TestReplayOfPairOperations_4084: random histories on two pairs with up to four parallel
// relationships, in windows of every size, so that an operation meets relationships of its own
// window and of earlier ones.
func TestReplayOfPairOperations_4084(t *testing.T) {
	env := testfw.Begin(t)
	removed, across := 0, 0
	for round := range 25 {
		r := env.Fork()
		pairs := map[string]*pair4084{"b": {}, "a": {}} // of node a, "a" is the loop
		handle, w := uint64(0), 0
		handles := map[int]uint64{}
		window := testfw.Pick(r, []int{1, 1, 1500, 0})
		txns := make([][]op4068, 0, 42)
		born := map[int]int{} // transaction of each relationship
		for tx := range 12 + r.IntN(30) {
			ops := make([]op4068, 0, 4)
			for range 1 + r.IntN(4) {
				dst := testfw.Pick(r, []string{"b", "b", "a"})
				p, key := pairs[dst], testfw.Pick(r, []string{"k", "l"})
				op := op4068{Src: "a", Dst: dst, Key: key}
				w++
				switch c := r.IntN(12); {
				case c < 4 && len(p.rels) < 4 || len(p.rels) == 0:
					op = op4068{Kind: testfw.Pick(r, []txn.OpKind{txn.OpAddEdgeH, txn.OpAddEdgeWeighted}), Src: "a", Dst: dst, Weight: float64(w)}
					if op.Kind == txn.OpAddEdgeH {
						handle++
						op.Handle, handles[w] = handle, handle
					}
					p.rels, born[w] = append(p.rels, &rel4084{w: w, props: map[string]int64{}}), tx
				case c < 6:
					op.Kind, op.Value = txn.OpSetEdgeProperty, lpg.Int64Value(int64(w))
					for _, x := range p.rels {
						x.props[key] = int64(w)
					}
				case c < 7:
					op.Kind = txn.OpDelEdgeProperty
					for _, x := range p.rels {
						delete(x.props, key)
					}
				case c < 9:
					typ := testfw.Pick(r, []string{"T", "U"})
					if p.free() == nil && !p.has(typ) {
						continue // a second type
					}
					op.Kind, op.Label = txn.OpSetEdgeLabel, typ
					for _, x := range p.rels {
						if len(x.types) == 0 {
							x.types = []string{typ}
						}
					}
				case c < 11:
					if len(p.rels) > 1 && born[p.rels[0].w] != tx {
						across++
					}
					if !p.remove(0) {
						continue
					}
					removed++
					op.Kind = txn.OpRemoveEdge
				default:
					i := r.IntN(len(p.rels))
					x := p.rels[i]
					if op.Handle = handles[x.w]; op.Handle == 0 {
						continue
					}
					if r.IntN(2) == 0 && p.remove(i) {
						op.Kind = txn.OpRemoveEdgeByHandle
						break
					}
					op.Kind, op.Value = txn.OpSetEdgePropertyByHandle, lpg.Int64Value(int64(w))
					x.props[key] = int64(w)
				}
				ops = append(ops, op)
			}
			txns = append(txns, ops)
		}
		o := openMigrated(t, build4068(t, nil, nil))
		if err := migrate.ReplayOps(t.Context(), o.Paged(), nil, txns, window); err != nil {
			t.Fatalf("round %d, window %d: %v", round, window, err)
		}
		for dst, p := range pairs {
			want := make([]string, 0, len(p.rels))
			for _, x := range p.rels {
				want = append(want, x.String())
			}
			if got := fmt.Sprint(rels4084(t.Context(), t, o.Paged(), "a", dst)); got != "["+strings.Join(want, " ")+"]" {
				t.Errorf("round %d, window %d: a->%s\n got %s\nwant %v", round, window, dst, got, want)
			}
		}
		if err := o.CloseCtx(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if removed < 20 || across < 10 {
		t.Errorf("%d removals by the pair, %d of them of relationships of an earlier transaction: too few", removed, across)
	}
}

// TestReplayRefusesASecondType_4084: where the old engine gave a relationship a second type, the
// replay stops and names the way out. Nothing is typed in part.
func TestReplayRefusesASecondType_4084(t *testing.T) {
	testfw.Begin(t)
	add := func(h uint64) op4068 {
		return op4068{Kind: txn.OpAddEdgeH, Src: "a", Dst: "b", Weight: float64(h), Handle: h}
	}
	label := func(l string) op4068 { return op4068{Kind: txn.OpSetEdgeLabel, Src: "a", Dst: "b", Label: l} }
	for name, last := range map[string][]op4068{
		"on the pair":        {label("V")},
		"by a removal":       {{Kind: txn.OpRemoveEdge, Src: "a", Dst: "b"}},
		"by handle":          {{Kind: txn.OpSetEdgeLabelByHandle, Src: "a", Dst: "b", Handle: 1, Label: "V"}},
		"by handle, removal": {{Kind: txn.OpRemoveEdgeByHandle, Src: "a", Dst: "b", Handle: 2}},
	} {
		for _, window := range []int{1, 0} {
			o := openMigrated(t, build4068(t, nil, nil))
			err := migrate.ReplayOps(t.Context(), o.Paged(), nil, [][]op4068{{add(1), label("T")}, {add(2), label("U")}, last}, window)
			if !errors.Is(err, migrate.ErrTailNeedsOldRecovery) {
				t.Errorf("%s, window %d: %v, want ErrTailNeedsOldRecovery", name, window, err)
			}
			if err := o.CloseCtx(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// TestSecondTypeOfAPairInTheSnapshot_4084: the snapshot of testdata/pairs/second-type, written by
// v0.19.0 after AddEdge, SetEdgeLabel(K), SetEdgeLabel(M), AddEdge, holds the second relationship
// with the type M of the pair, and does not say that it could still get another one. The
// SetEdgeLabel(K) in the log gave it that, so the migration has to stop and leave the store.
func TestSecondTypeOfAPairInTheSnapshot_4084(t *testing.T) {
	testfw.Begin(t)
	dir := filepath.Join(t.TempDir(), "store")
	copyTree(t, filepath.Join("testdata", "pairs", "second-type"), dir)
	cfg := migrate.Config[string, int64]{Dir: dir, Codec: codec.String(), WeightCodec: codec.Int64Weight(), MemoryBytes: migrate.MinMemoryBytes}
	for range 2 { // the store stays as it was
		if _, err := migrate.Migrate(t.Context(), cfg); !errors.Is(err, migrate.ErrTailNeedsOldRecovery) {
			t.Fatalf("%v, want ErrTailNeedsOldRecovery", err)
		}
	}
}
