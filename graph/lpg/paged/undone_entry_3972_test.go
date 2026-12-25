package paged_test

// Regression tests of rmp #3972: a write that adds an index entry back which is
// still present, and that stops between its record and the index record. While it is
// open, purge of the older removal keeps the entry for the unfinished version. The
// rollback must leave purge a record of the entry, or it stays for ever. The write
// is stopped at each of its cancellation points, and ends by a rollback or a crash.

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

type (
	graph3972 = paged.Graph[int, float64]
	tx3972    = paged.Tx[int, float64]
)

// target3972 is the entity one stop of a write works on.
type target3972 struct {
	key  int
	long int // length of the value of p and w, a string; 0 for the integer key
	node uint64
	rel  uint64
}

// props3972 are the indexed properties of a node: u has a UNIQUE constraint, p an
// ordinary index.
func props3972(n int64) []paged.Property {
	return []paged.Property{{Key: "u", Value: value.Int64Value(n)}, {Key: "p", Value: value.Int64Value(n)}}
}

// value returns the value of the indexed properties p and w of e.
func (e target3972) value() value.PropertyValue {
	if e.long == 0 {
		return value.Int64Value(int64(e.key))
	}
	return value.StringValue(fmt.Sprintf("%0*d", e.long, e.key))
}

// TestInterruptedReAddLeavesNoStaleEntry checks the store after each kind of write.
func TestInterruptedReAddLeavesNoStaleEntry(t *testing.T) {
	set := func(key string, v int64) func(context.Context, *tx3972, target3972) error {
		return func(ctx context.Context, tx *tx3972, e target3972) error {
			return tx.SetNodeProperty(ctx, e.node, key, value.Int64Value(int64(e.key)+v))
		}
	}
	type write struct {
		name string
		// gone are the indexes, and "L" for the label bit, that must not hold the entries
		// of the target in the end.
		gone []string
		// remove takes the entries of the target away and commits; before are complete
		// writes of the second transaction, and again is the one that is stopped.
		remove, before, again func(ctx context.Context, tx *tx3972, e target3972) error
		long                  int // see target3972
	}
	chain := func(name string, long int) write {
		return write{
			name: name, gone: []string{"p", "L"}, long: long,
			remove: func(ctx context.Context, tx *tx3972, e target3972) error {
				if _, err := tx.RemoveLabel(ctx, e.node, "L"); err != nil {
					return err
				}
				_, err := tx.RemoveNodeProperty(ctx, e.node, "p")
				return err
			},
			before: func(ctx context.Context, tx *tx3972, e target3972) error {
				_, err := tx.AddLabel(ctx, e.node, "L")
				return err
			},
			again: func(ctx context.Context, tx *tx3972, e target3972) error {
				return tx.SetNodeProperty(ctx, e.node, "p", e.value())
			},
		}
	}
	for _, tc := range []write{
		{
			name: "label", gone: []string{"u", "p", "L"},
			remove: func(ctx context.Context, tx *tx3972, e target3972) error {
				_, err := tx.RemoveLabel(ctx, e.node, "L")
				return err
			},
			again: func(ctx context.Context, tx *tx3972, e target3972) error {
				_, err := tx.AddLabel(ctx, e.node, "L")
				return err
			},
		},
		{name: "unique property", gone: []string{"u"}, remove: set("u", 1e6), again: set("u", 0)},
		{name: "property", gone: []string{"p"}, remove: set("p", 1e6), again: set("p", 0)},
		{
			// The write changes in place the version that an earlier write of the
			// transaction made: no undo record of its own names the node.
			name: "property in place", gone: []string{"p"}, remove: set("p", 1e6),
			before: func(ctx context.Context, tx *tx3972, e target3972) error {
				if _, err := tx.AddLabel(ctx, e.node, "M"); err != nil {
					return err
				}
				_, err := tx.CreateNode(ctx, []string{"M"}, nil)
				return err
			},
			again: set("p", 0),
		},
		{
			name: "relationship property", gone: []string{"w"},
			remove: func(ctx context.Context, tx *tx3972, e target3972) error {
				return tx.SetRelProperty(ctx, e.rel, "w", value.Int64Value(int64(e.key)+1e6))
			},
			again: func(ctx context.Context, tx *tx3972, e target3972) error {
				return tx.SetRelProperty(ctx, e.rel, "w", value.Int64Value(int64(e.key)))
			},
		},
		{
			name: "revived node", gone: []string{"u", "p", "L"},
			remove: func(ctx context.Context, tx *tx3972, e target3972) error { return tx.DetachDeleteNode(ctx, e.node) },
			again: func(ctx context.Context, tx *tx3972, e target3972) error {
				_, _, err := tx.CreateKeyedNode(ctx, e.key, []string{"L"}, props3972(int64(e.key)))
				return err
			},
		},
		// As in place, and the write gives the version a chain: a head run, a page with a
		// head run, and a page alone. Rollback frees the chain before the version.
		chain("chain in place, head run", 1500), chain("chain in place, page and head run", 9500), chain("chain in place, page", 7900),
		{
			name: "relationship chain", gone: []string{"w"}, long: 1500,
			remove: func(ctx context.Context, tx *tx3972, e target3972) error {
				_, err := tx.RemoveRelProperty(ctx, e.rel, "w")
				return err
			},
			again: func(ctx context.Context, tx *tx3972, e target3972) error {
				return tx.SetRelProperty(ctx, e.rel, "w", e.value())
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			ctx := t.Context()
			root := t.TempDir()
			live := filepath.Join(root, "live")
			o := open3972(t, live)
			g := o.Paged()
			defs := map[string]uint32{}
			var err error
			if defs["u"], err = g.CreateConstraint(ctx, paged.ConstraintSpec{Name: "u", Token: "L", PropKey: "u", Entity: record.SchemaNodes, Kind: index.ConstraintUnique}); err != nil {
				t.Fatal(err)
			}
			for _, s := range []paged.IndexSpec{
				{Name: "p", Token: "L", PropKey: "p", Entity: record.SchemaNodes, Kind: 2},
				{Name: "w", Token: "R", PropKey: "w", Entity: record.SchemaRelationships, Kind: 4},
			} {
				if defs[s.Name], err = g.CreateIndex(ctx, s); err != nil {
					t.Fatal(err)
				}
			}
			for n, done := 0, false; !done; n++ {
				e := target3972{key: 100 + n, long: tc.long}
				if err := g.Update(ctx, func(tx *tx3972) (err error) {
					props := props3972(int64(e.key))
					props[1].Value = e.value()
					if e.node, _, err = tx.CreateKeyedNode(ctx, e.key, []string{"L"}, props); err != nil {
						return err
					}
					e.rel, err = tx.CreateRel(ctx, e.node, e.node, "R", 1, []paged.Property{{Key: "w", Value: e.value()}})
					return err
				}); err != nil {
					t.Fatal(err)
				}
				hold := g.BeginRead() // purge of the removal waits for the second transaction
				if err := g.Update(ctx, func(tx *tx3972) error { return tc.remove(ctx, tx, e) }); err != nil {
					t.Fatal(err)
				}
				removed := g.Components().Clock.ReadTS()
				tx, err := g.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if tc.before != nil {
					if err := tc.before(ctx, tx, e); err != nil {
						t.Fatal(err)
					}
				}
				done = tc.again(expireAfter(ctx, n), tx, e) == nil
				g.EndRead(hold)
				waitPurgedThrough(t, g.Components(), removed)

				if err := g.Components().WAL.Sync(); err != nil {
					t.Fatal(err)
				}
				img := filepath.Join(root, "crash")
				if err := os.CopyFS(img, os.DirFS(live)); err != nil { // pages/ before the WAL
					t.Fatal(err)
				}
				crashed := open3972(t, img)
				checkGone3972(t, "crash", n, crashed.Paged(), defs, tc.gone, e)
				check3972(t, "crash", n, img, crashed)
				if err := os.RemoveAll(img); err != nil {
					t.Fatal(err)
				}
				if err := tx.Rollback(ctx); err != nil {
					t.Fatal(err)
				}
				checkGone3972(t, "rollback", n, g, defs, tc.gone, e)
			}
			check3972(t, "rollback", -1, live, o)
		})
	}
}

