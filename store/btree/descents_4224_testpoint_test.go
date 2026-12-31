//go:build gograph_testpoint

package btree_test

// descents_4224_testpoint_test.go — a label, a relationship type and a user key are written in one descent of each tree
// they change (rmp #4224), and a graph in memory encodes no op of a log record (rmp #4219). Layer: short.

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

type graph4224 = paged.Graph[string, float64]

// quiet4224 are options without checkpoints of the background.
func quiet4224() *paged.Options {
	return &paged.Options{PageCacheBytes: 8 << 20, CheckpointInterval: 1000 * time.Hour, CheckpointWALBytes: 1 << 40}
}

// memory4224 opens a graph in memory with a snapshot that holds off the purge, which searches the trees too.
func memory4224(t *testing.T) *graph4224 {
	t.Helper()
	g, err := paged.OpenInMemory(t.Context(), paged.Config[string, float64]{Codec: txn.NewStringCodec(), Weightless: true}, quiet4224())
	if err != nil {
		t.Fatal(err)
	}
	s := g.BeginRead()
	t.Cleanup(func() {
		g.EndRead(s)
		if err := g.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return g
}

// change4224 runs fn in a committed transaction.
func change4224(t *testing.T, g *graph4224, fn func(ctx context.Context, tx *paged.Tx[string, float64]) error) {
	t.Helper()
	ctx := t.Context()
	if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error { return fn(ctx, tx) }); err != nil {
		t.Fatal(err)
	}
}

// TestOneDescentForEachTree_4224 counts the descents in the four trees of labels, types and keys while one node or
// relationship is made.
func TestOneDescentForEachTree_4224(t *testing.T) {
	testfw.Begin(t)
	g := memory4224(t)
	node := func(key string) func(context.Context, *paged.Tx[string, float64]) error {
		return func(ctx context.Context, tx *paged.Tx[string, float64]) error {
			_, _, err := tx.CreateKeyedNode(ctx, key, []string{"L"}, nil)
			return err
		}
	}
	rel := func(ctx context.Context, tx *paged.Tx[string, float64]) error {
		a, _, err := tx.NodeID(ctx, "a")
		if err != nil {
			return err
		}
		b, _, err := tx.NodeID(ctx, "b")
		if err != nil {
			return err
		}
		_, err = tx.CreateRel(ctx, a, b, "T", 0, nil)
		return err
	}
	// Trees with a root, a bitset that is there, and ids left in the extent of the stream.
	change4224(t, g, node("a"))
	change4224(t, g, node("b"))
	change4224(t, g, rel)
	trees := [...]uint32{btree.TreeLabelIndex, btree.TreeRelTypeIndex, btree.TreeIDByKey, btree.TreeKeyByID}
	for _, tc := range []struct {
		name string
		fn   func(context.Context, *paged.Tx[string, float64]) error
		want [len(trees)]int64
	}{
		{"new node", node("c"), [...]int64{1, 0, 1, 1}},
		{"node that is there", node("c"), [...]int64{0, 0, 1, 0}},
		{"node with a long key", node(strings.Repeat("long", record.MaxUserKeyShortBytes/4+1)), [...]int64{1, 0, 2, 1}},
		{"new relationship", rel, [...]int64{0, 1, 2, 0}}, // the caller names both ends by key
	} {
		var before, got [len(trees)]int64
		for i, id := range trees {
			before[i] = btree.Descents(id)
		}
		change4224(t, g, tc.fn)
		for i, id := range trees {
			got[i] = btree.Descents(id) - before[i]
		}
		if got != tc.want {
			t.Errorf("%s: %v descents in the trees of labels, types, ids by key and keys by id, want %v", tc.name, got, tc.want)
		}
	}
}

// load4219 makes nodes with labels and properties of all sizes, relationships up to a dense node, changes and deletes them, and
// rolls one transaction back.
func load4219(t *testing.T, g *graph4224) {
	t.Helper()
	const n = 60
	key := func(i int) string { return fmt.Sprintf("n%03d", i) }
	change4224(t, g, func(ctx context.Context, tx *paged.Tx[string, float64]) error {
		for i := range n {
			props := []paged.Property{{Key: "p", Value: value.StringValue(strings.Repeat("x", i*i*5))}}
			if _, _, err := tx.CreateKeyedNode(ctx, key(i), []string{"L"}, props); err != nil {
				return err
			}
		}
		return nil
	})
	change4224(t, g, func(ctx context.Context, tx *paged.Tx[string, float64]) error {
		hub, _, err := tx.NodeID(ctx, key(0))
		if err != nil {
			return err
		}
		for i := 1; i < n; i++ {
			for range 5 {
				id, _, err := tx.NodeID(ctx, key(i))
				if err != nil {
					return err
				}
				if _, err := tx.CreateRel(ctx, hub, id, "T", 0, nil); err != nil {
					return err
				}
			}
		}
		return nil
	})
	change := func(ctx context.Context, tx *paged.Tx[string, float64]) error {
		for i := range n {
			id, _, err := tx.NodeID(ctx, key(i))
			if err != nil {
				return err
			}
			if err := tx.SetNodeProperty(ctx, id, "p", value.Int64Value(int64(i))); err != nil {
				return err
			}
		}
		id, _, err := tx.NodeID(ctx, key(n-1))
		if err != nil {
			return err
		}
		return tx.DetachDeleteNode(ctx, id)
	}
	ctx := t.Context()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := change(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	change4224(t, g, change)
}

// TestNoOpIsEncodedWithoutALog_4219: the load encodes no op for a graph in memory, the open, the purge and the close
// included, and thousands for a store.
func TestNoOpIsEncodedWithoutALog_4219(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	before := wal.EncodedOps()
	g, err := paged.OpenInMemory(ctx, paged.Config[string, float64]{Codec: txn.NewStringCodec(), Weightless: true}, quiet4224())
	if err != nil {
		t.Fatal(err)
	}
	load4219(t, g)
	if err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if n := wal.EncodedOps() - before; n != 0 {
		t.Errorf("%d ops encoded for a graph that keeps no log", n)
	}
	o, err := store.OpenPagedCtx(ctx, t.TempDir()+"/db", store.Options[string, float64]{Codec: txn.NewStringCodec()}, quiet4224())
	if err != nil {
		t.Fatal(err)
	}
	before = wal.EncodedOps()
	load4219(t, o.Paged())
	if n := wal.EncodedOps() - before; n < 1000 {
		t.Errorf("%d ops encoded for a store: the counter does not count", n)
	}
	if err := o.CloseCtx(ctx); err != nil {
		t.Fatal(err)
	}
}
