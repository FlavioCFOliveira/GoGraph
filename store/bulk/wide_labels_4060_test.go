package bulk_test

import (
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/check"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// TestBuildWideNodes_4060: the counters of a built store follow the rule of the write path on
// both sides of the limit of labels: they equal a recount, a node with more labels is counted
// as wide, and transactions can delete all of it, which leaves every counter at 0.
func TestBuildWideNodes_4060(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	k := weightKit[float64]{codec: txn.NewFloat64WeightCodec(), of: func(i int64) float64 { return float64(i) }}
	g := &gGraph{}
	sizes := []int{0, 1, 31, 32, 33, 34, 200}
	for i, n := range sizes {
		node := gNode{key: fmt.Sprintf("n%d", i)}
		for l := range n {
			node.labels = append(node.labels, fmt.Sprintf("L%03d", l))
		}
		g.nodes = append(g.nodes, node)
	}
	for i := range 200 {
		g.rels = append(g.rels, gRel{typ: fmt.Sprintf("T%d", r.IntN(3)), src: r.IntN(len(sizes)), dst: r.IntN(len(sizes)), w: int64(i)})
	}
	dir := ramDir(t) + "/store"
	if _, err := bulk.Build(t.Context(), dir, bulkInput(g, k, false), smallBuild(weightEncoding(t, k))); err != nil {
		t.Fatal(err)
	}
	sound := func(when string) {
		t.Helper()
		rep, err := check.Verify(t.Context(), dir, check.VerifyOptions{CrossReferences: true})
		if err != nil || !rep.OK() || rep.StaleIndexEntries != 0 {
			t.Errorf("%s: the store is not sound: %v\n%.600v", when, err, rep)
		}
	}
	sound("built")
	o := mustOpen(t, dir, k)
	wide := func(want int64) {
		t.Helper()
		tx, err := o.Paged().Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(t.Context()) }() // it read only
		cc := o.Paged().Components().Kernel.Counts(tx.Snapshot(), nil)
		if n, exact, err := cc.Count(t.Context(), count.WideKey(count.AnyLabel)); err != nil || !exact || n != want {
			t.Errorf("wide nodes: %d, %v, %v, want %d", n, exact, err, want)
		}
		label, _, err := o.Paged().TokenIDs().Label(t.Context(), "L000")
		if err != nil {
			t.Fatal(err)
		}
		if n, exact, err := cc.Relationships(t.Context(), uint32(label)+1, count.AnyType, count.AnyLabel); err != nil || exact != (want == 0) || exact && n != 0 {
			t.Errorf("relationships of a label with %d wide nodes: %d, %v, %v", want, n, exact, err)
		}
	}
	wide(3)
	if err := o.Paged().Update(t.Context(), func(tx *paged.Tx[string, float64]) error {
		for i := range sizes {
			id, _, err := tx.NodeID(t.Context(), fmt.Sprintf("n%d", i))
			if err != nil {
				return err
			}
			if err := tx.DetachDeleteNode(t.Context(), id); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	wide(0)
	mustClose(t, o)
	sound("after the delete")
}