// TestReAddRefusedByUndoLimit fails the re-add because the undo of the transaction,
// or that of the store, is full: there is no room for the undo record that follows the
// record of the node. The rollback has to log undo records all the same.
func TestReAddRefusedByUndoLimit(t *testing.T) {
	for _, tc := range []struct {
		name           string
		txBytes, space int64
		want           error
	}{
		{"transaction", pagefile.PageSize, 4 * pagefile.PageSize, undo.ErrTxUndoLimit},
		{"store", 2 * pagefile.PageSize, 2 * pagefile.PageSize, undo.ErrUndoSpace},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			ctx := t.Context()
			opts := smallPaged()
			opts.Streams, opts.MaxTxUndoBytes, opts.UndoSpaceLimit = 1, tc.txBytes, tc.space
			g, err := paged.OpenInMemory(ctx, paged.Config[int, float64]{Codec: codec.Int(), WeightCodec: codec.Float64Weight()}, opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := g.Close(context.Background()); err != nil {
					t.Error(err)
				}
			})
			defs := map[string]uint32{}
			if defs["p"], err = g.CreateIndex(ctx, paged.IndexSpec{Name: "p", Token: "L", PropKey: "p", Entity: record.SchemaNodes, Kind: 2}); err != nil {
				t.Fatal(err)
			}
			// The re-add is refused between its two records when there is room for the first
			// alone. The first round fills the limit to its end and measures the room; each
			// later one leaves half a record more of it.
			w := &undoFill3972{g: g, want: tc.want, page: errors.Is(tc.want, undo.ErrUndoSpace)}
			for less := int64(0); ; less += 32 {
				if less > 1024 {
					t.Fatalf("no re-add was refused with %v after its record, with up to %d bytes left of %d", tc.want, less, w.room)
				}
				if refusedReAdd3972(ctx, t, w, defs, int(less), w.room-less) {
					t.Logf("refused with %d bytes left of %d", less, w.room)
					break
				}
			}
		})
	}
}

