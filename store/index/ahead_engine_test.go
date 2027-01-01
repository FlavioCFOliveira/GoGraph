package index_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// neverAgain4059 is a number of values so large that none returns. An entry that purge has
// forgotten then stays; with few values the purge of a later version with the same one removes it.
const neverAgain4059 = 1 << 40

// hot4059 are a few nodes with one relationship each, all changed without pause.
type hot4059 struct {
	nodes, rels []uint64
	values      int64 // the number of values their property takes
}

// value4059 returns value n: numbers, short texts, and texts that a record keeps in a chain.
func value4059(n int64) value.PropertyValue {
	switch n % 4 {
	case 1:
		return value.StringValue(fmt.Sprintf("%d %0300d", n, 0))
	case 2:
		return value.StringValue(fmt.Sprintf("%d %09000d", n, 0))
	}
	return value.Int64Value(n)
}

// change makes one change to entity i in tx.
func (h *hot4059) change(ctx context.Context, tx *paged.Tx[int, float64], r *rand.Rand, i int) error {
	v := value4059(r.Int64N(h.values))
	switch op := r.IntN(24); {
	case op >= 20: // the indexed value stays, its place may change
		return tx.SetNodeProperty(ctx, h.nodes[i], "w", value.StringValue(strings.Repeat("w", r.IntN(12_000))))
	case op < 10:
		return tx.SetNodeProperty(ctx, h.nodes[i], "v", v)
	case op < 15:
		return tx.SetRelProperty(ctx, h.rels[i], "v", v)
	case op < 16:
		_, err := tx.RemoveNodeProperty(ctx, h.nodes[i], "v")
		return err
	case op < 17:
		_, err := tx.RemoveLabel(ctx, h.nodes[i], "X")
		return err
	default:
		_, err := tx.AddLabel(ctx, h.nodes[i], "X")
		return err
	}
}

// differ4059 compares at snapshot s what the index of ent finds with the records, "" when equal.
func differ4059(ctx context.Context, g *graphT, h *hot4059, snap *paged.Snapshot, ent index.Entity, token, key uint32) (string, error) {
	rv, ok := g.PagedView(snap).(*paged.ReadView[int, float64])
	if !ok {
		return "", errors.New("no view of the snapshot")
	}
	s, k := rv.Snapshot(), g.Kernel()
	idx, ok := k.FindIndex(s, ent, token, key)
	if !ok {
		return "", nil
	}
	want := map[int64][]uint64{}
	ids := h.nodes
	if ent == index.EntityRel {
		ids = h.rels
	}
	pc := k.PropertyCursor()
	defer pc.Close()
	take := func(id uint64) error {
		found, err := pc.Find(key)
		if err != nil || !found {
			return err
		}
		v, err := pc.Value()
		n, isInt := v.Int64()
		if text, _ := v.String(); !isInt {
			_, _ = fmt.Sscanf(text, "%d ", &n) // value4059
		}
		want[n] = append(want[n], id)
		return err
	}
	if ent == index.EntityRel {
		rc := k.RelCursor()
		defer rc.Close()
		for rc.Scan(ctx, s, 0, 0); rc.Next(); {
			if err := errors.Join(rc.Properties(pc), take(rc.ID())); err != nil {
				return "", err
			}
		}
		if err := rc.Err(); err != nil {
			return "", err
		}
	} else {
		nc := k.NodeCursor()
		defer nc.Close()
		for nc.Scan(ctx, s, 0, 0); nc.Next(); {
			has, err := nc.HasLabel(token)
			if err != nil {
				return "", err
			}
			if has {
				if err := errors.Join(nc.Properties(pc), take(nc.ID())); err != nil {
					return "", err
				}
			}
		}
		if err := nc.Err(); err != nil {
			return "", err
		}
	}

	sc := k.IndexSeekCursor()
	defer sc.Close()
	asked := maps.Keys(want)
	if h.values < neverAgain4059 { // the values that no entity has, too
		asked = func(yield func(int64) bool) {
			for v := range h.values {
				if !yield(v) {
					return
				}
			}
		}
	}
	for v := range asked {
		var got []uint64
		for sc.SeekEqual(ctx, s, idx, value4059(v)); sc.Next(); {
			got = append(got, sc.ID())
		}
		if err := sc.Err(); err != nil {
			return "", err
		}
		slices.Sort(got)
		slices.Sort(want[v])
		if !slices.Equal(got, want[v]) {
			return fmt.Sprintf("entity kind %d of %d, value %d at %d: the index finds %v, the records say %v", ent, len(ids), v, s.StartTS, got, want[v]), nil
		}
	}
	return "", nil
}

