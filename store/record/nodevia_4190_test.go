package record_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// Tests of the partial read of a scan and of the relationships read after it (rmp #4190).

func ring4190(t *testing.T, g *graph3940) *pagecache.Ring {
	t.Helper()
	c := g.Components()
	r, err := pagecache.NewRing(&pagecache.RingConfig{Pager: c.Pager, Evictor: c.Evictor, Strategy: pagecache.BulkRead})
	must3940(t, err)
	return r
}

// TestScanReadCopiesItsPart: the read of a scan copies the labels and the properties out of
// the run, no relationship entry, and faults both pages through its ring.
func TestScanReadCopiesItsPart(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open3940(t)
	id := hub4172(ctx, t, g, 40)
	c, snap := g.Components(), snap4174(t, g).Snapshot()
	rec, err := c.Nodes.Read(ctx, id, new(record.NodeBuffer))
	must3940(t, err)
	whole, err := rec.Parse(c.Nodes.EntryBytes())
	must3940(t, err)
	b, r := new(record.VisBuffer), ring4190(t, g)
	record.FillRuns(b)
	body, ok, err := c.Vis.NodePropsVia(ctx, r, id, snap, b)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := sameHead4174(body, &whole); err != nil || !slices.Equal(body.PropBlock(), whole.PropBlock()) {
		t.Errorf("block %q, want %q; %v", body.PropBlock(), whole.PropBlock(), err)
	}
	if got, want := 8*record.CopiedWords(b), len(rec.Body)-len(whole.Adjacency().Bytes()); got != want {
		t.Errorf("%d bytes of a body of %d copied, want %d", got, len(rec.Body), want)
	}

	// A closed ring refuses each fault: that of the run's page here, and that of the node's
	// page for a node that has no run.
	record.SetOnRunCopy(c.Nodes, func(got uint64, copied bool) {
		if got == id && !copied {
			r.Close()
		}
	})
	defer record.SetOnRunCopy(c.Nodes, nil)
	if _, _, err := c.Vis.NodePropsVia(ctx, r, id, snap, b); !errors.Is(err, pagecache.ErrClosed) {
		t.Errorf("the run was not read through the ring: %v", err)
	}
	var inSlot uint64
	commit3940(ctx, t, g, func(tx *tx3940) (err error) {
		inSlot, err = tx.CreateNode(ctx, nil, nil)
		return err
	})
	if !run3940(ctx, t, g, inSlot).IsNull() {
		t.Fatal("the small node has a run")
	}
	if _, _, err := c.Vis.NodePropsVia(ctx, r, inSlot, snap4174(t, g).Snapshot(), b); !errors.Is(err, pagecache.ErrClosed) {
		t.Errorf("the slot was not read through the ring: %v", err)
	}
}

// tied4190 stands a node cursor on id at s, calls between, and returns the relationships that
// the cursor then gives.
func tied4190(ctx context.Context, g *graph3940, s mvcc.Snapshot, id uint64, between func()) (rels []uint64, err error) {
	k := g.Kernel()
	nc, tc := k.NodeCursor(), k.RelTraversalCursor()
	defer nc.Close()
	defer tc.Close()
	if ok, err := nc.Single(ctx, s, id); err != nil || !ok {
		return nil, errors.Join(err, kernel.ErrNoPosition)
	}
	between()
	if err := nc.Relationships(tc, record.Outgoing, nil); err != nil {
		return nil, err
	}
	for tc.Next() {
		rels = append(rels, tc.RelID())
	}
	return rels, tc.Err()
}

// TestRelationshipsOfTheVersionReadBefore: the relationships that a cursor reads after the
// node are those of the version it stands on, whatever is written, rolled back or committed
// between the two reads, and also between the pieces of the second.
func TestRelationshipsOfTheVersionReadBefore(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open3940(t)
	const n = 3
	commit3940(ctx, t, g, relabel3940(ctx, hub4172(ctx, t, g, n)))
	for wname, write := range writes4174(ctx, g) {
		for _, end := range []string{"in flight", "rolled back", "committed", "moved"} {
			t.Run(wname+"/"+end, func(t *testing.T) {
				eachRunCopy(t, g, func(arm func(uint64, func(), func())) {
					id := hub4172(ctx, t, g, n)
					s := snap4174(t, g).Snapshot()
					want, err := tied4190(ctx, g, s, id, func() {})
					if err != nil || len(want) != 2*n {
						t.Fatalf("%v, %v", want, err)
					}
					var tx *tx3940
					change := func() {
						switch end {
						case "committed":
							commit3940(ctx, t, g, write(id))
						case "moved":
							commit3940(ctx, t, g, write(id))
							commit3940(ctx, t, g, set3940(ctx, id, "grow", strings.Repeat("c", 900)))
						default:
							tx = begin3940(ctx, t, g, write(id))
							if end == "rolled back" {
								must3940(t, tx.Rollback(ctx))
								tx = nil
							}
						}
					}
					got, err := tied4190(ctx, g, s, id, func() { arm(id, change, func() {}) })
					if err != nil || !slices.Equal(got, want) {
						t.Errorf("relationships %v, want %v (%v)", got, want, err)
					}
					record.SetOnRunCopy(g.Components().Nodes, nil)
					if tx != nil {
						must3940(t, tx.Rollback(ctx))
					}
				})
			})
		}
	}
}

