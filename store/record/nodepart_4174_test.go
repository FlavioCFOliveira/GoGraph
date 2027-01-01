package record_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Tests of the partial reads of a node and of the single copy of a body (rmp
// #4173, #4174, #4183): what is copied, that it equals the whole read, and that
// no mix of two versions is ever returned (rmp #3940).

func snap4174(t *testing.T, g *graph3940) *paged.ReadView[int, float64] {
	t.Helper()
	s := g.BeginRead()
	t.Cleanup(func() { g.EndRead(s) })
	return g.PagedView(s).(*paged.ReadView[int, float64])
}

// sameHead4174 reports a difference of the labels and dense types of two views.
func sameHead4174(got, want *record.NodeBody) error {
	if !slices.Equal(got.AppendLabels(nil), want.AppendLabels(nil)) || got.LabelCount() != want.LabelCount() {
		return fmt.Errorf("labels %v, want %v", got.AppendLabels(nil), want.AppendLabels(nil))
	}
	if got.DenseTypeCount() != want.DenseTypeCount() || got.DenseAll() != want.DenseAll() {
		return fmt.Errorf("%d dense types, want %d", got.DenseTypeCount(), want.DenseTypeCount())
	}
	for i := range want.DenseTypeCount() {
		if got.DenseType(i) != want.DenseType(i) {
			return fmt.Errorf("dense type %d is %d, want %d", i, got.DenseType(i), want.DenseType(i))
		}
	}
	return nil
}

// comparePart4174 compares the partial reads of node id at v with the whole one.
func comparePart4174(ctx context.Context, g *graph3940, v *paged.ReadView[int, float64], id uint64, types []uint32) error {
	c := g.Components()
	view, exists, err := c.Vis.Node(ctx, id, v.Snapshot(), new(record.VisBuffer))
	if err != nil {
		return err
	}
	var whole record.NodeBody
	if exists {
		if whole, err = view.Parse(c.Nodes.EntryBytes()); err != nil {
			return err
		}
	}
	b := new(record.VisBuffer)
	got, ok, err := c.Vis.NodeProps(ctx, id, v.Snapshot(), b)
	if err != nil || ok != exists {
		return fmt.Errorf("NodeProps: exists %t, want %t: %w", ok, exists, err)
	}
	if exists {
		gr, gc := got.PropsChain()
		wr, wc := whole.PropsChain()
		if !bytes.Equal(got.PropBlock(), whole.PropBlock()) || gr != wr || gc != wc {
			return fmt.Errorf("NodeProps: block %q, want %q", got.PropBlock(), whole.PropBlock())
		}
		if err := sameHead4174(got, &whole); err != nil {
			return fmt.Errorf("NodeProps: %w", err)
		}
	}
	if got, ok, err = c.Vis.NodeAdjacency(ctx, id, v.Snapshot(), b, types); err != nil || ok != exists {
		return fmt.Errorf("NodeAdjacency: exists %t, want %t: %w", ok, exists, err)
	}
	if !exists {
		return nil
	}
	if err := sameHead4174(got, &whole); err != nil {
		return fmt.Errorf("NodeAdjacency: %w", err)
	}
	if len(types) == 0 {
		if !bytes.Equal(got.Adjacency().Bytes(), whole.Adjacency().Bytes()) || got.Adjacency().GroupCount() != whole.Adjacency().GroupCount() {
			return fmt.Errorf("NodeAdjacency: %d groups, want %d", got.Adjacency().GroupCount(), whole.Adjacency().GroupCount())
		}
		return nil
	}
	for _, typ := range types {
		gg, gok := got.Adjacency().Group(typ)
		wg, wok := whole.Adjacency().Group(typ)
		if gok != wok || gg.Header() != wg.Header() {
			return fmt.Errorf("NodeAdjacency: group %d is %+v, %t; want %+v, %t", typ, gg.Header(), gok, wg.Header(), wok)
		}
		for _, d := range []record.Dir{record.DirOut, record.DirLoop, record.DirIn} {
			for i := range wg.Len(d) {
				if gg.Entry(d, i) != wg.Entry(d, i) {
					return fmt.Errorf("NodeAdjacency: entry %d of type %d, direction %d differs", i, typ, d)
				}
			}
		}
	}
	return nil
}

// TestPartialReadCopiesItsPart counts the words copied out of the run.
func TestPartialReadCopiesItsPart(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open3940(t)
	id := hub4172(ctx, t, g, 40)
	a := token4172(ctx, t, g, record.TokenRelType, "A")
	c, snap := g.Components(), snap4174(t, g).Snapshot()
	rec, err := c.Nodes.Read(ctx, id, new(record.NodeBuffer))
	must3940(t, err)
	whole, err := rec.Parse(c.Nodes.EntryBytes())
	must3940(t, err)
	const head = record.NodeBodyHeaderBytes + 8 // one label
	props := (len(whole.PropBlock()) + 7) &^ 7
	adj := len(whole.Adjacency().Bytes())
	if len(rec.Body) != head+props+adj {
		t.Fatalf("body of %d bytes: %d, %d and %d", len(rec.Body), head, props, adj)
	}
	b := new(record.VisBuffer)
	for _, tc := range []struct {
		name string
		read func() (bool, error)
		want int
	}{
		{"labels", func() (bool, error) { _, ok, err := c.Vis.NodeLabels(ctx, id, snap, b); return ok, err }, head},
		{"properties", func() (bool, error) { _, ok, err := c.Vis.NodeProps(ctx, id, snap, b); return ok, err }, head + props},
		{"every type", func() (bool, error) { _, ok, err := c.Vis.NodeAdjacency(ctx, id, snap, b, nil); return ok, err }, head + adj},
		// The header of the group of the other type is copied over by the next
		// one, or left behind the last: one word at most.
		{"one type", func() (bool, error) { _, ok, err := c.Vis.NodeAdjacency(ctx, id, snap, b, []uint32{a}); return ok, err }, head + adj/2 + 8},
	} {
		record.FillRuns(b)
		if ok, err := tc.read(); err != nil || !ok {
			t.Fatalf("%s: %v, %v", tc.name, ok, err)
		}
		if got := 8 * record.CopiedWords(b); got != tc.want {
			t.Errorf("%s: %d bytes of the body copied, want %d of %d", tc.name, got, tc.want, len(rec.Body))
		}
	}
}

// TestPartialReadEqualsWholeRead compares both reads on random nodes, in the slot
// and in runs, with dense types and chained sections, at every snapshot taken
// while they changed.
func TestPartialReadEqualsWholeRead(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	ctx := t.Context()
	for _, m := range denseModes {
		t.Run(m.name, func(t *testing.T) {
			g := openDense(t, m)
			const nodes = 12
			var ids []uint64
			views := make([]*paged.ReadView[int, float64], 0, 12)
			commit3940(ctx, t, g, func(tx *tx3940) error {
				for range nodes {
					id, err := tx.CreateNode(ctx, nil, nil)
					if err != nil {
						return err
					}
					ids = append(ids, id)
				}
				for _, typ := range []string{"T0", "T1", "T2", "T3"} {
					if _, err := tx.CreateRel(ctx, ids[0], ids[1], typ, 1, nil); err != nil {
						return err
					}
				}
				return nil
			})
			types := make([]uint32, 0, 4)
			for i := range 4 {
				types = append(types, token4172(ctx, t, g, record.TokenRelType, fmt.Sprintf("T%d", i)))
			}
			for range 12 {
				commit3940(ctx, t, g, func(tx *tx3940) error {
					for range 20 {
						id := ids[r.IntN(nodes)]
						var err error
						switch r.IntN(5) {
						case 0:
							_, err = tx.AddLabel(ctx, id, fmt.Sprintf("L%d", r.IntN(6)))
						case 1:
							_, err = tx.RemoveNodeProperty(ctx, id, fmt.Sprintf("p%d", r.IntN(6)))
						case 2:
							n := []int{0, 5, 30, 300, 5000}[r.IntN(5)]
							err = tx.SetNodeProperty(ctx, id, fmt.Sprintf("p%d", r.IntN(6)), value.StringValue(strings.Repeat("v", n)))
						default:
							typ := fmt.Sprintf("T%d", r.IntN(4))
							for range 1 + r.IntN(40) {
								if _, err = tx.CreateRel(ctx, id, ids[r.IntN(nodes)], typ, r.Float64(), nil); err != nil {
									break
								}
							}
						}
						if err != nil {
							return err
						}
					}
					return nil
				})
				views = append(views, snap4174(t, g))
			}
			for i, v := range views {
				for _, id := range append(slices.Clone(ids), 1<<20) {
					for _, want := range [][]uint32{nil, {types[r.IntN(4)]}, {types[3], types[1], types[3]}, {1 << 30}} {
						if err := comparePart4174(ctx, g, v, id, want); err != nil {
							t.Fatalf("snapshot %d, node %d, types %v: %v", i, id, want, err)
						}
					}
				}
			}
		})
	}
}

// parts4174 are the partial reads with a check of what they return for a node of
// hub4172 or node3940: the committed value of p, or the committed relationships.
func parts4174(ctx context.Context, g *graph3940, rels int, typ uint32) map[string]func(*paged.ReadView[int, float64], uint64) error {
	vis := g.Components().Vis
	adjacency := func(v *paged.ReadView[int, float64], id uint64, types []uint32) error {
		b, ok, err := vis.NodeAdjacency(ctx, id, v.Snapshot(), new(record.VisBuffer), types)
		if err != nil || !ok {
			return fmt.Errorf("exists %t, %w", ok, err)
		}
		if grp, _ := b.Adjacency().Group(typ); grp.Header().Count() != rels {
			return fmt.Errorf("%d relationships, want %d", grp.Header().Count(), rels)
		}
		return nil
	}
	return map[string]func(*paged.ReadView[int, float64], uint64) error{
		"properties": func(v *paged.ReadView[int, float64], id uint64) error {
			b, ok, err := vis.NodeProps(ctx, id, v.Snapshot(), new(record.VisBuffer))
			if err != nil || !ok {
				return fmt.Errorf("exists %t, %w", ok, err)
			}
			if !bytes.Contains(b.PropBlock(), []byte(committed3940)) || b.LabelCount() != 1 {
				return fmt.Errorf("%d labels, block %q", b.LabelCount(), b.PropBlock())
			}
			return nil
		},
		"every type": func(v *paged.ReadView[int, float64], id uint64) error { return adjacency(v, id, nil) },
		"one type":   func(v *paged.ReadView[int, float64], id uint64) error { return adjacency(v, id, []uint32{typ}) },
	}
}

// relIDs4174 returns the relationships of node id that tx sees.
func relIDs4174(ctx context.Context, g *graph3940, tx *tx3940, id uint64) (ids []uint64, err error) {
	tc := g.Kernel().RelTraversalCursor()
	defer tc.Close()
	tc.Init(ctx, tx.Snapshot(), id, record.Outgoing, nil)
	for tc.Next() {
		ids = append(ids, tc.RelID())
	}
	return ids, tc.Err()
}

// writes4174 are writes that rewrite the run of a node of hub4172 in place.
func writes4174(ctx context.Context, g *graph3940) map[string]func(id uint64) func(*tx3940) error {
	return map[string]func(id uint64) func(*tx3940) error{
		"equal length": func(id uint64) func(*tx3940) error { return set3940(ctx, id, "p", rolledBack3940) },
		"other length": func(id uint64) func(*tx3940) error { return set3940(ctx, id, "p", shorter3940) },
		"labels":       func(id uint64) func(*tx3940) error { return relabel3940(ctx, id) },
		"relationship": func(id uint64) func(*tx3940) error {
			return func(tx *tx3940) error {
				nbrs, err := relIDs4174(ctx, g, tx, id)
				if err == nil {
					err = tx.DeleteRel(ctx, nbrs[0])
				}
				return err
			}
		},
	}
}

// TestPartialReadDuringRolledBackRewrite disturbs each copy of a partial read in
// turn: by a write in place before it and its rollback after it; by a write after
// it, which the next piece meets; and by a write that ends before the next piece,
// which then finds the bytes it expects under another version.
func TestPartialReadDuringRolledBackRewrite(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open3940(t)
	const rels = 3
	commit3940(ctx, t, g, relabel3940(ctx, hub4172(ctx, t, g, rels))) // creates token M
	typ := token4172(ctx, t, g, record.TokenRelType, "A")
	for wname, write := range writes4174(ctx, g) {
		for rname, read := range parts4174(ctx, g, rels, typ) {
			for _, when := range []string{"around", "after", "between"} {
				t.Run(wname+"/"+rname+"/"+when, func(t *testing.T) {
					eachRunCopy(t, g, func(arm func(uint64, func(), func())) {
						id := hub4172(ctx, t, g, rels)
						v := snap4174(t, g)
						var tx *tx3940
						begin := func() { tx = begin3940(ctx, t, g, write(id)) }
						undo := func() { must3940(t, tx.Rollback(ctx)); tx = nil }
						switch when {
						case "around":
							arm(id, begin, undo)
						case "after":
							arm(id, func() {}, begin)
						case "between":
							arm(id, func() {}, func() { begin(); undo() })
						}
						if err := read(v, id); err != nil {
							t.Error(err)
						}
						record.SetOnRunCopy(g.Components().Nodes, nil)
						if tx != nil {
							undo()
						}
					})
				})
			}
		}
	}
}

// TestPartialReadOfOlderVersionRewritten: the run of an older version is
// rewritten in place, after the write that replaced the version was rolled back,
// before or between the pieces of a partial read.
func TestPartialReadOfOlderVersionRewritten(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open3940(t)
	const rels = 3
	commit3940(ctx, t, g, relabel3940(ctx, hub4172(ctx, t, g, rels)))
	typ := token4172(ctx, t, g, record.TokenRelType, "A")
	for wname, write := range writes4174(ctx, g) {
		for rname, read := range parts4174(ctx, g, rels, typ) {
			for _, before := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%s/before=%t", wname, rname, before), func(t *testing.T) {
					eachRunCopy(t, g, func(arm func(uint64, func(), func())) {
						id := hub4172(ctx, t, g, rels)
						v := snap4174(t, g)
						inFlight := moved3940(ctx, t, g, id, set3940(ctx, id, "grow", strings.Repeat("c", 900)))
						rewrite := func() {
							must3940(t, inFlight.Rollback(ctx))
							inFlight = begin3940(ctx, t, g, write(id))
						}
						if before {
							arm(id, rewrite, func() {})
						} else {
							arm(id, func() {}, rewrite)
						}
						if err := read(v, id); err != nil {
							t.Error(err)
						}
						record.SetOnRunCopy(g.Components().Nodes, nil)
						must3940(t, inFlight.Rollback(ctx))
					})
				})
			}
		}
	}
}

