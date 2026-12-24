package record_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// The end of a long version chain walk is remembered by the reader's buffer (rmp
// #4003): the second read of a record many transactions changed after the
// snapshot reads no undo record, and every read answers what a buffer that
// remembers nothing answers.

// walkRig is a store with nodes and relationships whose property "p" the test
// rewrites, one transaction per write.
type walkRig struct {
	g           *paged.Graph[int, float64]
	c           *paged.Components
	nodes, rels []uint64
	undoReads   atomic.Int64
}

func newWalkRig(ctx context.Context, t *testing.T, nodes int) *walkRig {
	t.Helper()
	cfg := paged.Config[int, float64]{Codec: txn.NewIntCodec(), WeightCodec: fixedFloat{}}
	// Automatic revocation is off: a test revokes its reader itself.
	g, err := paged.OpenInMemory(ctx, cfg, &paged.Options{PageCacheBytes: 8 << 20, UndoRetentionBytes: -1})
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	t.Cleanup(func() {
		if err := g.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	r := &walkRig{g: g, c: g.Components()}
	r.update(ctx, t, func(tx *paged.Tx[int, float64]) error {
		for i := range nodes {
			id, _, err := tx.CreateKeyedNode(ctx, i, nil, nil)
			if err != nil {
				return err
			}
			r.nodes = append(r.nodes, id)
		}
		for i := range nodes {
			id, err := tx.CreateRel(ctx, r.nodes[i], r.nodes[(i+1)%nodes], paged.DefaultRelType, 1, nil)
			if err != nil {
				return err
			}
			r.rels = append(r.rels, id)
		}
		return nil
	})
	record.SetBeforeUndoRead(r.c.Vis, func(record.Target) { r.undoReads.Add(1) })
	t.Cleanup(func() { record.SetBeforeUndoRead(r.c.Vis, nil) })
	return r
}

func (r *walkRig) update(ctx context.Context, t *testing.T, fn func(tx *paged.Tx[int, float64]) error) {
	t.Helper()
	if err := r.g.Update(ctx, fn); err != nil {
		t.Fatalf("update: %v", err)
	}
}

// set writes v to property "p" of node or relationship i in one transaction.
func (r *walkRig) set(ctx context.Context, t *testing.T, rel bool, i int, v int64) {
	t.Helper()
	r.update(ctx, t, func(tx *paged.Tx[int, float64]) error {
		if rel {
			return tx.SetRelProperty(ctx, r.rels[i], "p", value.Int64Value(v))
		}
		return tx.SetNodeProperty(ctx, r.nodes[i], "p", value.Int64Value(v))
	})
}

// pin opens a snapshot that lasts until the test ends.
func (r *walkRig) pin(t *testing.T) (*paged.Snapshot, mvcc.Snapshot) {
	t.Helper()
	s := r.g.BeginRead()
	t.Cleanup(func() { r.g.EndRead(s) })
	return s, r.g.PagedView(s).(*paged.ReadView[int, float64]).Snapshot()
}

// read returns a copy of the property block of node or relationship i at s,
// read through b, and the undo records the read walked.
func (r *walkRig) read(ctx context.Context, t *testing.T, rel bool, i int, s mvcc.Snapshot, b *record.VisBuffer) (props []byte, undoReads int64) {
	t.Helper()
	before := r.undoReads.Load()
	if rel {
		rec, ok, err := r.c.Vis.Rel(ctx, r.rels[i], s, b)
		if err != nil || !ok {
			t.Fatalf("relationship %d: %v, %v", i, ok, err)
		}
		props = bytes.Clone(rec.Props)
	} else {
		view, ok, err := r.c.Vis.Node(ctx, r.nodes[i], s, b)
		if err != nil || !ok {
			t.Fatalf("node %d: %v, %v", i, ok, err)
		}
		body, err := view.Parse(r.c.Nodes.EntryBytes())
		if err != nil {
			t.Fatal(err)
		}
		props = bytes.Clone(body.PropBlock())
	}
	return props, r.undoReads.Load() - before
}

// TestResolveRemembersLongWalk pins the cost and the answer of repeated reads of
// one record from an old snapshot: the first walks every newer version, each
// later one none, also after more versions were committed.
func TestResolveRemembersLongWalk(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	for _, rel := range []bool{false, true} {
		r := newWalkRig(ctx, t, 2)
		r.set(ctx, t, rel, 0, 7)
		_, old := r.pin(t)
		want, _ := r.read(ctx, t, rel, 0, old, new(record.VisBuffer))
		newer := int64(20 + env.Rand().IntN(40))
		for v := range newer {
			r.set(ctx, t, rel, 0, 100+v)
		}
		b := new(record.VisBuffer)
		got, walked := r.read(ctx, t, rel, 0, old, b)
		if !bytes.Equal(got, want) || walked != newer {
			t.Fatalf("rel %v: first read %x after %d undo records, want %x after %d", rel, got, walked, want, newer)
		}
		for i := range 10 {
			if i == 5 {
				for v := range int64(8) {
					r.set(ctx, t, rel, 0, 1000+v)
				}
			}
			r.read(ctx, t, rel, 1, old, b) // another record through the same buffer
			got, walked = r.read(ctx, t, rel, 0, old, b)
			if !bytes.Equal(got, want) || walked != 0 {
				t.Fatalf("rel %v: read %d %x after %d undo records, want %x after none", rel, i, got, walked, want)
			}
		}
	}
}

// TestResolveRememberedWalkMatchesFreshWalk interleaves writes, new snapshots and
// reads of more records than a buffer remembers, and compares every read through
// one long-lived buffer with a read through an unused one.
func TestResolveRememberedWalkMatchesFreshWalk(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	rng := env.Rand()
	const nodes = 24
	r := newWalkRig(ctx, t, nodes)
	_, first := r.pin(t)
	snaps := []mvcc.Snapshot{first}
	b := new(record.VisBuffer)
	hits := 0
	hot := nodes // drawn below from a few records, so their chains grow long
	for step := range 1500 {
		rel := rng.IntN(3) == 0
		i := rng.IntN(hot)
		if step%2 == 0 {
			i = rng.IntN(4) * 5
		}
		switch op := rng.IntN(10); {
		case op < 4:
			r.set(ctx, t, rel, i, rng.Int64N(1<<40))
		case op == 4 && len(snaps) < 8:
			_, s := r.pin(t)
			snaps = append(snaps, s)
		default:
			s := snaps[rng.IntN(len(snaps))]
			got, walked := r.read(ctx, t, rel, i, s, b)
			want, fresh := r.read(ctx, t, rel, i, s, new(record.VisBuffer))
			if !bytes.Equal(got, want) {
				t.Fatalf("step %d: rel %v %d: %x through the kept buffer, %x through a new one", step, rel, i, got, want)
			}
			if walked < fresh {
				hits++
			}
		}
	}
	if hits == 0 {
		t.Fatal("no read was answered by a remembered walk: the comparison proved nothing")
	}
}

// TestResolveDoesNotRememberUncommittedReplacement: while the write that replaced
// the visible version is not committed, its rollback would make that version the
// newest again, so the walk that ended there is not remembered; after the
// rollback the newest version is read as such.
func TestResolveDoesNotRememberUncommittedReplacement(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	r := newWalkRig(ctx, t, 1)
	r.set(ctx, t, false, 0, 7)
	_, s := r.pin(t)
	want, _ := r.read(ctx, t, false, 0, s, new(record.VisBuffer))
	tx, err := r.g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) }) // for a failed test: the store closes only without open transactions
	for v := range int64(10) {
		if err := tx.SetNodeProperty(ctx, r.nodes[0], "p", sameStatementValue(int(v))); err != nil {
			t.Fatal(err)
		}
		tx.NextStatement()
	}
	b := new(record.VisBuffer)
	for range 3 {
		got, walked := r.read(ctx, t, false, 0, s, b)
		if !slices.Equal(got, want) || walked < 5 {
			t.Fatalf("read %x after %d undo records, want %x after a whole walk", got, walked, want)
		}
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.read(ctx, t, false, 0, s, b); !slices.Equal(got, want) {
		t.Fatalf("after the rollback: read %x, want %x", got, want)
	}
}

// TestResolveRememberedWalkOfRevokedReader: a revoked reader gets
// mvcc.ErrSnapshotTooOld, as from a walk, and never a remembered version whose
// body purge may have freed.
func TestResolveRememberedWalkOfRevokedReader(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	r := newWalkRig(ctx, t, 1)
	s, snap := r.pin(t)
	r.g.MarkRevocable(s)
	for v := range int64(20) {
		r.set(ctx, t, false, 0, v)
	}
	b := new(record.VisBuffer)
	r.read(ctx, t, false, 0, snap, b)
	if _, walked := r.read(ctx, t, false, 0, snap, b); walked != 0 {
		t.Fatalf("the second read walked %d undo records: nothing is remembered to refuse", walked)
	}
	if res, _ := r.c.Horizon.RevokeOldest(r.c.Clock.ReadTS()); res != mvcc.RevokeDone {
		t.Fatalf("RevokeOldest = %v, want %v", res, mvcc.RevokeDone)
	}
	if _, _, err := r.c.Vis.Node(ctx, r.nodes[0], snap, b); !errors.Is(err, mvcc.ErrSnapshotTooOld) {
		t.Fatalf("read of a revoked reader: %v, want %v", err, mvcc.ErrSnapshotTooOld)
	}
}
