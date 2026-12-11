package recovery

// slot_reltype_3305_test.go — WAL replay of a relationship's type kept in its
// slot's label cell (rmp #3305). The WAL format did not change: the creation of
// a typed relationship is still an OpAddEdgeH frame and an
// OpSetEdgeLabelByHandle frame. Replay fuses the two when they are adjacent and
// applies them one by one when they are not (the Cypher order puts the pair
// label between them); both shapes, and a type the creator gave a relationship
// that already had a column type, must recover to the graph that was written.
//
// Layer: short.

import (
	"errors"
	"path/filepath"
	"slices"
	"sort"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

func TestRecovery_SlotRelType_FusedAndSeparatedFrames(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	w, err := wal.Open(filepath.Join(dir, "wal"))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := w.Close(); err != nil && !errors.Is(err, wal.ErrWriterClosed) {
			t.Errorf("wal.Close: %v", err)
		}
	})
	g := lpg.New[string, float64](adjlist.Config{})
	s := txn.NewStoreWithOptions[string, float64](g, w, txn.Options[string, float64]{
		Codec:       txn.NewStringCodec(),
		WeightCodec: txn.NewFloat64WeightCodec(),
	})
	tx := s.Begin()
	mustTx(t, tx.AddNode("a"))
	mustTx(t, tx.AddNode("b"))
	// Fused: the type frame right after its creation frame.
	mustTx(t, tx.AddEdgeWithHandle("a", "b", 1, 1))
	mustTx(t, tx.SetEdgeLabelByHandle("a", "b", 1, "T"))
	// Separated, Cypher order: the pair is named between the two frames.
	mustTx(t, tx.AddEdgeWithHandle("a", "b", 1, 2))
	mustTx(t, tx.SetEdgeLabel("a", "b", "U"))
	mustTx(t, tx.SetEdgeLabelByHandle("a", "b", 2, "U"))
	// A second type on one relationship.
	mustTx(t, tx.AddEdgeWithHandle("a", "b", 1, 3))
	mustTx(t, tx.SetEdgeLabelByHandle("a", "b", 3, "T"))
	mustTx(t, tx.SetEdgeLabelByHandle("a", "b", 3, "V"))
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("wal.Close: %v", err)
	}
	want := typesOf(g)

	res, err := Open[string, float64](dir, edgeHandleOpts())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	got := typesOf(res.Graph)
	if !slices.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Fatalf("recovered types %v, written %v", got, want)
	}
	if want[0][0] != "T" || want[1][0] != "U" || len(want[2]) != 2 {
		t.Fatalf("the written graph itself is wrong: %v", want)
	}
}

// typesOf returns, per handle 1..3 of a->b, the sorted instance types, then
// the pair's column union and the types in use.
func typesOf(g *lpg.Graph[string, float64]) [][]string {
	var out [][]string
	for h := uint64(1); h <= 3; h++ {
		ts := g.EdgeLabelsByHandle("a", "b", h)
		sort.Strings(ts)
		out = append(out, ts)
	}
	pair := g.EdgeLabels("a", "b")
	sort.Strings(pair)
	inUse := g.RelationshipTypesInUse()
	sort.Strings(inUse)
	return append(out, pair, inUse)
}