// TestPartialReadBesideRollbacks reads parts of a node while other goroutines
// rewrite its run in place and roll back, and change a neighbour on its pages.
func TestPartialReadBesideRollbacks(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open3940(t)
	const rels = 20
	id, beside := hub4172(ctx, t, g, rels), node3940(ctx, t, g)
	commit3940(ctx, t, g, relabel3940(ctx, hub4172(ctx, t, g, rels)))
	typ := token4172(ctx, t, g, record.TokenRelType, "A")
	v := snap4174(t, g)
	var writers, readers sync.WaitGroup
	var stop atomic.Bool
	fail := func(what string, err error) {
		if err != nil {
			stop.Store(true)
			t.Errorf("%s: %v", what, err)
		}
	}
	rounds := atomic.Int64{}
	writers.Go(func() {
		ws := writes4174(ctx, g)
		for !stop.Load() {
			for name, write := range ws {
				tx, err := g.Begin(ctx)
				if err == nil {
					err = write(id)(tx)
					err = errors.Join(err, tx.Rollback(ctx))
				}
				fail("writer, "+name, err)
			}
			rounds.Add(1)
		}
	})
	writers.Go(func() {
		for !stop.Load() {
			_, err := g.UpdateTS(ctx, set3940(ctx, beside, "p", rolledBack3940))
			fail("neighbour", err)
		}
	})
	for name, read := range parts4174(ctx, g, rels, typ) {
		readers.Go(func() {
			for i := 0; (i < 3000 || rounds.Load() < 20) && !stop.Load(); i++ {
				fail(name, read(v, id))
				if i%64 == 0 {
					runtime.Gosched()
				}
			}
		})
	}
	readers.Wait()
	stop.Store(true)
	writers.Wait()
}