// undoFill3972 fills the undo of a transaction up to a given position. What fills up is the
// transaction, or, with page set, the undo page that is the last one the store has room for:
// where a transaction starts on its page depends on when purge freed the one before.
type undoFill3972 struct {
	g    *graph3972
	want error
	page bool
	room int64 // the bytes that fit; 0 until a round has measured them

	pages       uint64 // pages initialised when from was set
	from, bytes int64  // undo bytes at the start of what fills up, and now
}

// look follows the undo after a write.
func (w *undoFill3972) look() {
	st := w.g.Components().Undo.Stats()
	w.bytes = int64(st.Bytes)
	if w.page && uint64(st.PagesInitialised) != w.pages {
		w.pages, w.from = uint64(st.PagesInitialised), w.bytes
	}
}

// fill creates nodes in tx until used bytes are in use, or, before the room is measured, until a
// create is refused, whose error it returns.
func (w *undoFill3972) fill(ctx context.Context, tx *tx3972, used int64) error {
	start := w.pages
	for {
		// With page set, the page has to be one that tx itself began: then its first page is
		// in use too, and no other fits.
		if w.room > 0 && w.bytes-w.from >= used && (!w.page || w.pages != start) {
			return nil
		}
		if _, err := tx.CreateNode(ctx, nil, nil); err != nil {
			if errors.Is(err, w.want) && (!w.page || w.pages != start) {
				w.room = max(w.room, w.bytes-w.from)
			}
			return err
		}
		w.look()
	}
}

