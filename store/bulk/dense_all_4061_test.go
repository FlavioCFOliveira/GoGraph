package bulk_test

import (
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/check"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// TestBuildManyRelTypes_4061: a node with more dense types than its list holds has every type
// in the dense tree. The build left some groups in the node: check.Verify called the store
// damaged, a relationship created later was not seen from the node, and a delete failed. The
// built store must read as the one that transactions wrote, also after the same writes.
func TestBuildManyRelTypes_4061(t *testing.T) {
	for _, c := range []struct{ types, each int }{{255, 10}, {256, 10}, {257, 10}, {350, 10}, {1000, 1}, {5000, 1}} {
		t.Run(fmt.Sprintf("%d types of %d", c.types, c.each), func(t *testing.T) {
			env := testfw.Begin(t)
			k := weightKit[float64]{codec: txn.NewFloat64WeightCodec(), of: func(i int64) float64 { return float64(i) }}
			g := &gGraph{nodes: []gNode{{key: "h", labels: []string{"H"}}, {key: "x", labels: []string{"X"}}}}
			ends := [][2]int{{0, 1}, {0, 1}, {1, 0}, {0, 0}}
			for i := range c.types * c.each {
				e := ends[env.Rand().IntN(len(ends))]
				g.rels = append(g.rels, gRel{typ: fmt.Sprintf("T%04d", i%c.types), src: e[0], dst: e[1], w: int64(i)})
			}
			opts := smallBuild(weightEncoding(t, k))
			opts.MemoryBytes = 64 << 20
			txDir, bulkDir := ramDir(t), ramDir(t)+"/store"
			buildTransactional(t, txDir, g, k)
			if _, err := bulk.Build(t.Context(), bulkDir, bulkInput(g, k, false), opts); err != nil {
				t.Fatal(err)
			}
			sound := func(when string) {
				t.Helper()
				rep, err := check.Verify(t.Context(), bulkDir, check.VerifyOptions{CrossReferences: true})
				if err != nil || !rep.OK() || rep.StaleIndexEntries != 0 {
					t.Errorf("%s: the built store is not sound: %v\n%.600v", when, err, rep)
				}
			}
			same := func(when string, change func(o *store.Opened[string, float64]) error) {
				t.Helper()
				var views [2]*storeView
				for i, dir := range []string{txDir, bulkDir} {
					o := mustOpen(t, dir, k)
					if err := change(o); err != nil {
						t.Fatalf("%s: store %d: %v", when, i, err)
					}
					views[i] = renderStore(t, o)
					mustClose(t, o)
				}
				diffLines(t, when+": adjacency", views[0].adjacency, views[1].adjacency)
				if views[0].size != views[1].size || views[0].order != views[1].order {
					t.Errorf("%s: %d nodes and %d relationships, want %d and %d", when, views[1].order, views[1].size, views[0].order, views[0].size)
				}
			}
			sound("built")
			same("built", func(*store.Opened[string, float64]) error { return nil })
			first := func(o *store.Opened[string, float64], f func(tx *paged.Tx[string, float64], h, x uint64) error) error {
				return o.Paged().Update(t.Context(), func(tx *paged.Tx[string, float64]) error {
					h, _, err := tx.NodeID(t.Context(), "h")
					if err != nil {
						return err
					}
					x, _, err := tx.NodeID(t.Context(), "x")
					if err != nil {
						return err
					}
					return f(tx, h, x)
				})
			}
			// The last type and one in the middle: the groups that stay are the small or the last ones.
			same("after a create of each kind", func(o *store.Opened[string, float64]) error {
				return first(o, func(tx *paged.Tx[string, float64], h, x uint64) error {
					for _, n := range []int{0, c.types / 2, c.types - 1} {
						for _, e := range [][2]uint64{{h, x}, {x, h}, {h, h}} {
							if _, err := tx.CreateRel(t.Context(), e[0], e[1], fmt.Sprintf("T%04d", n), 1, nil); err != nil {
								return err
							}
						}
					}
					return nil
				})
			})
			sound("after the creates")
			same("after the delete of the node", func(o *store.Opened[string, float64]) error {
				return first(o, func(tx *paged.Tx[string, float64], h, _ uint64) error { return tx.DetachDeleteNode(t.Context(), h) })
			})
			sound("after the delete")
		})
	}
}