// TestRelationshipsUnderOwnWrites: a snapshot that sees every write of its transaction sees
// another version after each. The cursor gives the relationships of the one it stands on.
func TestRelationshipsUnderOwnWrites(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open3940(t)
	const n = 3
	id := hub4172(ctx, t, g, n)
	tx := begin3940(ctx, t, g, set3940(ctx, id, "p", rolledBack3940))
	defer func() { must3940(t, tx.Rollback(ctx)) }()
	for name, s := range map[string]mvcc.Snapshot{"every write": tx.Snapshot(), "statement": tx.View().PagedSnapshot()} {
		if (s.CID == mvcc.AllOwnWrites) != (name == "every write") {
			t.Fatalf("%s: cid %d", name, s.CID)
		}
		want, err := tied4190(ctx, g, s, id, func() {})
		must3940(t, err)
		got, err := tied4190(ctx, g, s, id, func() {
			_, err := tx.CreateRel(ctx, id, id, "A", 1, nil)
			must3940(t, err)
		})
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: relationships %v, want %v (%v)", name, got, want, err)
		}
	}
}

// TestRelationshipsOfRevokedReader: a reader that is revoked after the cursor stood on the
// node gets the snapshot-too-old error, whether or not purge took the version, and also when
// the node is gone.
func TestRelationshipsOfRevokedReader(t *testing.T) {
	for _, gone := range []string{"unchanged", "changed", "deleted"} {
		t.Run(gone, func(t *testing.T) {
			testfw.Begin(t)
			ctx := t.Context()
			g, err := paged.OpenInMemory(ctx, paged.Config[int, float64]{Codec: txn.NewIntCodec(), WeightCodec: fixedFloat{}}, &paged.Options{PageCacheBytes: 8 << 20, UndoRetentionBytes: -1})
			must3940(t, err)
			t.Cleanup(func() { must3940(t, g.Close(context.Background())) })
			c := g.Components()
			var id uint64
			commit3940(ctx, t, g, func(tx *tx3940) (err error) {
				if id, err = tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "p", Value: value.StringValue(committed3940)}}); err == nil {
					_, err = tx.CreateRel(ctx, id, id, "A", 1, nil)
				}
				return err
			})
			snap := g.BeginRead()
			defer g.EndRead(snap)
			g.MarkRevocable(snap)
			s := g.PagedView(snap).(*paged.ReadView[int, float64]).Snapshot()
			_, err = tied4190(ctx, g, s, id, func() {
				ts := commit3940(ctx, t, g, func(tx *tx3940) error {
					switch gone {
					case "changed":
						return tx.SetNodeProperty(ctx, id, "p", value.StringValue(strings.Repeat("n", 900)))
					case "deleted":
						return tx.DetachDeleteNode(ctx, id)
					}
					_, err := tx.CreateNode(ctx, nil, nil)
					return err
				})
				if res, _ := c.Horizon.RevokeOldest(c.Clock.ReadTS()); res != mvcc.RevokeDone {
					t.Fatalf("RevokeOldest = %v", res)
				}
				for end := time.Now().Add(20 * time.Second); c.Purger.PurgedThrough() < ts; time.Sleep(time.Millisecond) {
					if err := c.Purger.Err(); err != nil || time.Now().After(end) {
						t.Fatalf("purge at %d, want %d: %v", c.Purger.PurgedThrough(), ts, err)
					}
					c.Purger.Notify()
				}
			})
			if !errors.Is(err, mvcc.ErrSnapshotTooOld) {
				t.Errorf("relationships for a revoked reader: %v, want mvcc.ErrSnapshotTooOld", err)
			}
			must3940(t, c.Undo.Err())
		})
	}
}
