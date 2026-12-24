package paged_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

type tx4033 = *paged.Tx[int, float64]

// The user keys of the nodes of a hub4033. The leaf has no relationship: a write to a former
// neighbour of the hub could be refused because of that node, which would hide the hub.
const (
	hubKey4033  = 1
	leafKey4033 = 2
)

// hub4033 is a store with one hub whose relationships of type T are 10 below the limit of
// the record of a node.
type hub4033 struct {
	t    *testing.T
	ctx  context.Context //nolint:containedctx // the test's, for every call of its goroutine
	o    *store.Opened[int, float64]
	g    *paged.Graph[int, float64]
	dir  string
	copy record.WeightCopy
	hub  uint64
	next int // the next unused key
	own  int // relationships the tested transaction has added to the hub before the check
	// others are the transactions of a case that stay open beside the one it tests.
	others []tx4033
}

func openHub4033(t *testing.T, dir string, wc record.WeightCopy) *hub4033 {
	t.Helper()
	opts := store.Options[int, float64]{Codec: codec.Int(), WeightCodec: codec.Float64Weight(), WeightCopy: wc}
	o, err := store.OpenPagedCtx(context.Background(), dir, opts, &paged.Options{PageCacheBytes: 4 << 20, Streams: 8, CheckpointInterval: 1 << 50, CheckpointWALBytes: 1 << 40, WeightCopy: wc})
	if err != nil {
		t.Fatal(err)
	}
	return &hub4033{t: t, ctx: t.Context(), o: o, g: o.Paged(), dir: dir, copy: wc, hub: 1, next: 1000}
}

func newHub4033(t *testing.T, wc record.WeightCopy) *hub4033 {
	t.Helper()
	w := openHub4033(t, filepath.Join(t.TempDir(), "s"), wc)
	w.update(func(tx tx4033) (err error) {
		if w.hub, _, err = tx.CreateKeyedNode(w.ctx, hubKey4033, []string{"H"}, nil); err != nil {
			return err
		}
		if _, _, err = tx.CreateKeyedNode(w.ctx, leafKey4033, []string{"L"}, nil); err != nil {
			return err
		}
		return w.add(tx, "T", w.limit()-10)
	})
	if w.dense("T") {
		t.Fatal("the hub is dense at the start")
	}
	return w
}

// limit is the number of relationships of one type a node record holds (docs/storage-format-v1.md §8.6).
func (w *hub4033) limit() int {
	if w.g.Components().Nodes.EntryBytes() == record.InlineEntryBytesWeighted {
		return 170
	}
	return 255
}

func (w *hub4033) update(f func(tx tx4033) error) {
	w.t.Helper()
	if err := w.g.Update(w.ctx, f); err != nil {
		w.t.Fatal(err)
	}
}

func (w *hub4033) begin() tx4033 {
	w.t.Helper()
	tx, err := w.g.Begin(w.ctx)
	if err != nil {
		w.t.Fatal(err)
	}
	return tx
}

// add gives the hub n relationships of type typ to new nodes.
func (w *hub4033) add(tx tx4033, typ string, n int) error {
	for range n {
		w.next++
		id, _, err := tx.CreateKeyedNode(w.ctx, w.next, nil, nil)
		if err != nil {
			return err
		}
		if _, err := tx.CreateRel(w.ctx, w.hub, id, typ, 1, nil); err != nil {
			return err
		}
	}
	return nil
}

// move makes the hub pass the limit, in a transaction of its own.
func (w *hub4033) move() { w.update(func(tx tx4033) error { return w.add(tx, "T", 30) }) }

// touch changes the record of the hub and nothing of its relationships.
func (w *hub4033) touch(tx tx4033, v int) error {
	return tx.SetNodeProperty(w.ctx, w.hub, "x", value.StringValue(fmt.Sprintf("%0*d", 1+v*37%900, v)))
}

// again deletes the hub and creates it under its key, in two transactions.
func (w *hub4033) again() {
	w.t.Helper()
	w.update(func(tx tx4033) error { return tx.DetachDeleteNode(w.ctx, w.hub) })
	w.update(func(tx tx4033) error {
		id, _, err := tx.CreateKeyedNode(w.ctx, hubKey4033, []string{"H"}, nil)
		if err == nil && id != w.hub {
			err = fmt.Errorf("the node has id %d and had %d: the case is not tested", id, w.hub)
		}
		return err
	})
}

// dense reports whether type typ is dense in the newest version of the hub.
func (w *hub4033) dense(typ string) bool {
	w.t.Helper()
	c := w.g.Components()
	rec, err := c.Nodes.Read(w.ctx, w.hub, new(record.NodeBuffer))
	if err != nil {
		w.t.Fatal(err)
	}
	b, err := rec.Parse(c.Nodes.EntryBytes())
	if err != nil {
		w.t.Fatal(err)
	}
	tok, ok, err := c.Tokens.Lookup(w.ctx, record.TokenRelType, typ)
	if err != nil {
		w.t.Fatal(err)
	}
	return b.DenseAll() || ok && b.IsDenseType(tok)
}

