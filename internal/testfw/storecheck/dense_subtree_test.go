package storecheck

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestMissingDenseSubtree checks a node that carries HAS_DENSE and has no
// relationship sub-tree. That is healthy when the node has no relationship
// left: purge drops the empty sub-tree and the flag stays (rmp #3966). It is a
// defect when live relationships need the sub-tree.
func TestMissingDenseSubtree(t *testing.T) {
	for _, tc := range []struct {
		name    string
		deleted bool // the relationships are deleted and purge drops the sub-tree; else the test drops it
	}{
		{"dropped by purge", true},
		{"needed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testfw.Begin(t)
			ctx := t.Context()
			b := osBackend(t, env)
			o := openStore(t, env, b)
			g := o.Paged()
			hub, rels := denseNode(ctx, t, g)
			if tc.deleted {
				update(t, g, func(tx *paged.Tx[string, int64]) error {
					for _, r := range rels {
						if err := tx.DeleteRel(ctx, r); err != nil {
							return err
						}
					}
					return nil
				})
				for end := time.Now().Add(20 * time.Second); hasSubtree(ctx, t, g, hub); time.Sleep(time.Millisecond) {
					if time.Now().After(end) {
						t.Fatalf("purge did not drop the sub-tree: %v", g.Components().Purger.Err())
					}
					g.Components().Purger.Notify()
				}
			} else if err := g.Components().Forest.Drop(ctx, hub); err != nil {
				t.Fatal(err)
			}
			closeStore(t, o)

			rep, err := Check(ctx, b.input(), LevelCrossRef)
			if err != nil {
				t.Fatal(err)
			}
			if tc.deleted {
				if len(rep.Findings) != 0 {
					t.Errorf("findings on a healthy store: %v", rep.Findings)
				}
				return
			}
			for i := range rep.Findings {
				if f := &rep.Findings[i]; f.Kind == KindAdjacency && strings.Contains(f.Detail, "adjacency misses relationship") {
					return
				}
			}
			t.Errorf("the checker does not report the relationships without an entry: %v", rep.Findings)
		})
	}
}

// denseNode commits a node whose relationships are in a dense sub-tree.
func denseNode(ctx context.Context, t *testing.T, g *paged.Graph[string, int64]) (hub uint64, rels []uint64) {
	t.Helper()
	update(t, g, func(tx *paged.Tx[string, int64]) (err error) {
		rels = rels[:0]
		if hub, err = tx.CreateNode(ctx, nil, nil); err != nil {
			return err
		}
		for range record.Threshold(record.EntryBytesFor(g.WeightEncoding())) + 1 {
			n, err := tx.CreateNode(ctx, nil, nil)
			if err != nil {
				return err
			}
			r, err := tx.CreateRel(ctx, hub, n, paged.DefaultRelType, 1, nil)
			if err != nil {
				return err
			}
			rels = append(rels, r)
		}
		return nil
	})
	if !hasSubtree(ctx, t, g, hub) {
		t.Fatal("the node has no sub-tree: the case is not exercised")
	}
	return hub, rels
}

// hasSubtree reports whether node has a dense sub-tree.
func hasSubtree(ctx context.Context, t *testing.T, g *paged.Graph[string, int64], node uint64) bool {
	t.Helper()
	tree := g.Components().Forest.Subtree(node)
	_, _, _, err := tree.Get(ctx, make([]byte, record.DenseKeyBytes), nil)
	if err != nil && !errors.Is(err, btree.ErrTreeNotFound) {
		t.Fatal(err)
	}
	return err == nil
}