// TestPartialReadPiecesOfOnePageVersion: the pieces of a partial read are one
// version of the page. A writer holds the page's latch, overwrites the bytes of
// the run and puts them back before it lets go, over and over, while the page of
// the node stays as it is: nothing but the version of the run's page tells a
// reader that it met bytes that no version had, as when eviction gives the frame
// to another page.
func TestPartialReadPiecesOfOnePageVersion(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open3940(t)
	const rels = 60
	id := hub4172(ctx, t, g, rels)
	typ := token4172(ctx, t, g, record.TokenRelType, "A")
	v, c := snap4174(t, g), g.Components()
	f, _ := group4172(ctx, t, g, id, typ)
	rec, err := c.Nodes.Read(ctx, id, new(record.NodeBuffer))
	must3940(t, err)
	first := int(rec.Slot.DynRef.Offset())/8 + record.DynRunHeaderBytes/8
	sound := make([]uint64, len(rec.Body)/8)
	c.Arena.CopyWords(f, first, sound)
	other := make([]uint64, len(sound))
	for i, w := range sound {
		other[i] = ^w
	}
	must3940(t, c.Frames.ExclusiveAcquire(ctx, f))
	c.Frames.ExclusiveRelease(f)

	var stop atomic.Bool
	var writer, readers sync.WaitGroup
	writer.Go(func() {
		for !stop.Load() {
			if err := c.Frames.ExclusiveAcquire(ctx, f); err != nil {
				t.Error(err)
				return
			}
			c.Arena.StoreWords(f, first, other)
			c.Arena.StoreWords(f, first, sound)
			c.Frames.ExclusiveRelease(f)
			for range 200 { // let readers begin
				_ = stop.Load()
			}
		}
	})
	for name, read := range parts4174(ctx, g, rels, typ) {
		readers.Go(func() {
			for i := 0; i < 20000 && !stop.Load(); i++ {
				if err := read(v, id); err != nil {
					stop.Store(true)
					t.Errorf("%s, read %d: %v", name, i, err)
				}
			}
		})
	}
	readers.Wait()
	stop.Store(true)
	writer.Wait()
}