// degree is the number of relationships of the hub at s.
func (w *hub4033) degree(s mvcc.Snapshot) int {
	w.t.Helper()
	c := w.g.Components().Kernel.RelTraversalCursor()
	defer c.Close()
	c.Init(w.ctx, s, w.hub, record.Both, nil)
	n := 0
	for c.Next() {
		n++
	}
	if err := c.Err(); err != nil {
		w.t.Fatal(err)
	}
	return n
}

// check lets tx add a relationship of type typ to the hub, which is dense for that type. It
// must be refused with a conflict that also refuses the commit, or be there for tx and for
// everybody after the commit.
func (w *hub4033) check(tx tx4033, typ string, refused bool) {
	w.t.Helper()
	if !w.dense(typ) {
		w.t.Errorf("type %s of the hub is not dense: the case is not tested", typ)
	}
	before := w.degree(tx.Snapshot())
	leaf, ok, err := tx.NodeID(w.ctx, leafKey4033)
	if err != nil || !ok {
		w.t.Fatal(ok, err)
	}
	_, err = tx.CreateRel(w.ctx, w.hub, leaf, typ, 1, nil)
	if refused {
		if !errors.Is(err, mvcc.ErrSerializationConflict) {
			w.t.Errorf("error %v, want a serialization conflict; the transaction sees %d relationships, then %d", err, before, w.degree(tx.Snapshot()))
		}
		if err := tx.Commit(w.ctx); !errors.Is(err, mvcc.ErrSerializationConflict) {
			w.t.Errorf("commit: error %v, want the serialization conflict", err)
		}
		return
	}
	if err != nil {
		w.t.Errorf("refused: %v", err)
		_ = tx.Rollback(w.ctx)
		return
	}
	if after := w.degree(tx.Snapshot()); after != before+1 {
		w.t.Errorf("the transaction sees %d relationships after it added one to %d", after, before)
	}
	was := w.committed()
	if err := tx.Commit(w.ctx); err != nil {
		w.t.Errorf("commit: %v", err)
	}
	if now := w.committed(); now != was+w.own+1 {
		w.t.Errorf("%d relationships after the commit, %d before it", now, was)
	}
}

func (w *hub4033) committed() (n int) {
	w.t.Helper()
	w.update(func(tx tx4033) error { n = w.degree(tx.Snapshot()); return nil })
	return n
}

func (w *hub4033) endOthers() {
	for _, x := range w.others {
		if err := x.Rollback(w.ctx); err != nil {
			w.t.Error(err)
		}
	}
}

// done closes the store and checks its files.
func (w *hub4033) done() {
	w.t.Helper()
	if err := w.o.CloseCtx(context.Background()); err != nil {
		w.t.Fatal(err)
	}
	check3996(w.t, osInput3996(w.dir))
}

// TestWriteToADenseHub_4033: a dense entry claims no node, so the write itself asks whether the
// transaction's snapshot sees the hub as it is.
func TestWriteToADenseHub_4033(t *testing.T) {
	cases := []struct {
		name    string
		refused bool
		run     func(w *hub4033) (tx tx4033, typ string)
	}{
		{"it became dense after the snapshot", true, func(w *hub4033) (tx4033, string) {
			tx := w.begin()
			w.move()
			return tx, "T"
		}},
		{"many versions around the move, one rolled back, purged", true, func(w *hub4033) (tx4033, string) {
			w.update(func(tx tx4033) error { return w.touch(tx, 1) })
			tx := w.begin()
			for v := range 20 {
				w.update(func(tx tx4033) error { return w.touch(tx, v+2) })
				switch v {
				case 10:
					w.move()
				case 12:
					x := w.begin()
					if err := errors.Join(w.touch(x, 99), x.Rollback(w.ctx)); err != nil {
						w.t.Fatal(err)
					}
				}
			}
			w.g.Components().Purger.Drain(w.ctx)
			return tx, "T"
		}},
		{"a writer in flight above the move", true, func(w *hub4033) (tx4033, string) {
			tx := w.begin()
			w.move()
			x := w.begin()
			if err := w.touch(x, 7); err != nil {
				w.t.Fatal(err)
			}
			w.others = append(w.others, x)
			return tx, "T"
		}},
		{"its list of dense types overflowed: a type never used", true, func(w *hub4033) (tx4033, string) {
			tx := w.begin()
			for i := range 45 {
				w.update(func(tx tx4033) error {
					for j := range 10 {
						if err := w.add(tx, fmt.Sprint("X", i*10+j), 6); err != nil {
							return err
						}
					}
					return nil
				})
			}
			return tx, "new"
		}},
		{"dense, deleted and created again", true, func(w *hub4033) (tx4033, string) {
			w.move()
			tx := w.begin()
			w.again()
			return tx, "T"
		}},
		{"dense, deleted and created again, changed since, purged", true, func(w *hub4033) (tx4033, string) {
			w.move()
			tx := w.begin()
			w.update(func(tx tx4033) error { return w.touch(tx, 1) })
			w.again()
			for v := range 9 {
				w.update(func(tx tx4033) error { return w.touch(tx, v+2) })
			}
			w.g.Components().Purger.Drain(w.ctx)
			return tx, "T"
		}},
		{"dense before the snapshot, changed since", false, func(w *hub4033) (tx4033, string) {
			w.move()
			tx := w.begin()
			for v := range 9 {
				w.update(func(tx tx4033) error { return w.touch(tx, v) })
				w.update(func(tx tx4033) error { return w.add(tx, "T", 1) })
			}
			return tx, "T"
		}},
		{"dense before the snapshot, changed between its writes", false, func(w *hub4033) (tx4033, string) {
			w.move()
			tx := w.begin()
			for v := range 9 {
				w.update(func(tx tx4033) error { return w.touch(tx, v) })
				if err := w.add(tx, "T", 1); err != nil {
					w.t.Fatal(err)
				}
				w.own++
			}
			return tx, "T"
		}},
		{"dense before the snapshot, a writer in flight", false, func(w *hub4033) (tx4033, string) {
			w.move()
			tx := w.begin()
			x := w.begin()
			if err := w.touch(x, 7); err != nil {
				w.t.Fatal(err)
			}
			w.others = append(w.others, x)
			return tx, "T"
		}},
		{"moved by the transaction itself", false, func(w *hub4033) (tx4033, string) {
			tx := w.begin()
			w.own = 30
			if err := w.add(tx, "T", w.own); err != nil {
				w.t.Fatal(err)
			}
			return tx, "T"
		}},
		{"a snapshot that has moved on", false, func(w *hub4033) (tx4033, string) {
			w.move()
			return w.begin(), "T"
		}},
	}
	for _, wc := range []record.WeightCopy{record.WeightCopyOn, record.WeightCopyOff} {
		for _, tc := range cases {
			t.Run(fmt.Sprintf("%s/limit %d", tc.name, map[record.WeightCopy]int{record.WeightCopyOn: 170, record.WeightCopyOff: 255}[wc]), func(t *testing.T) {
				w := newHub4033(t, wc)
				tx, typ := tc.run(w)
				w.check(tx, typ, tc.refused)
				w.endOthers()
				w.done()
			})
		}
	}
}

