package legacystore_test

// weightless_bulk_3308_test.go — a weightless bulk import (rmp #3308) publishes a
// csr.bin without a weight column, and the store stays weightless through open,
// writes, checkpoint and recovery; a weighted import is unchanged.

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/legacystore"
	"github.com/FlavioCFOliveira/GoGraph/store/bulkimport"
	"github.com/FlavioCFOliveira/GoGraph/store/checkpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// publishBulk3308 imports a ring of n nodes whose edges carry weight i+1 and a
// type, with the given Weightless option, into dir.
func publishBulk3308(t *testing.T, dir string, weightless bool) {
	t.Helper()
	const n = 16
	b := bulkimport.New[float64](bulkimport.Options{Weightless: weightless})
	for i := range n {
		if err := b.AddNode(bulkimport.Node{Key: key3308(i), Labels: []string{"N"}}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range n {
		if err := b.AddEdge(bulkimport.Edge[float64]{Src: key3308(i), Dst: key3308((i + 1) % n), Type: "NEXT", Weight: float64(i + 1),
			Properties: map[string]lpg.PropertyValue{"i": lpg.Int64Value(int64(i))}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.Finish(); err != nil {
		t.Fatal(err)
	}
	if _, err := bulkimport.PublishWithWeightCodec(context.Background(), dir, b, txn.NewFloat64WeightCodec()); err != nil {
		t.Fatal(err)
	}
}

func key3308(i int) string { return string(rune('a' + i)) }

// readCSR3308 returns the CSR and the manifest of dir's snapshot.
func readCSR3308(t *testing.T, dir string) (snapshot.CSRReadback, snapshot.Manifest) {
	t.Helper()
	f, err := os.Open(filepath.Join(dir, "snapshot", "csr.bin")) //nolint:gosec // G304: a test-owned temporary directory
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rb, err := snapshot.ReadCSR(f)
	if err != nil {
		t.Fatal(err)
	}
	m, err := snapshot.ReadManifestFile(filepath.Join(dir, "snapshot", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	return rb, m
}

// weightsOf returns src's neighbour keys and weights, in slot order.
func weightsOf(t *testing.T, g *lpg.Graph[string, float64], src string) ([]string, []float64) {
	t.Helper()
	m := g.AdjList().Mapper()
	id, ok := m.Lookup(src)
	if !ok {
		t.Fatalf("%q not interned", src)
	}
	nb, ws := g.AdjList().LoadEntry(id)
	keys := make([]string, len(nb))
	for i, d := range nb {
		keys[i], _ = m.Resolve(d)
	}
	return keys, ws
}

func TestBulkImport_WeightlessRoundTrip(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "store")
	publishBulk3308(t, dir, true)

	rb, m := readCSR3308(t, dir)
	if rb.HasWeights || rb.WeightSize != 0 || rb.WeightBytes != nil {
		t.Fatalf("published csr.bin carries weights: has=%v size=%d", rb.HasWeights, rb.WeightSize)
	}
	if m.GraphConfig == nil || !m.GraphConfig.Weightless {
		t.Fatalf("manifest graph config %+v, want weightless", m.GraphConfig)
	}

	open := func() *legacystore.Opened[string, float64] {
		t.Helper()
		o, err := legacystore.Open[string, float64](dir, openOptions())
		if err != nil {
			t.Fatal(err)
		}
		if !o.Graph().Config().Weightless {
			t.Fatal("the store opened weighted")
		}
		return o
	}
	checkRing := func(g *lpg.Graph[string, float64], extra ...string) {
		t.Helper()
		nb, ws := weightsOf(t, g, "a")
		if ws != nil {
			t.Fatalf("weightless graph returned weights %v", ws)
		}
		want := append([]string{"b"}, extra...)
		if !slices.Equal(nb, want) {
			t.Fatalf("a's neighbours %v, want %v", nb, want)
		}
	}

	// Open, write after the snapshot, checkpoint, write again (WAL only), close.
	o := open()
	checkRing(o.Graph())
	addEdge := func(dst string) {
		t.Helper()
		tx := o.Store().Begin()
		if err := tx.AddEdge("a", dst, 9.5); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	addEdge("c")
	var mu sync.Mutex
	cp := checkpoint.New(checkpoint.Config{Dir: dir}, o.Graph(), o.WAL(), &mu,
		checkpoint.WithCommitSerialiser[string, float64](o.Store().RunUnderCommitLock),
		checkpoint.WithMapperCodec[string, float64](txn.NewStringCodec()),
		checkpoint.WithWeightCodec[string, float64](txn.NewFloat64WeightCodec()))
	if err := cp.RunCheckpoint(); err != nil {
		t.Fatal(err)
	}
	if rb, m := readCSR3308(t, dir); rb.HasWeights || m.GraphConfig == nil || !m.GraphConfig.Weightless {
		t.Fatalf("checkpoint wrote weights (%v) or a weighted manifest (%+v)", rb.HasWeights, m.GraphConfig)
	}
	addEdge("d")
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}

	// Recovery: snapshot plus WAL replay, still weightless, nothing lost.
	o = open()
	defer o.Close()
	if !o.Recovery().SnapshotHit {
		t.Fatal("recovery did not load the checkpoint's snapshot")
	}
	checkRing(o.Graph(), "c", "d")
	hs := o.Graph().AppendEdgeHandles("a", "b", nil)
	if len(hs) != 1 || !slices.Equal(o.Graph().EdgeLabelsByHandle("a", "b", hs[0]), []string{"NEXT"}) {
		t.Fatalf("the bulk edge lost its type: handles %v", hs)
	}
}

// TestBulkImport_WeightedUnchanged is the control: the default import keeps its
// weight column on disk and in the reopened store, exactly as before rmp #3308.
func TestBulkImport_WeightedUnchanged(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "store")
	publishBulk3308(t, dir, false)
	rb, m := readCSR3308(t, dir)
	if !rb.HasWeights || rb.WeightSize != 8 {
		t.Fatalf("weighted csr.bin: has=%v size=%d", rb.HasWeights, rb.WeightSize)
	}
	if m.GraphConfig != nil && m.GraphConfig.Weightless {
		t.Fatal("weighted import recorded as weightless")
	}
	o, err := legacystore.Open[string, float64](dir, openOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	if o.Graph().Config().Weightless {
		t.Fatal("weighted store opened weightless")
	}
	nb, ws := weightsOf(t, o.Graph(), "c")
	if !slices.Equal(nb, []string{"d"}) || !slices.Equal(ws, []float64{3}) {
		t.Fatalf("c: neighbours %v weights %v, want [d] [3]", nb, ws)
	}
}