// refusedReAdd3972 adds a label back in a transaction that has filled its undo up to used first,
// rolls back and checks the entries of the label. It reports whether the re-add was
// refused with want after it had logged the record of the node.
func refusedReAdd3972(ctx context.Context, t *testing.T, w *undoFill3972, defs map[string]uint32, round int, used int64) bool {
	t.Helper()
	g, e := w.g, target3972{key: round}
	if err := g.Update(ctx, func(tx *tx3972) (err error) {
		e.node, err = tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "p", Value: value.Int64Value(int64(round))}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// The undo space in use must not depend on how far purge has come.
	settle3972(t, "create", round, g)
	hold := g.BeginRead()
	if err := g.Update(ctx, func(tx *tx3972) error { _, err := tx.RemoveLabel(ctx, e.node, "L"); return err }); err != nil {
		t.Fatal(err)
	}
	w.look()
	// A transaction that began at the start of a page would come to its own limit with the end
	// of the second page: something else is on the first one, which hold keeps.
	for w.page && w.bytes-w.from < 1024 {
		if err := g.Update(ctx, func(tx *tx3972) error { _, err := tx.CreateNode(ctx, nil, nil); return err }); err != nil {
			t.Fatal(err)
		}
		w.look()
	}
	// The page of an idle stream does not count against the limit, until purge has seen the
	// stream in use again.
	await3948(t, "the undo page in use counts", func() bool {
		g.Components().Purger.Notify()
		return g.Components().Undo.LiveUndoBytes() == g.Components().Undo.HeldUndoBytes()
	})
	removed := g.Components().Clock.ReadTS()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !w.page {
		w.from = w.bytes
	}
	err = w.fill(ctx, tx, used)
	if err != nil && !errors.Is(err, w.want) {
		t.Fatal(errors.Join(err, tx.Rollback(ctx)))
	}
	partial := false
	if err == nil {
		before := g.Components().Undo.Stats().Records
		_, err = tx.AddLabel(ctx, e.node, "L")
		partial = g.Components().Undo.Stats().Records > before && errors.Is(err, w.want)
	}
	g.EndRead(hold)
	waitPurgedThrough(t, g.Components(), removed)
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	checkGone3972(t, "rollback", round, g, defs, []string{"p", "L"}, e)
	return partial
}

func open3972(t *testing.T, dir string) *store.Opened[int, float64] {
	t.Helper()
	opts := smallPaged()
	opts.NoSync = true
	o, err := store.OpenPagedCtx(t.Context(), dir, store.Options[int, float64]{Codec: codec.Int(), WeightCodec: codec.Float64Weight()}, opts)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

// settle3972 waits until every rollback has ended and purge has nothing left.
func settle3972(t *testing.T, end string, n int, g *graph3972) {
	t.Helper()
	c := g.Components()
	for deadline := time.Now().Add(30 * time.Second); c.Status.Stats().StreamsHeld > 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s at stop %d: a rollback did not end: %+v", end, n, c.Rollback.Stats())
		}
	}
	first := c.Purger.Stats().Passes
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(time.Millisecond) {
		c.Purger.Notify()
		if s := c.Purger.Stats(); s.History == 0 && s.Passes > first+2 {
			return
		} else if time.Now().After(deadline) || c.Purger.Err() != nil {
			t.Fatalf("%s at stop %d: purge did not finish: %+v (%v)", end, n, s, c.Purger.Err())
		}
	}
}

// checkGone3972 reads the index trees themselves for the entries of e. The store check
// does not report one of a deleted node while the undo page of its last version
// exists.
func checkGone3972(t *testing.T, end string, n int, g *graph3972, defs map[string]uint32, gone []string, e target3972) {
	t.Helper()
	settle3972(t, end, n, g)
	ctx, c := t.Context(), g.Components()
	for _, name := range gone {
		id, tree := e.node, uint32(btree.TreeLabelIndex)
		var key []byte
		if name == "w" {
			id = e.rel
		}
		if name == "L" {
			tok, ok, err := c.Tokens.Lookup(ctx, record.TokenLabel, "L")
			if err != nil || !ok {
				t.Fatalf("label token: %v, %v", ok, err)
			}
			var kb [16]byte
			key = index.TokenKey(&kb, tok, id)
		} else {
			def, ok, err := c.Schema.Committed(ctx, defs[name])
			if err != nil || !ok {
				t.Fatalf("definition of %s: %v, %v", name, ok, err)
			}
			tree = def.TreeID
			if key, _, err = index.AppendEntryKey(nil, e.value(), id); err != nil {
				t.Fatal(err)
			}
		}
		tr, err := c.Directory.Open(ctx, tree)
		if err != nil {
			t.Fatal(err)
		}
		v, _, found, err := tr.Get(ctx, key, nil)
		if err != nil {
			t.Fatal(err)
		}
		if name == "L" {
			found = found && binary.LittleEndian.Uint64(v)&(1<<(id&63)) != 0
		}
		if found {
			t.Errorf("%s at stop %d: the entry of %d in %s is still present", end, n, id, name)
		}
	}
}

// check3972 closes the settled store and checks its files.
func check3972(t *testing.T, end string, n int, dir string, o *store.Opened[int, float64]) {
	t.Helper()
	settle3972(t, end, n, o.Paged())
	if err := o.CloseCtx(t.Context()); err != nil {
		t.Fatal(err)
	}
	rep, err := storecheck.Check(t.Context(), storecheck.Input{FS: pagefile.NewOSFS(nil), WALFS: faultfs.OSWALFS{}, Dir: dir}, storecheck.LevelCrossRef)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK() {
		t.Errorf("%s at stop %d: %v", end, n, rep)
	}
}