// TestWeightOnADenseHub_4033: a new weight of a relationship that was in the record of the hub at
// the snapshot and is in the tree since. An entry with a copy of the weight is written, so the
// write is refused; without a copy only the relationship record changes, and it must be kept.
func TestWeightOnADenseHub_4033(t *testing.T) {
	for _, wc := range []record.WeightCopy{record.WeightCopyOn, record.WeightCopyOff} {
		t.Run(fmt.Sprintf("weight copy %d", wc), func(t *testing.T) {
			w := newHub4033(t, wc)
			var rel uint64
			w.update(func(tx tx4033) error {
				leaf, _, err := tx.NodeID(w.ctx, leafKey4033)
				if err != nil {
					return err
				}
				rel, err = tx.CreateRel(w.ctx, w.hub, leaf, "T", 1, nil)
				return err
			})
			tx := w.begin()
			w.move()
			if !w.dense("T") {
				t.Fatal("the hub is not dense: the case is not tested")
			}
			err := tx.SetRelWeight(w.ctx, rel, 7)
			commit := tx.Commit(w.ctx)
			if wc == record.WeightCopyOn {
				if !errors.Is(err, mvcc.ErrSerializationConflict) || !errors.Is(commit, mvcc.ErrSerializationConflict) {
					t.Errorf("errors %v and %v, want serialization conflicts", err, commit)
				}
			} else if err != nil || commit != nil {
				t.Errorf("errors %v and %v, want none", err, commit)
			}
			w.done() // compares the copy with the record
		})
	}
}

// TestDenseHubAfterARestart_4033: the move was in flight or committed at a kill. No snapshot is
// older than the restart, so a write is refused in neither case.
func TestDenseHubAfterARestart_4033(t *testing.T) {
	for _, wc := range []record.WeightCopy{record.WeightCopyOn, record.WeightCopyOff} {
		for _, commit := range []bool{false, true} {
			t.Run(fmt.Sprintf("weight copy %d/committed %t", wc, commit), func(t *testing.T) {
				w := newHub4033(t, wc)
				mover := w.begin()
				if err := w.add(mover, "T", 30); err != nil {
					t.Fatal(err)
				}
				if !w.dense("T") {
					t.Fatal("the hub is not dense: the case is not tested")
				}
				c := w.g.Components()
				if commit {
					if err := mover.Commit(w.ctx); err != nil {
						t.Fatal(err)
					}
				} else if err := c.WAL.SyncGroup(c.WAL.InsertPos()); err != nil {
					t.Fatal(err)
				}
				dir := filepath.Join(t.TempDir(), "killed")
				if err := os.CopyFS(dir, os.DirFS(w.dir)); err != nil {
					t.Fatal(err)
				}
				if !commit {
					_ = mover.Rollback(w.ctx)
				}
				w.done()

				k := openHub4033(t, dir, wc)
				k.hub, k.next = w.hub, w.next+1000
				if commit {
					k.check(k.begin(), "T", false)
				} else {
					tx := k.begin()
					k.move()
					k.check(tx, "T", true)
				}
				k.done()
			})
		}
	}
}