// drainPurge waits until purge has nothing left.
func drainPurge(t *testing.T, g *graphT) {
	t.Helper()
	p := g.Components().Purger
	awaitPurged(t, g, g.Components().Clock.ReadTS())
	for deadline := time.Now().Add(30 * time.Second); p.Stats().History > 0; time.Sleep(time.Millisecond) {
		p.Notify()
		if time.Now().After(deadline) {
			t.Fatalf("purge does not end: %+v", p.Stats())
		}
	}
}

// TestPurgeWithLittleMemory_4059 changes a few entities without pause, by short transactions and
// by long ones that write an entity many times and stay open, beside snapshots that open and
// close in any order, while purge may keep next to nothing of what it has read. At every
// snapshot the indexes find what the records say, and in the end no entry is left over.
//
// It needs more than one processor to meet a rollback that ends in the middle of a walk of purge
// (TestPurgeWhileTheHeadRollsBack forces that one): with one, a green run says nothing about it.
func TestPurgeWithLittleMemory_4059(t *testing.T) {
	steps := 250
	if testfw.Layer() >= testfw.Soak {
		steps = 30_000
	}
	for _, memory := range []int{1, 20, 300, 0} {
		t.Run(fmt.Sprint("memory ", memory), func(t *testing.T) {
			env := testfw.Begin(t)
			ctx, r, dir := t.Context(), env.Rand(), t.TempDir()
			o := openDisk(t, dir)
			g := o.Paged()
			x := g.Components().Indexes
			index.SetPurgeMemoryForTest(x, memory)
			h := &hot4059{values: []int64{3, 12, 500, neverAgain4059}[r.IntN(4)]}
			update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
				for range 1 + r.IntN(4) {
					n, err := tx.CreateNode(ctx, []string{"X"}, nil)
					if err != nil {
						return err
					}
					e, err := tx.CreateRel(ctx, n, n, "X", 1, nil)
					if err != nil {
						return err
					}
					h.nodes, h.rels = append(h.nodes, n), append(h.rels, e)
				}
				return h.change(ctx, tx, r, 0)
			})
			token := func(kind record.TokenKind, name string) uint32 {
				var id uint32
				update(ctx, t, g, func(tx *paged.Tx[int, float64]) error { // so that it exists
					return errors.Join(tx.SetNodeProperty(ctx, h.nodes[0], "v", value.Int64Value(0)), tx.SetRelProperty(ctx, h.rels[0], "v", value.Int64Value(0)))
				})
				id, ok, err := g.Tokens().Lookup(ctx, kind, name)
				if err != nil || !ok {
					t.Fatal(name, ok, err)
				}
				return id
			}
			key := token(record.TokenPropKey, "v")
			tokens := map[index.Entity]uint32{index.EntityNode: token(record.TokenLabel, "X"), index.EntityRel: token(record.TokenRelType, "X")}
			for i, spec := range []paged.IndexSpec{{Entity: record.SchemaNodes, Kind: 2}, {Entity: record.SchemaRelationships, Kind: 4}} {
				spec.Name, spec.Token, spec.PropKey = fmt.Sprint("x", i), "X", "v"
				if _, err := g.CreateIndex(ctx, spec); err != nil {
					t.Fatal(err)
				}
			}
			type held struct {
				s   *paged.Snapshot
				end func()
			}
			var open []held
			compare := func(step int) {
				for _, s := range open {
					for ent, tok := range tokens {
						if diff, err := differ4059(ctx, g, h, s.s, ent, tok, key); err != nil || diff != "" {
							t.Fatalf("step %d, %d snapshots: %s %v", step, len(open), diff, err)
						}
					}
				}
			}
			var long *paged.Tx[int, float64]
			on := 0
			end := func() {
				if long == nil {
					return
				}
				if r.IntN(2) == 0 {
					if err := long.Commit(ctx); err != nil {
						t.Fatal(err)
					}
				} else if err := long.Rollback(ctx); err != nil {
					t.Fatal(err)
				}
				long = nil
			}
			defer func() {
				if long != nil {
					_ = long.Rollback(context.WithoutCancel(ctx)) // after a failure
				}
				for _, s := range open {
					s.end()
				}
			}()
			for i := range steps {
				if long == nil && r.IntN(40) == 0 {
					var err error
					if long, err = g.Begin(ctx); err != nil {
						t.Fatal(err)
					}
					on = r.IntN(len(h.nodes))
				}
				switch op := r.IntN(100); {
				case long != nil && op < 40:
					for range 1 + r.IntN(30) {
						long.NextStatement()
						if err := h.change(ctx, long, r, on); err != nil {
							if !errors.Is(err, mvcc.ErrSerializationConflict) {
								t.Fatal(err)
							}
							if err := long.Rollback(ctx); err != nil {
								t.Fatal(err)
							}
							long = nil
							break
						}
					}
				case long != nil && op < 43:
					end()
				case op < 88:
					onPurpose := errors.New("rolled back on purpose")
					err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
						for range 1 + r.IntN(4) {
							e := r.IntN(len(h.nodes))
							if long != nil && e == on {
								continue // it would wait for the writer
							}
							tx.NextStatement()
							if err := h.change(ctx, tx, r, e); err != nil {
								return err
							}
						}
						if r.IntN(5) == 0 {
							return onPurpose
						}
						return nil
					})
					if err != nil && !errors.Is(err, onPurpose) {
						t.Fatal(err)
					}
				case op < 91 && len(open) < 4:
					s := g.BeginRead()
					var once sync.Once
					open = append(open, held{s, func() { once.Do(func() { g.EndRead(s) }) }})
				case op < 93 && len(open) > 0:
					n := 0
					if r.IntN(3) == 0 {
						n = r.IntN(len(open))
					}
					open[n].end()
					open = slices.Delete(open, n, n+1)
				case op < 96:
					compare(i)
				}
			}
			compare(steps)
			end()
			for _, s := range open {
				s.end()
			}
			open = nil
			update(ctx, t, g, func(tx *paged.Tx[int, float64]) error { _, err := tx.CreateNode(ctx, nil, nil); return err })
			drainPurge(t, g)
			if err := o.CloseCtx(ctx); err != nil {
				t.Fatal(err)
			}
			rep, err := storecheck.Check(ctx, storecheck.Input{FS: pagefile.NewOSFS(nil), WALFS: faultfs.OSWALFS{}, Dir: dir}, storecheck.LevelCrossRef)
			if err != nil || !rep.OK() {
				t.Errorf("the closed store: %v, %v", rep, err)
			}
		})
	}
}