// relRead4183 commits a relationship with property p in a run and returns a read
// of it at a snapshot taken now.
func relRead4183(ctx context.Context, t *testing.T, g *graph3940, n int) (id uint64, read func() error) {
	t.Helper()
	want := strings.Repeat("a", n)
	commit3940(ctx, t, g, func(tx *tx3940) error {
		node, err := tx.CreateNode(ctx, nil, nil)
		if err == nil {
			id, err = tx.CreateRel(ctx, node, node, "T", 1, []paged.Property{{Key: "p", Value: value.StringValue(want)}})
		}
		return err
	})
	v := snap4174(t, g)
	return id, func() error {
		rec, ok, err := g.Components().Vis.Rel(ctx, id, v.Snapshot(), new(record.VisBuffer))
		if err != nil || !ok {
			return fmt.Errorf("exists %t, %w", ok, err)
		}
		if !strings.Contains(string(rec.Props), want) {
			return fmt.Errorf("relationship without its committed value: %q", rec.Props)
		}
		return nil
	}
}

// TestRelationshipReadDuringRollback is the test of rmp #3940 for relationships:
// each copy of the run of a relationship is disturbed by a write before it and
// its rollback after it, by a write alone, and by both between copy and check.
func TestRelationshipReadDuringRollback(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open3940(t)
	dyn := g.Components().Dyn
	t.Cleanup(func() { record.SetOnStep(dyn, nil) })
	for _, n := range []int{200, 1000} { // within the first piece of the run, and beyond it
		for _, when := range []string{"around", "after", "between"} {
			t.Run(fmt.Sprintf("%d bytes/%s", n, when), func(t *testing.T) {
				for k := range maxCopies3940 {
					id, read := relRead4183(ctx, t, g, n)
					var tx *tx3940
					begin := func() {
						tx = begin3940(ctx, t, g, func(tx *tx3940) error {
							return tx.SetRelProperty(ctx, id, "p", value.StringValue(strings.Repeat("b", n)))
						})
					}
					undo := func() { must3940(t, tx.Rollback(ctx)); tx = nil }
					copies, busy, fired := 0, false, false
					record.SetOnStep(dyn, func(at record.Step, got uint64) {
						if got != id || busy || at != record.StepRelRun && at != record.StepRelRunCopied {
							return
						}
						busy = true // the write reads the relationship itself
						defer func() { busy = false }()
						copied := at == record.StepRelRunCopied
						if copies == k {
							fired = true
							switch {
							case !copied && when == "around":
								begin()
							case copied && when == "around":
								undo()
							case copied && when == "after":
								begin()
							case copied && when == "between":
								begin()
								undo()
							}
						}
						if copied {
							copies++
						}
					})
					err := read()
					record.SetOnStep(dyn, nil)
					if tx != nil {
						undo()
					}
					if err != nil {
						t.Fatalf("copy %d disturbed: %v", k, err)
					}
					if !fired {
						if k == 0 {
							t.Fatal("the read copied no run")
						}
						return
					}
				}
				t.Fatalf("a read copied the run more than %d times", maxCopies3940)
			})
		}
	}
}