// TestManyVersionsByOneTransaction_4059: one transaction changes an indexed value, a UNIQUE value,
// a text and a label of a node again and again. Purge skipped the versions that had more newer
// ones than it walked, for good: their entries and texts stayed, also when the node was deleted
// and its id used again. The memory purge may use must not matter.
func TestManyVersionsByOneTransaction_4059(t *testing.T) {
	n := 500
	if testfw.Layer() >= testfw.Soak {
		n = 70_000 // more than purge walked
	}
	for _, memory := range []int{1, 100, 0} {
		t.Run(fmt.Sprint("memory ", memory), func(t *testing.T) {
			testfw.Begin(t)
			ctx, dir := t.Context(), t.TempDir()
			o := openDisk(t, dir)
			index.SetPurgeMemoryForTest(o.Paged().Components().Indexes, memory)
			g := o.Paged()
			if _, err := g.CreateIndex(ctx, paged.IndexSpec{Name: "ix", Token: "A", PropKey: "v", Entity: record.SchemaNodes, Kind: 2}); err != nil {
				t.Fatal(err)
			}
			if _, err := g.CreateConstraint(ctx, paged.ConstraintSpec{Name: "cu", Token: "A", PropKey: "u", Entity: record.SchemaNodes, Kind: index.ConstraintUnique}); err != nil {
				t.Fatal(err)
			}
			// check waits for purge, closes the store, checks it and opens it again.
			check := func(when string) {
				t.Helper()
				update(ctx, t, g, func(tx *paged.Tx[int, float64]) error { _, err := tx.CreateNode(ctx, nil, nil); return err })
				awaitPurged(t, g, g.Components().Clock.ReadTS())
				if err := o.CloseCtx(ctx); err != nil {
					t.Fatal(err)
				}
				rep, err := storecheck.Check(ctx, storecheck.Input{FS: pagefile.NewOSFS(nil), WALFS: faultfs.OSWALFS{}, Dir: dir}, storecheck.LevelCrossRef)
				if err != nil || !rep.OK() {
					t.Fatalf("%s: %v, %v", when, rep, err)
				}
				o = openDisk(t, dir)
				g = o.Paged()
				index.SetPurgeMemoryForTest(g.Components().Indexes, memory)
			}
			var id uint64
			update(ctx, t, g, func(tx *paged.Tx[int, float64]) (err error) {
				id, err = tx.CreateNode(ctx, []string{"A"}, []paged.Property{{Key: "u", Value: value.Int64Value(-1)}})
				return err
			})
			update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
				for i := range n {
					tx.NextStatement()
					label := tx.AddLabel
					if i%2 == 1 {
						label = tx.RemoveLabel
					}
					_, err := label(ctx, id, "Even")
					if err := errors.Join(err, tx.SetNodeProperty(ctx, id, "v", value.Int64Value(int64(i))), tx.SetNodeProperty(ctx, id, "u", value.Int64Value(int64(i))),
						tx.SetNodeProperty(ctx, id, "s", value.StringValue(fmt.Sprintf("%01100d", i)))); err != nil {
						return err
					}
				}
				return nil
			})
			check("after the changes")
			update(ctx, t, g, func(tx *paged.Tx[int, float64]) error { return tx.DetachDeleteNode(ctx, id) })
			check("after the deletion")
			update(ctx, t, g, func(tx *paged.Tx[int, float64]) error { // the id and the values are used again
				for i := range 300 {
					if _, err := tx.CreateNode(ctx, []string{"A"}, []paged.Property{{Key: "v", Value: value.Int64Value(int64(i))}, {Key: "u", Value: value.Int64Value(int64(i))}}); err != nil {
						return err
					}
				}
				return nil
			})
			check("after new nodes")
			if err := o.CloseCtx(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestLagDuringAPass_4064 stops purge in the middle of a pass, in the re-check of a rolled-back
// write, and commits more: the lag has to show them, although no pass has ended.
func TestLagDuringAPass_4064(t *testing.T) {
	testfw.Begin(t)
	ctx, g := t.Context(), openGraph(t)
	var id uint64
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) (err error) {
		id, err = tx.CreateNode(ctx, []string{"L"}, nil)
		return err
	})
	c := g.Components()
	reached, release := make(chan struct{}), make(chan struct{})
	var once, let sync.Once
	index.SetRecheckHookForTest(c.Indexes, func() func() {
		once.Do(func() { close(reached) })
		<-release
		return func() {}
	})
	defer index.SetRecheckHookForTest(c.Indexes, nil)
	defer let.Do(func() { close(release) })
	hold := view(ctx, t, g)
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error { _, err := tx.RemoveLabel(ctx, id, "L"); return err })
	onPurpose := errors.New("rolled back on purpose")
	if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error { // the entry is still there
		if _, err := tx.AddLabel(ctx, id, "L"); err != nil {
			return err
		}
		return onPurpose
	}); !errors.Is(err, onPurpose) {
		t.Fatal(err)
	}
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error { _, err := tx.CreateNode(ctx, nil, nil); return err })
	hold.Close()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(time.Millisecond) {
		c.Purger.Notify()
		select {
		case <-reached:
		default:
			if time.Now().After(deadline) {
				t.Fatalf("purge does not come to the re-check: %+v", c.Purger.Stats())
			}
			continue
		}
		break
	}
	const commits = 30
	for range commits {
		update(ctx, t, g, func(tx *paged.Tx[int, float64]) error { _, err := tx.CreateNode(ctx, nil, nil); return err })
	}
	if st := c.Purger.Stats(); st.LagTS < commits || st.History == 0 {
		t.Errorf("in the middle of a pass and %d commits later the lag is %d, the history %d", commits, st.LagTS, st.History)
	}
	let.Do(func() { close(release) })
	index.SetRecheckHookForTest(c.Indexes, nil)
	awaitPurged(t, g, c.Clock.ReadTS())
}

// TestPurgeKeepsWhatAnOpenTransactionReads_4059: a transaction takes a view of itself and goes on
// changing the node it wrote. Purge of older versions with the same values must leave the entries
// that only an older version of the open transaction still holds: the view finds the node by them.
func TestPurgeKeepsWhatAnOpenTransactionReads_4059(t *testing.T) {
	testfw.Begin(t)
	ctx, g := t.Context(), openGraph(t)
	var id uint64
	set := func(v int64) func(tx *paged.Tx[int, float64]) error {
		return func(tx *paged.Tx[int, float64]) error { return tx.SetNodeProperty(ctx, id, "v", value.Int64Value(v)) }
	}
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) (err error) {
		id, err = tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "v", Value: value.Int64Value(-1)}})
		return err
	})
	if _, err := g.CreateIndex(ctx, paged.IndexSpec{Name: "x", Token: "L", PropKey: "v", Entity: record.SchemaNodes, Kind: 2}); err != nil {
		t.Fatal(err)
	}
	const values = 40
	hold := view(ctx, t, g)
	for v := range int64(values) {
		update(ctx, t, g, set(v))
	}
	update(ctx, t, g, set(-2))
	ts := g.Components().Clock.ReadTS()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }() // reports the end below
	type own struct {
		v int64
		s mvcc.Snapshot
	}
	views := make([]own, 0, values)
	for v := range int64(values) {
		tx.NextStatement()
		if err := set(v)(tx); err != nil {
			t.Fatal(err)
		}
		at := tx.Snapshot()
		at.CID = tx.NextStatement() // what the next statement reads
		views = append(views, own{v, at})
	}
	tx.NextStatement()
	if err := set(-3)(tx); err != nil {
		t.Fatal(err)
	}
	hold.Close()
	awaitPurged(t, g, ts-1)
	idx, ok := g.Kernel().FindIndex(views[0].s, index.EntityNode, tokenOf(ctx, t, g, record.TokenLabel, "L"), tokenOf(ctx, t, g, record.TokenPropKey, "v"))
	if !ok {
		t.Fatal("no index")
	}
	sc := g.Kernel().IndexSeekCursor()
	defer sc.Close()
	for _, o := range views {
		n := 0
		for sc.SeekEqual(ctx, o.s, idx, value.Int64Value(o.v)); sc.Next(); {
			n++
		}
		if err := sc.Err(); err != nil || n != 1 {
			t.Errorf("the view of the statement that set %d finds %d nodes, %v", o.v, n, err)
		}
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
}