// TestRelationshipReadBounded: when every optimistic attempt is hit, the read
// ends all the same, with a copy under the latch of the relationship's page.
func TestRelationshipReadBounded(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open3940(t)
	dyn := g.Components().Dyn
	id, read := relRead4183(ctx, t, g, 200)
	const optimistic = 4 // attempts before the latched copy
	copies, busy := 0, false
	var tx *tx3940 // in flight after an odd number of copies
	record.SetOnStep(dyn, func(at record.Step, got uint64) {
		if got != id || busy || at != record.StepRelRunCopied {
			return
		}
		copies++
		if copies > optimistic {
			return // latched: a write would wait for this goroutine
		}
		busy = true
		defer func() { busy = false }()
		if tx != nil {
			must3940(t, tx.Rollback(ctx))
			tx = nil
			return
		}
		tx = begin3940(ctx, t, g, func(tx *tx3940) error {
			return tx.SetRelProperty(ctx, id, "p", value.StringValue(rolledBack3940))
		})
	})
	t.Cleanup(func() { record.SetOnStep(dyn, nil) })
	if err := read(); err != nil {
		t.Error(err)
	}
	if copies != optimistic+1 {
		t.Errorf("the read copied the run %d times, want %d", copies, optimistic+1)
	}
}

// TestBodyIsReadInPlace: a body is not copied out of the buffer its words were
// copied into, for every length around a word, and when the buffer is used again.
func TestBodyIsReadInPlace(t *testing.T) {
	testfw.Begin(t)
	const maxBody = record.MaxNodeBodyBytes
	run := make([]uint64, (record.DynRunHeaderBytes+maxBody)/8)
	for _, n := range []int{maxBody, 0, 1, 7, 8, 9, maxBody - 1, 15, 16} {
		for i := range run {
			run[i] = 0
			for j := range 8 {
				run[i] |= uint64(byte(i*8+j+n)) << (8 * j)
			}
		}
		body := record.RunPayload(run, n)
		if len(body) != n || cap(body) != n {
			t.Fatalf("%d bytes: length %d, capacity %d", n, len(body), cap(body))
		}
		for i, c := range body {
			if c != byte(record.DynRunHeaderBytes+i+n) {
				t.Fatalf("%d bytes: byte %d is %d", n, i, c)
			}
		}
		if n > 0 && unsafe.SliceData(body) != (*byte)(unsafe.Pointer(&run[record.DynRunHeaderBytes/8])) { //nolint:gosec // G103: only compares addresses
			t.Fatalf("%d bytes: the body was copied", n)
		}
	}
	if size, two := unsafe.Sizeof(record.NodeBuffer{}), uintptr(2*maxBody); size >= two {
		t.Errorf("a node buffer of %d bytes has room for a second body", size)
	}
	if size, two := unsafe.Sizeof(record.RelBuffer{}), uintptr(2*maxBody); size >= two {
		t.Errorf("a relationship buffer of %d bytes has room for a second body", size)
	}
}