func tokenOf(ctx context.Context, t *testing.T, g *graphT, kind record.TokenKind, name string) uint32 {
	t.Helper()
	id, ok, err := g.Tokens().Lookup(ctx, kind, name)
	if err != nil || !ok {
		t.Fatal(name, ok, err)
	}
	return id
}

// TestPurgeSharesItsMemory_4059: some nodes are changed in turn beside a reader, and purge has not
// enough memory for what it would like to keep of all of them. They must share it: when they drop
// one another, purge reads all versions of a node again for each version it purges.
func TestPurgeSharesItsMemory_4059(t *testing.T) {
	const versions, memory = 1500, 2000
	for _, nodes := range []int{1, 2, 5} {
		t.Run(fmt.Sprint(nodes, " nodes"), func(t *testing.T) {
			testfw.Begin(t)
			ctx, g := t.Context(), openGraph(t)
			c := g.Components()
			index.SetPurgeMemoryForTest(c.Indexes, memory)
			ids := make([]uint64, nodes)
			update(ctx, t, g, func(tx *paged.Tx[int, float64]) (err error) {
				for i := range ids {
					if ids[i], err = tx.CreateNode(ctx, []string{"L"}, nil); err != nil {
						return err
					}
				}
				return nil
			})
			if _, err := g.CreateIndex(ctx, paged.IndexSpec{Name: "x", Token: "L", PropKey: "v", Entity: record.SchemaNodes, Kind: 2}); err != nil {
				t.Fatal(err)
			}
			last := int64(0)
			write := func() {
				for range versions / 3 {
					update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
						for range 3 {
							tx.NextStatement()
							last++
							for _, id := range ids {
								if err := tx.SetNodeProperty(ctx, id, "v", value.Int64Value(last)); err != nil {
									return err
								}
							}
						}
						return nil
					})
				}
			}
			first := view(ctx, t, g)
			write()
			ts := c.Clock.ReadTS()
			second := view(ctx, t, g)
			write()
			_, before := index.RecheckStatsForTest(c.Indexes)
			looked := index.LookedOverForTest(c.Indexes)
			first.Close()
			awaitPurged(t, g, ts)
			_, reads := index.RecheckStatsForTest(c.Indexes)
			reads += index.LookedOverForTest(c.Indexes) - before - looked
			second.Close()
			each := float64(reads) / float64(versions*nodes)
			// All versions the reader keeps are read again for each half of a share.
			most := 12 + 2*float64(versions*2*nodes)/float64(memory)
			t.Logf("%.1f versions read for each one purged, at most %.1f expected", each, most)
			if each > most {
				t.Errorf("%.1f versions read for each one purged, want at most %.1f", each, most)
			}
		})
	}
}
